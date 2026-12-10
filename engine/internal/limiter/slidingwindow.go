package limiter

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// slidingWindowScript is the whole admission decision, run atomically inside
// Redis in one round trip. Time is in microseconds. The count for the current
// fixed window is added to the previous window's count weighted by how much of
// the previous window still overlaps the sliding window that ends now:
//
//	estimate = previous * (window - elapsed) / window + current
//
// The request is admitted (and the current count incremented) when
// estimate < limit, so no fixed window ever counts more than limit and a
// steady overload settles at exactly limit per window. With ARGV[3] = 0 the script reads the Redis server
// clock, so every proxy replica sees the same window boundaries regardless of
// its own clock. Both counters live under KEYS[1] plus the window index; the
// base key carries a hash tag so they map to one cluster slot.
//
// Returns {allowed, remaining, retry_after_us, reset_us}.
const slidingWindowScript = `
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local ttl = tonumber(ARGV[4])
if now <= 0 then
  local t = redis.call('TIME')
  now = tonumber(t[1]) * 1000000 + tonumber(t[2])
end
local idx = math.floor(now / window)
local elapsed = now - idx * window
local cur_key = KEYS[1] .. ':' .. string.format('%d', idx)
local prev_key = KEYS[1] .. ':' .. string.format('%d', idx - 1)
local counts = redis.call('MGET', prev_key, cur_key)
local prev = tonumber(counts[1] or '0') or 0
local cur = tonumber(counts[2] or '0') or 0
local weight = (window - elapsed) / window
local reset = window - elapsed
if prev * weight + cur < limit then
  cur = redis.call('INCR', cur_key)
  redis.call('PEXPIRE', cur_key, ttl)
  local remaining = math.floor(limit - (prev * weight + cur))
  if remaining < 0 then remaining = 0 end
  return {1, remaining, 0, reset}
end
local retry
if cur >= limit then
  -- The current window alone is full: wait into the next one, where this
  -- window's count becomes the weighted previous count.
  -- Admitted once cur * (1 - e/window) < limit, e into the next window.
  retry = reset + math.floor(window * (cur - limit) / cur) + 1
else
  -- Admitted once prev * (1 - e/window) + cur < limit.
  retry = math.floor(window * (prev - limit + cur) / prev) + 1 - elapsed
end
if retry < 1 then retry = 1 end
return {0, 0, retry, reset}
`

var script = redis.NewScript(slidingWindowScript)

// ErrBackendDown is returned while the backend is in its back-off period after
// a failure; the request was decided by the local fallback without contacting
// Redis.
var ErrBackendDown = errors.New("rate limit backend unavailable")

// Defaults for SlidingWindowCounter.
const (
	DefaultBackendTimeout = 100 * time.Millisecond
	DefaultBackoff        = time.Second
)

// SlidingWindowCounter is a rate limit shared through Redis: a weighted
// sliding-window counter evaluated by a Lua script in a single round trip.
//
// When Redis cannot decide (an error, a timeout, or no free connection in
// the client pool) the request is decided by a local fallback instead: a
// per-key token bucket with the same limit and window, kept in this replica.
// While degraded the limit therefore holds per replica rather than across
// all of them (N replicas admit up to N times the limit), but it is never
// lifted. Allow returns the error together with the fallback decision so that
// callers can count and log it. After a backend failure (not after a pool
// timeout, which only means this replica is busy) Redis is skipped for a
// short back-off, so an outage costs one timeout per back-off period instead
// of one per request.
//
// The script builds the second window key itself, so it targets a single
// Redis node (standalone or behind Sentinel), not Redis Cluster.
type SlidingWindowCounter struct {
	client   redis.Scripter
	base     string
	limit    int
	windowUS int64
	ttlMS    int64
	timeout  time.Duration
	backoff  time.Duration
	now      Clock // nil: Redis server time
	wall     Clock
	downTill atomic.Int64 // wall-clock UnixNano until which Redis is skipped
	fallback *KeyedTokenBucket
}

// SlidingWindowOption customises a SlidingWindowCounter.
type SlidingWindowOption func(*SlidingWindowCounter)

// WithClock makes the counter send its own time to the script instead of using
// the Redis server clock. Tests use it to drive time deterministically. It
// also drives the local fallback.
func WithClock(now Clock) SlidingWindowOption {
	return func(s *SlidingWindowCounter) { s.now = now }
}

// WithTimeout bounds each Redis call (default DefaultBackendTimeout).
func WithTimeout(d time.Duration) SlidingWindowOption {
	return func(s *SlidingWindowCounter) {
		if d > 0 {
			s.timeout = d
		}
	}
}

// WithBackoff sets how long Redis is skipped after a failure (default
// DefaultBackoff; negative disables the back-off).
func WithBackoff(d time.Duration) SlidingWindowOption {
	return func(s *SlidingWindowCounter) { s.backoff = d }
}

// NewSlidingWindowCounter returns a counter admitting limit requests per
// window for each key, with state under Redis keys derived from name (the
// route identity). Windows shorter than a microsecond are raised to one.
func NewSlidingWindowCounter(client redis.Scripter, name string, limit int, window time.Duration, opts ...SlidingWindowOption) *SlidingWindowCounter {
	if limit < 1 {
		limit = 1
	}
	windowUS := max(window.Microseconds(), 1)
	s := &SlidingWindowCounter{
		client:   client,
		base:     fmt.Sprintf("chokepoint:rl:%s:w%d", NormalizeKey(name), windowUS),
		limit:    limit,
		windowUS: windowUS,
		// Both counters must outlive the window after theirs, where they are
		// read as the previous window: two windows plus a second of slack.
		ttlMS:   2*((windowUS+999)/1000) + 1000,
		timeout: DefaultBackendTimeout,
		backoff: DefaultBackoff,
		wall:    time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	s.fallback = NewKeyedTokenBucket(limit, time.Duration(windowUS)*time.Microsecond, 0, s.now)
	return s
}

// Key returns the Redis base key used for key (without the window index).
func (s *SlidingWindowCounter) Key(key string) string {
	return s.base + ":{" + NormalizeKey(key) + "}"
}

// Allow implements Limiter.
func (s *SlidingWindowCounter) Allow(parent context.Context, key string) (Decision, error) {
	if s.backoff > 0 && s.wall().UnixNano() < s.downTill.Load() {
		return s.local(parent, key), ErrBackendDown
	}
	var nowUS int64
	if s.now != nil {
		nowUS = s.now().UnixMicro()
	}
	ctx, cancel := context.WithTimeout(parent, s.timeout)
	defer cancel()
	res, err := script.Run(ctx, s.client, []string{s.Key(key)},
		s.limit, s.windowUS, nowUS, s.ttlMS).Int64Slice()
	if err == nil && len(res) != 4 {
		err = fmt.Errorf("rate limit script: unexpected reply %v", res)
	}
	if err != nil {
		if parent.Err() != nil {
			// The caller went away: neither a backend failure nor worth a
			// token. The request is over anyway.
			return Decision{Allowed: true, Limit: s.limit}, err
		}
		if s.backoff > 0 && !errors.Is(err, redis.ErrPoolTimeout) {
			s.downTill.Store(s.wall().Add(s.backoff).UnixNano())
		}
		return s.local(parent, key), err
	}
	return Decision{
		Allowed:    res[0] == 1,
		Limit:      s.limit,
		Remaining:  int(res[1]),
		RetryAfter: time.Duration(res[2]) * time.Microsecond,
		Reset:      time.Duration(res[3]) * time.Microsecond,
	}, nil
}

func (s *SlidingWindowCounter) local(ctx context.Context, key string) Decision {
	d, _ := s.fallback.Allow(ctx, key)
	return d
}
