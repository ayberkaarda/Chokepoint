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
	// LateFailure amends a request already reported as Success into a
	// failure: its status was relayed, then the response broke off
	// mid-stream. Reported first, it counts as Failure; after any other
	// outcome it is ignored.
	LateFailure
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
	closedAt time.Time // when the last half-open period closed
	inflight int       // half-open probes admitted and not yet finished
	passed   int       // half-open probes that succeeded
	buckets  []bucket
	// Half-open bookkeeping for streamed probes (see AllowStreamed).
	halfOpenAt  time.Time     // when the current half-open period began
	lastProbeAt time.Time     // when an eligible probe was last admitted in it
	streamed    *streamedSlot // the streamed probe holding a slot, if any
}

// streamedSlot is the one half-open slot a streamed-body probe may hold.
type streamedSlot struct {
	state    *atomic.Int32 // the admission's settle state
	deadline time.Time     // the slot is freed (outcome ignored) after this
}

// Settle states of one admission.
const (
	pending int32 = iota
	succeeded
	final
	expired // a streamed probe whose slot was freed before it settled
)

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
// must call done exactly once with the outcome; further calls are ignored,
// except that a Success may later be amended once by LateFailure.
func (b *Breaker) Allow() (done func(Outcome), ok bool) {
	return b.AllowProbe(true)
}

// AllowProbe is Allow for a request that may or may not serve as a half-open
// probe. A request whose outcome its own client can delay (a request body
// still to be uploaded) must not hold a probe slot: such a client could keep
// the breaker half-open by never finishing. With probe false the request is
// refused while the breaker is half-open, as while it is open; in closed
// state it is admitted as usual.
func (b *Breaker) AllowProbe(probe bool) (done func(Outcome), ok bool) {
	kind := kindEligible
	if !probe {
		kind = kindNone
	}
	return b.allow(kind, 0)
}

// AllowStreamed is Allow for a request whose body streams (its client can
// delay the outcome). In closed state it is admitted as usual. While
// half-open it is a probe only when no eligible probe (AllowProbe(true)) was
// admitted for open_for, so that a route whose requests all stream can still
// recover, and only one such probe holds a slot at a time. Its slot is freed
// once hold or open_for (whichever is longer) has passed since admission, so a client that never finishes cannot keep it; its
// outcome still counts if it comes in the same half-open period.
func (b *Breaker) AllowStreamed(hold time.Duration) (done func(Outcome), ok bool) {
	return b.allow(kindStreamed, max(hold, b.openFor))
}

// WantsProbe reports whether the next request could be a half-open probe:
// the breaker is half-open, or open with open_for elapsed.
func (b *Breaker) WantsProbe() bool {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st == HalfOpen || b.st == Open && !now.Before(b.openedAt.Add(b.openFor))
}

type probeKind int

const (
	kindEligible probeKind = iota // may be a probe
	kindNone                      // never a probe
	kindStreamed                  // a probe only as a last resort, with a deadline
)

// expireStreamedLocked frees the streamed probe's slot once it settled or its
// deadline passed. An expired probe's outcome still counts if it arrives in
// the same half-open period (see recordExpired).
func (b *Breaker) expireStreamedLocked(now time.Time) {
	sl := b.streamed
	switch {
	case sl == nil:
	case sl.state.Load() != pending:
		b.streamed = nil // settled: record freed the slot
	case !now.Before(sl.deadline) && sl.state.CompareAndSwap(pending, expired):
		b.inflight--
		b.streamed = nil
	}
}

func (b *Breaker) allow(kind probeKind, hold time.Duration) (done func(Outcome), ok bool) {
	state := new(atomic.Int32)
	now := b.now()
	b.mu.Lock()
	var from State
	changed := false
	if b.st == Open && !now.Before(b.openedAt.Add(b.openFor)) {
		from, changed = Open, true
		b.setLocked(HalfOpen)
		b.halfOpenAt = now
	}
	switch b.st {
	case Open:
		b.mu.Unlock()
		b.notify(changed, from, Open)
		return nil, false
	case HalfOpen:
		b.expireStreamedLocked(now)
		quiet := !now.Before(later(b.halfOpenAt, b.lastProbeAt).Add(b.openFor))
		refuse := kind == kindNone || kind == kindStreamed && (b.streamed != nil || !quiet)
		if refuse || b.inflight+b.passed >= b.probes {
			b.mu.Unlock()
			b.notify(changed, from, HalfOpen)
			return nil, false
		}
		b.inflight++
		if kind == kindStreamed {
			b.streamed = &streamedSlot{state: state, deadline: now.Add(hold)}
		} else {
			b.lastProbeAt = now
		}
	}
	st, gen := b.st, b.gen
	b.mu.Unlock()
	b.notify(changed, from, HalfOpen)

	var at int64 // bucket epoch the success was counted in, set before succeeded
	return func(o Outcome) {
		switch {
		case state.CompareAndSwap(pending, final):
			if o == LateFailure {
				o = Failure
			}
			epoch := b.record(st, gen, o)
			if o == Success {
				at = epoch
				state.Store(succeeded) // publishes at
			}
		case o == LateFailure && state.CompareAndSwap(succeeded, final):
			b.amend(st, gen, at)
		case state.CompareAndSwap(expired, final):
			if o == LateFailure {
				o = Failure
			}
			b.recordExpired(gen, o)
		}
	}, true
}

// amend turns the Success already recorded for a request admitted in state st
// during generation gen, counted in bucket epoch at, into a Failure.
//
// In closed state the success is converted in its own bucket while that is
// still in the window; otherwise the late failure counts as a failed request
// in the current bucket. A probe that fails after it was counted reopens a
// half-open breaker, and also the breaker its success just closed, but only
// within one bucket width of the close: a long stream that broke off later is
// an ordinary failure of the closed period. Requests from older generations
// are ignored.
func (b *Breaker) amend(st State, gen uint64, at int64) {
	now := b.now()
	b.mu.Lock()
	from := b.st
	changed := false
	trip := func(total, failures int) {
		if total >= b.minRequests && float64(failures) >= b.errorRate*float64(total) {
			b.openLocked(now)
			changed = true
		}
	}
	switch {
	case st == Closed && b.st == Closed && gen == b.gen:
		trip(b.convertLocked(now, at))
	case st == HalfOpen && b.st == HalfOpen && gen == b.gen:
		b.openLocked(now)
		changed = true
	case st == HalfOpen && b.st == Closed && gen+1 == b.gen:
		if now.Sub(b.closedAt) < b.width {
			b.openLocked(now)
			changed = true
		} else {
			trip(b.addLocked(now, true))
		}
	}
	to := b.st
	b.mu.Unlock()
	b.notify(changed, from, to)
}

// recordExpired applies the outcome of a streamed probe whose slot was freed
// at its deadline (inflight was already given back). In the same half-open
// period a success counts as a passed probe, so a route whose uploads all
// outlast the hold can still close, and a failure reopens; otherwise it is
// dropped.
func (b *Breaker) recordExpired(gen uint64, o Outcome) {
	now := b.now()
	b.mu.Lock()
	from := b.st
	changed := false
	if gen == b.gen && b.st == HalfOpen {
		switch o {
		case Failure:
			b.openLocked(now)
			changed = true
		case Success:
			b.passed++
			if b.passed >= b.probes {
				b.setLocked(Closed)
				b.closedAt = now
				changed = true
			}
		}
	}
	to := b.st
	b.mu.Unlock()
	b.notify(changed, from, to)
}

// record applies the outcome of a request admitted in state st during
// generation gen. It returns the epoch of the bucket a closed-state outcome
// was counted in (0 otherwise).
func (b *Breaker) record(st State, gen uint64, o Outcome) int64 {
	now := b.now()
	b.mu.Lock()
	if gen != b.gen {
		b.mu.Unlock()
		return 0
	}
	from := b.st
	changed := false
	failure := o == Failure
	var epoch int64
	switch {
	case st == Closed && o == Ignore:
	case st == Closed:
		epoch = b.epochOf(now)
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
				b.closedAt = now
				changed = true
			}
		}
	}
	to := b.st
	b.mu.Unlock()
	b.notify(changed, from, to)
	return epoch
}

func (b *Breaker) epochOf(now time.Time) int64 { return now.UnixNano() / int64(b.width) }

// bucketLocked returns the bucket for epoch, reset when it held an older one.
func (b *Breaker) bucketLocked(epoch int64) *bucket {
	slot := epoch % int64(b.nBuckets)
	if slot < 0 {
		slot += int64(b.nBuckets)
	}
	bk := &b.buckets[slot]
	if bk.epoch != epoch {
		*bk = bucket{epoch: epoch}
	}
	return bk
}

// windowLocked sums the buckets in the window ending at epoch.
func (b *Breaker) windowLocked(epoch int64) (total, failures int) {
	oldest := epoch - int64(b.nBuckets)
	for i := range b.buckets {
		if bk := &b.buckets[i]; bk.epoch > oldest && bk.epoch <= epoch {
			total += bk.total
			failures += bk.failures
		}
	}
	return total, failures
}

// addLocked counts one outcome in the current bucket and returns the totals
// over the window.
func (b *Breaker) addLocked(now time.Time, failure bool) (total, failures int) {
	epoch := b.epochOf(now)
	cur := b.bucketLocked(epoch)
	cur.total++
	if failure {
		cur.failures++
	}
	return b.windowLocked(epoch)
}

// convertLocked turns the success counted in bucket epoch at into a failure
// while that bucket is still in the window, or else counts a failed request
// in the current bucket, and returns the totals over the window.
func (b *Breaker) convertLocked(now time.Time, at int64) (total, failures int) {
	epoch := b.epochOf(now)
	if at > epoch-int64(b.nBuckets) && at <= epoch {
		if bk := b.bucketLocked(at); bk.total > bk.failures {
			bk.failures++
			return b.windowLocked(epoch)
		}
	}
	return b.addLocked(now, true)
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
	b.lastProbeAt = time.Time{}
	b.streamed = nil
	clear(b.buckets)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (b *Breaker) notify(changed bool, from, to State) {
	if changed && b.onChange != nil {
		b.onChange(from, to)
	}
}
