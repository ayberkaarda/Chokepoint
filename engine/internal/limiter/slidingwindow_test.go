package limiter

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisEnv names the variable holding the address (host:port) of a real,
// throwaway Redis used by the tests in this file. They are skipped when it is
// unset; no in-memory stand-in is used, because the Lua script is the thing
// under test.
const RedisEnv = "CHOKEPOINT_TEST_REDIS"

// RedisPasswordEnv names the password of that Redis (empty: no AUTH).
const RedisPasswordEnv = "CHOKEPOINT_TEST_REDIS_PASSWORD"

func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv(RedisEnv)
	if addr == "" {
		t.Skipf("%s not set; skipping tests against a real Redis", RedisEnv)
	}
	c := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv(RedisPasswordEnv), DisableIdentity: true})
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		t.Fatalf("redis at %s: %v", addr, err)
	}
	return c
}

var testRun = time.Now().UnixNano()

var nameSeq atomic.Int64

// uniqueName keeps tests, and repeated runs with -count in one process, from
// sharing keys.
func uniqueName(t *testing.T) string {
	return fmt.Sprintf("test:%d:%d:%s", testRun, nameSeq.Add(1), t.Name())
}

func TestSlidingWindowAdmitsLimitPerWindow(t *testing.T) {
	c := testRedis(t)
	clk := newFakeClock()
	// Start exactly on a window boundary so the previous window is empty.
	clk.ns.Store(clk.Now().Truncate(time.Second).UnixNano())
	s := NewSlidingWindowCounter(c, uniqueName(t), 5, time.Second, WithClock(clk.Now))
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		d, err := s.Allow(ctx, "k")
		if err != nil {
			t.Fatal(err)
		}
		if !d.Allowed || d.Remaining != 4-i || d.Limit != 5 {
			t.Fatalf("request %d: %+v", i, d)
		}
		if d.Reset != time.Second {
			t.Fatalf("reset = %v, want 1s", d.Reset)
		}
	}
	d, err := s.Allow(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if d.Allowed {
		t.Fatal("6th request admitted")
	}
	// The current window is full: the earliest admission is just after the
	// next window starts, once the weighted count 5*(1-e) drops below 5.
	if want := time.Second + time.Microsecond; d.RetryAfter != want {
		t.Fatalf("retry after = %v, want %v", d.RetryAfter, want)
	}
	// Another key has its own count.
	if d, _ := s.Allow(ctx, "other"); !d.Allowed {
		t.Fatal("independent key rejected")
	}
}

func TestSlidingWindowWeightsPreviousWindow(t *testing.T) {
	c := testRedis(t)
	clk := newFakeClock()
	clk.ns.Store(clk.Now().Truncate(time.Second).UnixNano())
	s := NewSlidingWindowCounter(c, uniqueName(t), 10, time.Second, WithClock(clk.Now))
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if d, _ := s.Allow(ctx, ""); !d.Allowed {
			t.Fatalf("request %d rejected", i)
		}
	}
	// 25% into the next window the previous count weighs 10*0.75 = 7.5, so
	// three more requests fit (7.5+2 = 9.5 < 10 before the third), a fourth
	// does not.
	clk.Advance(1250 * time.Millisecond)
	got := 0
	for i := 0; i < 5; i++ {
		if d, _ := s.Allow(ctx, ""); d.Allowed {
			got++
		}
	}
	if got != 3 {
		t.Fatalf("admitted %d at 25%% into the next window, want 3", got)
	}
	d, _ := s.Allow(ctx, "")
	// Admitted once 10*w + 3 < 10, i.e. w < 0.7: just after 30% into the
	// window, 50ms from now.
	if want := 50*time.Millisecond + time.Microsecond; d.RetryAfter != want {
		t.Fatalf("retry after = %v, want %v", d.RetryAfter, want)
	}
}

// Property, against the real script: whatever the arrival pattern, no fixed
// window admits more than limit, and so no interval of one window length
// admits more than 2*limit (limit + burst). Under steady overload the
// admitted rate stays within 5% of the limit.
func TestSlidingWindowPropertyNeverOverAdmits(t *testing.T) {
	c := testRedis(t)
	ctx := context.Background()
	for seed := uint64(1); seed <= 12; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed*104729))
		limit := 1 + rng.IntN(60)
		window := time.Duration(100+rng.IntN(1900)) * time.Millisecond
		meanGap := max(window/time.Duration(limit)/time.Duration(1+rng.IntN(6)), time.Microsecond)
		t.Run(fmt.Sprintf("seed%d_limit%d_window%v", seed, limit, window), func(t *testing.T) {
			clk := newFakeClock()
			start := clk.Now()
			s := NewSlidingWindowCounter(c, uniqueName(t), limit, window, WithClock(clk.Now))
			var admitted []time.Duration
			perWindow := map[int64]int{}
			for _, at := range arrivals(rng, 15*window, meanGap) {
				clk.ns.Store(start.Add(at).UnixNano())
				d, err := s.Allow(ctx, "k")
				if err != nil {
					t.Fatal(err)
				}
				if d.Allowed {
					admitted = append(admitted, at)
					perWindow[clk.Now().UnixMicro()/window.Microseconds()]++
				}
			}
			for idx, n := range perWindow {
				if n > limit {
					t.Fatalf("fixed window %d admitted %d, limit %d", idx, n, limit)
				}
			}
			if got := maxInAnyWindow(admitted, window); got > 2*limit {
				t.Fatalf("admitted %d in one window length, want <= %d", got, 2*limit)
			}
		})
	}
}

func TestSlidingWindowSteadyOverloadAccuracy(t *testing.T) {
	c := testRedis(t)
	clk := newFakeClock()
	s := NewSlidingWindowCounter(c, uniqueName(t), 100, time.Second, WithClock(clk.Now))
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(7, 11))
	admitted := 0
	const warm = 3 * time.Second
	start := clk.Now()
	for clk.Now().Sub(start) < 33*time.Second {
		d, err := s.Allow(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if d.Allowed && clk.Now().Sub(start) >= warm {
			admitted++
		}
		clk.Advance(time.Duration(rng.ExpFloat64() * float64(time.Second/400))) // ~4x overload
	}
	rate := float64(admitted) / 30
	if rate < 95 || rate > 105 {
		t.Fatalf("admitted %.1f/s under 4x overload, want 100 +-5%%", rate)
	}
}

// Two counters with their own clients stand in for two proxy replicas: they
// share one limit through Redis, using the Redis server clock.
func TestSlidingWindowSharedAcrossClients(t *testing.T) {
	c1 := testRedis(t)
	c2 := redis.NewClient(&redis.Options{Addr: os.Getenv(RedisEnv), Password: os.Getenv(RedisPasswordEnv), DisableIdentity: true})
	defer func() { _ = c2.Close() }()
	name := uniqueName(t)
	a := NewSlidingWindowCounter(c1, name, 50, time.Minute)
	b := NewSlidingWindowCounter(c2, name, 50, time.Minute)
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(s *SlidingWindowCounter) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				d, err := s.Allow(context.Background(), "shared")
				if err != nil {
					t.Error(err)
					return
				}
				if d.Allowed {
					admitted.Add(1)
				}
			}
		}([]*SlidingWindowCounter{a, b}[g%2])
	}
	wg.Wait()
	// A one-minute window started at most a minute ago: the previous window's
	// weight can only reduce the count, never raise it above the limit.
	// A fresh key has no previous window, so exactly the limit is admitted
	// unless the run straddles a minute boundary (then the previous count
	// weighs in and fewer are).
	if got := admitted.Load(); got > 50 || got < 40 {
		t.Fatalf("two clients admitted %d, want 50 (at least 40 across a boundary)", got)
	}
}

func TestSlidingWindowKeysExpire(t *testing.T) {
	c := testRedis(t)
	s := NewSlidingWindowCounter(c, uniqueName(t), 10, 100*time.Millisecond)
	if _, err := s.Allow(context.Background(), "ttl"); err != nil {
		t.Fatal(err)
	}
	keys, err := c.Keys(context.Background(), s.Key("ttl")+":*").Result()
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	ttl, err := c.PTTL(context.Background(), keys[0]).Result()
	if err != nil {
		t.Fatal(err)
	}
	// A counter is read as the previous window during the next window, so it
	// must live at least two windows.
	if ttl < 200*time.Millisecond || ttl > 1200*time.Millisecond {
		t.Fatalf("ttl = %v, want [2 windows, 1.2s]", ttl)
	}
}

// On the real clock, the previous window's counter is still there (and
// weighs) just after the boundary: a TTL shorter than two windows would let
// a second full burst through.
func TestSlidingWindowPreviousWindowSurvivesRealClock(t *testing.T) {
	c := testRedis(t)
	const window = 200 * time.Millisecond
	s := NewSlidingWindowCounter(c, uniqueName(t), 10, window, WithClock(time.Now))
	// Start right after a window boundary.
	time.Sleep(time.Until(time.Now().Truncate(window).Add(window + 5*time.Millisecond)))
	for i := 0; i < 10; i++ {
		if d, err := s.Allow(context.Background(), ""); err != nil || !d.Allowed {
			t.Fatalf("burst request %d: %+v %v", i, d, err)
		}
	}
	// 10%..30% into the next window the previous ten weigh 7..9.
	time.Sleep(time.Until(time.Now().Truncate(window).Add(window + window/10)))
	admitted := 0
	for i := 0; i < 5; i++ {
		if d, _ := s.Allow(context.Background(), ""); d.Allowed {
			admitted++
		}
	}
	if admitted > 3 {
		t.Fatalf("admitted %d just after the boundary, want <= 3: the previous window was not counted", admitted)
	}
}

// The case a fixed-window counter gets wrong: a full burst at the end of one
// window and another at the start of the next. The weighted counter admits
// at most about one more; a fixed window would admit the whole second burst.
func TestSlidingWindowBoundaryBurst(t *testing.T) {
	c := testRedis(t)
	clk := newFakeClock()
	start := clk.Now().Truncate(time.Second)
	clk.ns.Store(start.Add(990 * time.Millisecond).UnixNano())
	s := NewSlidingWindowCounter(c, uniqueName(t), 100, time.Second, WithClock(clk.Now))
	for i := 0; i < 100; i++ {
		if d, _ := s.Allow(context.Background(), ""); !d.Allowed {
			t.Fatalf("first burst request %d rejected", i)
		}
	}
	clk.ns.Store(start.Add(1010 * time.Millisecond).UnixNano())
	second := 0
	for i := 0; i < 100; i++ {
		if d, _ := s.Allow(context.Background(), ""); d.Allowed {
			second++
		}
	}
	// 1% into the next window the first burst weighs 99: one more fits.
	if second > 1 {
		t.Fatalf("second burst admitted %d within 20ms of the first, want <= 1 (a fixed window admits 100)", second)
	}
}

func TestSlidingWindowLongKeysAreHashed(t *testing.T) {
	long := string(make([]byte, 10_000))
	s := NewSlidingWindowCounter(nil, "/r", 1, time.Second)
	if k := s.Key(long); len(k) > 96 {
		t.Fatalf("key length %d", len(k))
	}
	if s.Key(long) != NewSlidingWindowCounter(nil, "/r", 1, time.Second).Key(long) {
		t.Fatal("hashed key is not stable")
	}
	if s.Key("a") == s.Key("b") {
		t.Fatal("distinct keys collide")
	}
	// The raw and the hashed form live in separate key spaces.
	hashed := NormalizeKey(long)
	if s.Key(hashed[2:]) == s.Key(long) {
		t.Fatal("a raw key equal to a digest collides with the hashed key")
	}
}

// Degraded mode: an unreachable Redis does not lift the limit. The request
// is decided by the local per-key bucket, the error is reported, and Redis is
// skipped for the back-off period.
func TestSlidingWindowFallsBackToLocal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there any more: connections are refused
	c := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, DisableIdentity: true, DialTimeout: 200 * time.Millisecond})
	defer func() { _ = c.Close() }()
	wall := newFakeClock()
	s := NewSlidingWindowCounter(c, "/down", 2, time.Minute, WithBackoff(time.Second), WithClock(wall.Now))
	s.wall = wall.Now

	d, err := s.Allow(context.Background(), "k")
	if err == nil || errors.Is(err, ErrBackendDown) || !d.Allowed || d.Limit != 2 || d.Remaining != 1 {
		t.Fatalf("first call: %+v, %v; want a local admission with the dial error", d, err)
	}
	d, err = s.Allow(context.Background(), "k")
	if !errors.Is(err, ErrBackendDown) || !d.Allowed {
		t.Fatalf("during back-off: %+v, %v; want a local admission with ErrBackendDown", d, err)
	}
	d, err = s.Allow(context.Background(), "k")
	if !errors.Is(err, ErrBackendDown) || d.Allowed || d.RetryAfter <= 0 {
		t.Fatalf("third call: %+v, %v; want a local rejection: the limit still holds", d, err)
	}
	if d, _ := s.Allow(context.Background(), "other"); !d.Allowed {
		t.Fatal("the fallback must keep keys apart")
	}
	wall.Advance(time.Second)
	if _, err = s.Allow(context.Background(), "k"); err == nil || errors.Is(err, ErrBackendDown) {
		t.Fatalf("after back-off Redis must be tried again, got %v", err)
	}
}

// Far more concurrent callers than pool connections: calls that cannot get
// a connection in time fall back to the local bucket, so the limit holds
// (at most the shared limit plus the local one), and a busy pool does not
// trigger the back-off.
func TestSlidingWindowPoolExhaustionKeepsLimit(t *testing.T) {
	addr := os.Getenv(RedisEnv)
	if addr == "" {
		t.Skipf("%s not set", RedisEnv)
	}
	c := redis.NewClient(&redis.Options{
		Addr: addr, DisableIdentity: true, MaxRetries: -1, ContextTimeoutEnabled: true,
		PoolSize: 2, PoolTimeout: 5 * time.Millisecond,
	})
	defer func() { _ = c.Close() }()
	s := NewSlidingWindowCounter(c, uniqueName(t), 100, time.Minute, WithTimeout(50*time.Millisecond))
	var admitted, failed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < 4000; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			d, err := s.Allow(context.Background(), "")
			if err != nil {
				failed.Add(1)
			}
			if d.Allowed {
				admitted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := admitted.Load(); got > 200 {
		t.Fatalf("admitted %d of 4000 with limit 100 (%d backend errors), want <= 200", got, failed.Load())
	}
	t.Logf("admitted %d, backend errors %d", admitted.Load(), failed.Load())
}

// A Redis that accepts connections but never answers must cost at most the
// configured timeout.
func TestSlidingWindowTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns sync.WaitGroup
	done := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer conns.Done()
				<-done
				_ = conn.Close()
			}()
		}
	}()
	defer func() { _ = ln.Close(); close(done); conns.Wait() }()

	c := redis.NewClient(&redis.Options{Addr: ln.Addr().String(), MaxRetries: -1, DisableIdentity: true, ContextTimeoutEnabled: true})
	defer func() { _ = c.Close() }()
	s := NewSlidingWindowCounter(c, "/hang", 1, time.Second, WithTimeout(50*time.Millisecond))
	start := time.Now()
	d, err := s.Allow(context.Background(), "")
	if err == nil || !d.Allowed {
		t.Fatalf("want a local admission with an error, got %+v, %v", d, err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("took %v with a 50ms timeout", el)
	}
}

// A caller that has gone away is not a backend failure: no back-off.
func TestSlidingWindowCallerCancelNoBackoff(t *testing.T) {
	c := testRedis(t)
	s := NewSlidingWindowCounter(c, uniqueName(t), 5, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Allow(ctx, ""); err == nil {
		t.Fatal("want an error for a cancelled caller")
	}
	if _, err := s.Allow(context.Background(), ""); err != nil {
		t.Fatalf("back-off triggered by a caller cancel: %v", err)
	}
}

// A saturated pool (ErrPoolTimeout) means this replica is busy, not that
// Redis is down: the call is decided locally but no back-off starts, so the
// next call tries Redis again.
func TestSlidingWindowPoolTimeoutNoBackoff(t *testing.T) {
	addr := os.Getenv(RedisEnv)
	if addr == "" {
		t.Skipf("%s not set", RedisEnv)
	}
	c := redis.NewClient(&redis.Options{
		Addr: addr, Password: os.Getenv(RedisPasswordEnv), DisableIdentity: true, MaxRetries: -1, ContextTimeoutEnabled: true,
		PoolSize: 1, PoolTimeout: 20 * time.Millisecond,
	})
	defer func() { _ = c.Close() }()
	list := uniqueName(t) + ":hold"
	// Hold the only pooled connection with a blocking pop.
	held := make(chan error, 1)
	go func() { held <- c.BLPop(context.Background(), 5*time.Second, list).Err() }()
	defer func() {
		r := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv(RedisPasswordEnv), DisableIdentity: true})
		defer func() { _ = r.Close() }()
		_ = r.RPush(context.Background(), list, "go").Err()
		if err := <-held; err != nil {
			t.Logf("blocking pop: %v", err)
		}
	}()
	// Wait until the pop holds the connection.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if st := c.PoolStats(); st.TotalConns == 1 && st.IdleConns == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("blocking pop never took the connection")
		}
	}

	s := NewSlidingWindowCounter(c, uniqueName(t), 5, time.Minute, WithTimeout(time.Second))
	for i := 0; i < 3; i++ {
		d, err := s.Allow(context.Background(), "")
		if !errors.Is(err, redis.ErrPoolTimeout) {
			t.Fatalf("call %d: err = %v, want redis.ErrPoolTimeout (a back-off would give ErrBackendDown)", i, err)
		}
		if !d.Allowed || d.Limit != 5 {
			t.Fatalf("call %d: %+v, want a local admission", i, d)
		}
	}
}
