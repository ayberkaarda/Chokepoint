// Package breaker implements a per-route circuit breaker: a closed / open /
// half-open state machine driven by the error rate over a rolling window of
// time buckets, with a bounded number of probe requests in half-open state.
package breaker

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// State is the position of a breaker in its state machine.
type State int32

// Breaker states.
const (
	Closed State = iota
	Open
	HalfOpen
)

// String returns the wire name of the state.
func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half_open"
	}
	return "unknown"
}

// Outcome is what a finished request tells the breaker.
type Outcome int

// Request outcomes.
const (
	// Success counts the request as healthy.
	Success Outcome = iota
	// Failure counts the request against the error rate (and reopens a
	// half-open breaker).
	Failure
	// Ignore counts nothing: the request says nothing about the upstream (the
	// client went away, or the proxy refused it locally). A half-open probe
	// slot it held is freed for another probe.
	Ignore
)

// Defaults applied when the config or the options leave a value unset.
const (
	DefaultProbes      = 3
	DefaultBuckets     = 10
	DefaultBucketWidth = time.Second
	DefaultOpenFor     = 10 * time.Second
)

// Option customises a Breaker.
type Option func(*Breaker)

// WithClock replaces time.Now, mainly for tests.
func WithClock(now func() time.Time) Option {
	return func(b *Breaker) {
		if now != nil {
			b.now = now
		}
	}
}

// WithProbes sets how many requests are admitted in half-open state. All of
// them must succeed for the breaker to close. Values below 1 are ignored.
func WithProbes(n int) Option {
	return func(b *Breaker) {
		if n > 0 {
			b.probes = n
		}
	}
}

// WithBuckets sets the rolling window to n buckets of the given width.
// Non-positive values are ignored.
func WithBuckets(n int, width time.Duration) Option {
	return func(b *Breaker) {
		if n > 0 {
			b.nBuckets = n
		}
		if width > 0 {
			b.width = width
		}
	}
}

// OnStateChange registers a callback run after every transition. It is called
// without any lock held, so it may call back into the breaker; transitions
// that race may be reported in a different order than they happened.
func OnStateChange(fn func(from, to State)) Option {
	return func(b *Breaker) {
		b.onChange = fn
	}
}

type bucket struct {
	epoch    int64 // bucket index since the Unix epoch; stale when outside the window
	total    int
	failures int
}

// Breaker guards one route. It is safe for concurrent use; every critical
// section is O(number of buckets) at most.
type Breaker struct {
	errorRate   float64
	minRequests int
	openFor     time.Duration
	probes      int
	nBuckets    int
	width       time.Duration
	now         func() time.Time
	onChange    func(from, to State)

	state atomic.Int32 // mirror of st for lock-free reads

	mu       sync.Mutex
	st       State
	gen      uint64 // bumped on every transition; outcomes from older generations are dropped
	openedAt time.Time
	inflight int // half-open probes admitted and not yet finished
	passed   int // half-open probes that succeeded
	buckets  []bucket
}

// New builds a breaker from the route config. MinRequests below 1 is treated
// as 1 and a non-positive OpenFor uses DefaultOpenFor.
func New(cfg config.Breaker, opts ...Option) *Breaker {
	b := &Breaker{
		errorRate:   cfg.ErrorRate,
		minRequests: cfg.MinRequests,
		openFor:     cfg.OpenFor,
		probes:      DefaultProbes,
		nBuckets:    DefaultBuckets,
		width:       DefaultBucketWidth,
		now:         time.Now,
	}
	if b.minRequests < 1 {
		b.minRequests = 1
	}
	if b.openFor <= 0 {
		b.openFor = DefaultOpenFor
	}
	for _, o := range opts {
		o(b)
	}
	b.buckets = make([]bucket, b.nBuckets)
	return b
}

// State returns the current state. An open breaker whose OpenFor has elapsed
// still reports Open until the next Allow moves it to half-open.
func (b *Breaker) State() State {
	return State(b.state.Load())
}

// RetryAfter returns how long a rejected caller should wait: the time left
// until half-open, rounded up to whole seconds and at least 1s, while open;
// 1s while half-open (probe slots are busy); 0 while closed.
func (b *Breaker) RetryAfter() time.Duration {
	b.mu.Lock()
	st, openedAt := b.st, b.openedAt
	b.mu.Unlock()
	switch st {
	case Open:
		left := openedAt.Add(b.openFor).Sub(b.now())
		secs := (left + time.Second - 1) / time.Second
		if secs < 1 {
			secs = 1
		}
		return secs * time.Second
	case HalfOpen:
		return time.Second
	}
	return 0
}

// Allow reports whether a request may proceed. When ok is true the caller
// must call done exactly once with the outcome; further calls are ignored.
func (b *Breaker) Allow() (done func(Outcome), ok bool) {
	now := b.now()
	b.mu.Lock()
	var from State
	changed := false
	if b.st == Open && !now.Before(b.openedAt.Add(b.openFor)) {
		from, changed = Open, true
		b.setLocked(HalfOpen)
	}
	switch b.st {
	case Open:
		b.mu.Unlock()
		b.notify(changed, from, Open)
		return nil, false
	case HalfOpen:
		if b.inflight+b.passed >= b.probes {
			b.mu.Unlock()
			b.notify(changed, from, HalfOpen)
			return nil, false
		}
		b.inflight++
	}
	st, gen := b.st, b.gen
	b.mu.Unlock()
	b.notify(changed, from, HalfOpen)

	var once atomic.Bool
	return func(o Outcome) {
		if once.CompareAndSwap(false, true) {
			b.record(st, gen, o)
		}
	}, true
}

// record applies the outcome of a request admitted in state st during
// generation gen.
func (b *Breaker) record(st State, gen uint64, o Outcome) {
	now := b.now()
	b.mu.Lock()
	if gen != b.gen {
		b.mu.Unlock()
		return
	}
	from := b.st
	changed := false
	failure := o == Failure
	switch {
	case st == Closed && o == Ignore:
	case st == Closed:
		total, failures := b.addLocked(now, failure)
		if total >= b.minRequests && failures > 0 &&
			float64(failures) >= b.errorRate*float64(total) {
			b.openLocked(now)
			changed = true
		}
	case st == HalfOpen:
		b.inflight--
		switch o {
		case Ignore:
		case Failure:
			b.openLocked(now)
			changed = true
		default:
			b.passed++
			if b.passed >= b.probes {
				b.setLocked(Closed)
				changed = true
			}
		}
	}
	to := b.st
	b.mu.Unlock()
	b.notify(changed, from, to)
}

// addLocked counts one outcome in the current bucket and returns the totals
// over the window.
func (b *Breaker) addLocked(now time.Time, failure bool) (total, failures int) {
	epoch := now.UnixNano() / int64(b.width)
	slot := epoch % int64(b.nBuckets)
	if slot < 0 {
		slot += int64(b.nBuckets)
	}
	cur := &b.buckets[slot]
	if cur.epoch != epoch {
		*cur = bucket{epoch: epoch}
	}
	cur.total++
	if failure {
		cur.failures++
	}
	oldest := epoch - int64(b.nBuckets)
	for i := range b.buckets {
		if bk := &b.buckets[i]; bk.epoch > oldest && bk.epoch <= epoch {
			total += bk.total
			failures += bk.failures
		}
	}
	return total, failures
}

func (b *Breaker) openLocked(now time.Time) {
	b.openedAt = now
	b.setLocked(Open)
}

// setLocked moves to st and starts a new generation with a clean window.
func (b *Breaker) setLocked(st State) {
	b.st = st
	b.state.Store(int32(st))
	b.gen++
	b.inflight = 0
	b.passed = 0
	clear(b.buckets)
}

func (b *Breaker) notify(changed bool, from, to State) {
	if changed && b.onChange != nil {
		b.onChange(from, to)
	}
}
