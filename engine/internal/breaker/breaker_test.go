package breaker

import (
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type transition struct{ from, to State }

type recorder struct {
	mu  sync.Mutex
	got []transition
}

func (r *recorder) fn(from, to State) {
	r.mu.Lock()
	r.got = append(r.got, transition{from, to})
	r.mu.Unlock()
}

func (r *recorder) list() []transition {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]transition(nil), r.got...)
}

var testCfg = config.Breaker{ErrorRate: 0.5, MinRequests: 4, OpenFor: 10 * time.Second}

func newTest(t *testing.T, opts ...Option) (*Breaker, *fakeClock, *recorder) {
	t.Helper()
	c := newClock()
	r := &recorder{}
	all := append([]Option{WithClock(c.Now), OnStateChange(r.fn)}, opts...)
	return New(testCfg, all...), c, r
}

func outcomeOf(failure bool) Outcome {
	if failure {
		return Failure
	}
	return Success
}

// call runs one request through the breaker and reports whether it was admitted.
func call(b *Breaker, failure bool) bool {
	done, ok := b.Allow()
	if ok {
		done(outcomeOf(failure))
	}
	return ok
}

func trip(t *testing.T, b *Breaker) {
	t.Helper()
	for range testCfg.MinRequests {
		if !call(b, true) {
			break
		}
	}
	if b.State() != Open {
		t.Fatalf("state = %v, want open", b.State())
	}
}

func TestStateString(t *testing.T) {
	cases := map[State]string{Closed: "closed", Open: "open", HalfOpen: "half_open", State(9): "unknown"}
	for s, want := range cases {
		if got := s.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", s, got, want)
		}
	}
}

func TestClosedStaysClosedBelowThreshold(t *testing.T) {
	b, _, r := newTest(t)
	// 3 failures: error rate 100% but fewer than MinRequests.
	for range 3 {
		call(b, true)
	}
	if b.State() != Closed {
		t.Fatalf("opened with fewer than MinRequests")
	}
	// 1 failure + many successes: rate below threshold.
	b2, _, _ := newTest(t)
	call(b2, true)
	for range 10 {
		call(b2, false)
	}
	if b2.State() != Closed || len(r.list()) != 0 {
		t.Fatalf("opened below error rate")
	}
	if got := b.RetryAfter(); got != 0 {
		t.Fatalf("RetryAfter closed = %v, want 0", got)
	}
}

func TestClosedToOpen(t *testing.T) {
	b, _, r := newTest(t)
	call(b, false)
	call(b, true)
	call(b, false)
	if b.State() != Closed {
		t.Fatal("opened too early")
	}
	call(b, true) // 2/4 = 0.5 >= 0.5
	if b.State() != Open {
		t.Fatalf("state = %v, want open", b.State())
	}
	if got := r.list(); len(got) != 1 || got[0] != (transition{Closed, Open}) {
		t.Fatalf("transitions = %v", got)
	}
}

func TestOpenRejectsUntilOpenFor(t *testing.T) {
	b, c, _ := newTest(t)
	trip(t, b)
	if _, ok := b.Allow(); ok {
		t.Fatal("open breaker admitted a request")
	}
	if got := b.RetryAfter(); got != 10*time.Second {
		t.Fatalf("RetryAfter = %v, want 10s", got)
	}
	c.Advance(8500 * time.Millisecond)
	if got := b.RetryAfter(); got != 2*time.Second {
		t.Fatalf("RetryAfter = %v, want 2s (ceil of 1.5s)", got)
	}
	c.Advance(1499 * time.Millisecond)
	if _, ok := b.Allow(); ok {
		t.Fatal("admitted before OpenFor elapsed")
	}
	if got := b.RetryAfter(); got != time.Second {
		t.Fatalf("RetryAfter = %v, want 1s minimum", got)
	}
	c.Advance(time.Millisecond)
	done, ok := b.Allow()
	if !ok {
		t.Fatal("not admitted after OpenFor")
	}
	if b.State() != HalfOpen {
		t.Fatalf("state = %v, want half_open", b.State())
	}
	if got := b.RetryAfter(); got != time.Second {
		t.Fatalf("RetryAfter half-open = %v, want 1s", got)
	}
	done(Success)
}

func TestHalfOpenAllProbesSucceedCloses(t *testing.T) {
	b, c, r := newTest(t, WithProbes(3))
	trip(t, b)
	c.Advance(10 * time.Second)
	var dones []func(Outcome)
	for range 3 {
		d, ok := b.Allow()
		if !ok {
			t.Fatal("probe rejected")
		}
		dones = append(dones, d)
	}
	if _, ok := b.Allow(); ok {
		t.Fatal("admitted more than the probe quota")
	}
	dones[0](Success)
	dones[1](Success)
	if _, ok := b.Allow(); ok {
		t.Fatal("finished probes freed quota")
	}
	if b.State() != HalfOpen {
		t.Fatal("closed before all probes succeeded")
	}
	dones[2](Success)
	if b.State() != Closed {
		t.Fatalf("state = %v, want closed", b.State())
	}
	want := []transition{{Closed, Open}, {Open, HalfOpen}, {HalfOpen, Closed}}
	got := r.list()
	if len(got) != len(want) {
		t.Fatalf("transitions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("transitions = %v, want %v", got, want)
		}
	}
	// Window starts clean after closing.
	for range 3 {
		call(b, true)
	}
	if b.State() != Closed {
		t.Fatal("old window leaked into the new closed period")
	}
}

func TestHalfOpenFailureReopens(t *testing.T) {
	b, c, r := newTest(t, WithProbes(3))
	trip(t, b)
	c.Advance(10 * time.Second)
	d1, _ := b.Allow()
	d2, _ := b.Allow()
	d1(Failure)
	if b.State() != Open {
		t.Fatalf("state = %v, want open", b.State())
	}
	if got := b.RetryAfter(); got != 10*time.Second {
		t.Fatalf("RetryAfter = %v, want a fresh 10s", got)
	}
	// A late probe result from the previous half-open period is ignored.
	d2(Success)
	if b.State() != Open {
		t.Fatal("stale probe changed state")
	}
	got := r.list()
	if got[len(got)-1] != (transition{HalfOpen, Open}) {
		t.Fatalf("transitions = %v", got)
	}
}

func TestStaleClosedResultIgnored(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(1))
	late, _ := b.Allow() // admitted while closed, finishes much later
	trip(t, b)
	c.Advance(10 * time.Second)
	probe, ok := b.Allow()
	if !ok {
		t.Fatal("probe rejected")
	}
	late(Failure)
	if b.State() != HalfOpen {
		t.Fatal("stale closed-state failure affected half-open")
	}
	probe(Success)
	if b.State() != Closed {
		t.Fatalf("state = %v, want closed", b.State())
	}
}

func TestDoneCalledTwice(t *testing.T) {
	b, _, _ := newTest(t)
	for range 3 {
		call(b, false)
	}
	done, _ := b.Allow()
	done(Success)
	done(Failure) // must be ignored
	for range 3 {
		d, _ := b.Allow()
		d(Failure)
		d(Failure)
		d(Failure)
	}
	// Recorded: 4 successes + 3 failures = 3/7 < 0.5. Double counting would trip it.
	if b.State() != Closed {
		t.Fatal("second done call was counted")
	}
}

func TestHalfOpenDoneTwiceDoesNotFreeQuota(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(2))
	trip(t, b)
	c.Advance(10 * time.Second)
	d1, _ := b.Allow()
	d1(Success)
	d1(Success)
	if b.State() != HalfOpen {
		t.Fatal("double done closed the breaker")
	}
	d2, ok := b.Allow()
	if !ok {
		t.Fatal("second probe rejected")
	}
	if _, ok := b.Allow(); ok {
		t.Fatal("quota exceeded")
	}
	d2(Success)
	if b.State() != Closed {
		t.Fatalf("state = %v, want closed", b.State())
	}
}

func TestWindowRolling(t *testing.T) {
	b, c, _ := newTest(t, WithBuckets(10, time.Second))
	for range 3 {
		call(b, true)
	}
	c.Advance(10 * time.Second) // the three failures age out
	call(b, true)
	if b.State() != Closed {
		t.Fatal("aged-out failures still counted")
	}
	// Aged out into a different slot (11s later): the old slot is not
	// overwritten, so only its age can exclude it.
	b3, c3, _ := newTest(t, WithBuckets(10, time.Second))
	for range 3 {
		call(b3, true)
	}
	c3.Advance(11 * time.Second)
	call(b3, true)
	if b3.State() != Closed {
		t.Fatal("failures older than the window, in a slot not reused, still counted")
	}
	// Failures 9s apart are still in the same 10s window.
	b2, c2, _ := newTest(t, WithBuckets(10, time.Second))
	for range 3 {
		call(b2, true)
	}
	c2.Advance(9 * time.Second)
	call(b2, true)
	if b2.State() != Open {
		t.Fatal("failures inside the window were dropped")
	}
}

func TestDefaults(t *testing.T) {
	b := New(config.Breaker{ErrorRate: 0.5})
	if b.minRequests != 1 || b.openFor != DefaultOpenFor || b.probes != DefaultProbes ||
		b.nBuckets != DefaultBuckets || b.width != DefaultBucketWidth {
		t.Fatalf("unexpected defaults: %+v", b)
	}
	b = New(testCfg, WithProbes(0), WithBuckets(0, 0), WithClock(nil))
	if b.probes != DefaultProbes || b.nBuckets != DefaultBuckets || b.now == nil {
		t.Fatal("invalid options were not ignored")
	}
	if !call(b, false) {
		t.Fatal("real clock breaker rejected")
	}
}

func TestZeroErrorRateNeedsAFailure(t *testing.T) {
	b := New(config.Breaker{ErrorRate: 0, MinRequests: 2, OpenFor: time.Second})
	for range 10 {
		call(b, false)
	}
	if b.State() != Closed {
		t.Fatal("opened without any failure")
	}
	call(b, true)
	if b.State() != Open {
		t.Fatal("did not open on first failure")
	}
}

func TestConcurrentHalfOpenQuota(t *testing.T) {
	const probes = 3
	for range 50 {
		b, c, _ := newTest(t, WithProbes(probes))
		trip(t, b)
		c.Advance(10 * time.Second)

		// Every goroutine calls Allow while no probe has finished yet, so the
		// quota alone decides how many get through.
		var (
			mu    sync.Mutex
			dones []func(Outcome)
			wg    sync.WaitGroup
			start = make(chan struct{})
		)
		for range 64 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if done, ok := b.Allow(); ok {
					mu.Lock()
					dones = append(dones, done)
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if len(dones) != probes {
			t.Fatalf("admitted %d concurrent probes, quota %d", len(dones), probes)
		}
		for _, d := range dones {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d(Success)
			}()
		}
		wg.Wait()
		if b.State() != Closed {
			t.Fatalf("all probes succeeded but state = %v", b.State())
		}
	}
}

func TestConcurrentClosedTraffic(t *testing.T) {
	b, _, _ := newTest(t)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				if done, ok := b.Allow(); ok {
					done(outcomeOf((i+j)%3 == 0))
				}
				_ = b.State()
				_ = b.RetryAfter()
			}
		}()
	}
	wg.Wait()
}

// TestPropertyRandomTraffic drives the breaker with seeded random traffic and
// checks invariants against an independent model of the window.
func TestPropertyRandomTraffic(t *testing.T) {
	for seed := int64(1); seed <= 200; seed++ {
		rng := rand.New(rand.NewSource(seed))
		cfg := config.Breaker{
			ErrorRate:   0.1 + rng.Float64()*0.8,
			MinRequests: 1 + rng.Intn(20),
			OpenFor:     time.Duration(1+rng.Intn(5)) * time.Second,
		}
		probes := 1 + rng.Intn(4)
		c := newClock()
		var last transition
		b := New(cfg, WithClock(c.Now), WithProbes(probes), WithBuckets(10, time.Second),
			OnStateChange(func(from, to State) { last = transition{from, to} }))

		type outcome struct {
			at      time.Time
			failure bool
		}
		var window []outcome // outcomes recorded in the current closed period
		var openedAt time.Time
		halfAdmitted := 0

		for step := range 2000 {
			c.Advance(time.Duration(rng.Intn(400)) * time.Millisecond)
			now := c.Now()
			before := b.State()
			done, ok := b.Allow()

			if before == Open && now.Sub(openedAt) < cfg.OpenFor && ok {
				t.Fatalf("seed %d step %d: admitted while open before OpenFor", seed, step)
			}
			if b.State() == HalfOpen && ok {
				halfAdmitted++
				if halfAdmitted > probes {
					t.Fatalf("seed %d step %d: %d probes admitted, quota %d", seed, step, halfAdmitted, probes)
				}
			}
			if !ok {
				continue
			}
			admittedIn := b.State()
			failure := rng.Float64() < 0.3
			done(outcomeOf(failure))
			after := b.State()

			if admittedIn == Closed {
				window = append(window, outcome{now, failure})
				// Keep only outcomes whose 1s bucket is within the last 10 buckets.
				cur := now.UnixNano() / int64(time.Second)
				kept := window[:0]
				for _, o := range window {
					if o.at.UnixNano()/int64(time.Second) > cur-10 {
						kept = append(kept, o)
					}
				}
				window = kept
				if after == Open {
					if len(window) < cfg.MinRequests {
						t.Fatalf("seed %d step %d: opened with %d < %d requests in window",
							seed, step, len(window), cfg.MinRequests)
					}
					fails := 0
					for _, o := range window {
						if o.failure {
							fails++
						}
					}
					if float64(fails) < cfg.ErrorRate*float64(len(window)) {
						t.Fatalf("seed %d step %d: opened at rate %d/%d < %.2f",
							seed, step, fails, len(window), cfg.ErrorRate)
					}
				}
			}
			if after == Open && before != Open || after == Open && admittedIn == HalfOpen {
				openedAt = now
				window = nil
				halfAdmitted = 0
				if last.to != Open {
					t.Fatalf("seed %d step %d: missing transition callback", seed, step)
				}
			}
			if after == Closed && admittedIn == HalfOpen {
				if halfAdmitted != probes || last != (transition{HalfOpen, Closed}) {
					t.Fatalf("seed %d step %d: closed after %d/%d probes", seed, step, halfAdmitted, probes)
				}
				window = nil
				halfAdmitted = 0
			}
		}
	}
}

func TestIgnoreInClosedCountsNothing(t *testing.T) {
	b, _, _ := newTest(t)
	// Ignored requests neither trip nor dilute: 3 failures plus 100 ignored
	// requests are still 3 failures out of 3 recorded.
	for range 100 {
		d, _ := b.Allow()
		d(Ignore)
	}
	for range 3 {
		call(b, true)
	}
	if b.State() != Closed {
		t.Fatal("ignored requests counted towards min_requests")
	}
	call(b, true)
	if b.State() != Open {
		t.Fatalf("state = %v, want open after 4 failures of 4 recorded", b.State())
	}
}

func TestIgnoreInHalfOpenFreesSlotOnly(t *testing.T) {
	b, c, _ := newTest(t)
	trip(t, b)
	c.Advance(10 * time.Second)
	for i := 0; i < 3*DefaultProbes; i++ {
		d, ok := b.Allow()
		if !ok {
			t.Fatalf("probe %d rejected: an ignored probe must free its slot", i)
		}
		d(Ignore)
	}
	if b.State() != HalfOpen {
		t.Fatalf("state = %v after ignored probes, want half_open", b.State())
	}
	for range DefaultProbes {
		call(b, false)
	}
	if b.State() != Closed {
		t.Fatalf("state = %v, want closed", b.State())
	}
}

// A probe admitted in one half-open period that finishes after the breaker
// reopened and went half-open again must not touch the new period's quota.
func TestStaleHalfOpenProbeIgnored(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(2))
	trip(t, b)
	c.Advance(10 * time.Second)
	stale, _ := b.Allow()
	fail, _ := b.Allow()
	fail(Failure) // reopens
	c.Advance(10 * time.Second)
	d1, ok1 := b.Allow()
	d2, ok2 := b.Allow()
	if !ok1 || !ok2 {
		t.Fatal("new half-open period must admit its probes")
	}
	stale(Success) // from the previous generation: ignored
	if _, ok := b.Allow(); ok {
		t.Fatal("stale probe freed a slot or counted: quota exceeded")
	}
	d1(Success)
	if b.State() != HalfOpen {
		t.Fatal("stale success counted towards closing")
	}
	d2(Success)
	if b.State() != Closed {
		t.Fatalf("state = %v, want closed", b.State())
	}
}

// A request admitted while closed that fails after the breaker opened must
// not extend the open period.
func TestStaleClosedFailureDoesNotExtendOpen(t *testing.T) {
	b, c, _ := newTest(t)
	late, _ := b.Allow()
	trip(t, b)
	c.Advance(9 * time.Second)
	late(Failure)
	c.Advance(time.Second)
	if _, ok := b.Allow(); !ok {
		t.Fatal("stale failure extended the open period")
	}
}

func TestLateFailureAmendsSuccess(t *testing.T) {
	b, _, _ := newTest(t)
	for range 3 {
		call(b, false)
	}
	d, _ := b.Allow()
	d(Success)
	d(LateFailure)
	d(LateFailure) // amends once only
	// 3 successes + 1 failure = 1/4; a second amend would make it 2/4 and trip.
	if b.State() != Closed {
		t.Fatal("the request was amended twice")
	}
	call(b, true) // 2/5
	if b.State() != Closed {
		t.Fatal("tripped at 2/5")
	}
	// 3/6 trips. Counting the amended request twice (3/7) would not.
	call(b, true)
	if b.State() != Open {
		t.Fatalf("state = %v, want open", b.State())
	}
}

func TestLateFailureConvertsItsOwnBucket(t *testing.T) {
	b, c, _ := newTest(t)
	d, _ := b.Allow()
	d(Success)
	c.Advance(2 * time.Second)
	call(b, true)
	// The success two buckets back becomes the failure: 2 requests, 2
	// failures. Adding a new failed request instead would leave 3 requests.
	d(LateFailure)
	call(b, false)
	if b.State() != Closed { // 3 requests: below MinRequests
		t.Fatal("the late failure was counted as a request of its own")
	}

	// Once its bucket has left the window, the late failure counts as a
	// failed request; no other request's success is converted.
	b, c, _ = newTest(t)
	d, _ = b.Allow()
	d(Success)
	c.Advance(11 * time.Second)
	for range 3 {
		call(b, false)
	}
	d(LateFailure) // 3 successes + 1 failure
	call(b, true)  // 2/5; converting another success would make it 2/4
	if b.State() != Closed {
		t.Fatal("a late failure converted another request's success")
	}
}

func TestLateFailureFromEarlierGenerationIgnored(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(1))
	d, _ := b.Allow()
	d(Success)
	trip(t, b)
	c.Advance(10 * time.Second)
	call(b, false) // the probe closes the breaker
	for range 3 {
		call(b, false)
	}
	d(LateFailure) // admitted two generations ago
	call(b, true)
	call(b, true)
	// 3 successes + 2 failures = 2/5. Counting the stale late failure in the
	// new window would make it 3/6 and trip.
	if b.State() != Closed {
		t.Fatal("a late failure from an earlier closed period changed the new window")
	}
}

func TestLateFailureLongAfterCloseIsAClosedFailure(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(1))
	trip(t, b)
	c.Advance(10 * time.Second)
	d, ok := b.Allow()
	if !ok {
		t.Fatal("probe rejected")
	}
	d(Success) // a long stream's headers close the breaker
	for range 3600 {
		c.Advance(time.Second)
		call(b, false)
	}
	d(LateFailure) // the stream breaks off an hour later
	if b.State() != Closed {
		t.Fatalf("state = %v: an hour-old probe reopened a healthy breaker", b.State())
	}
}

func TestLateFailureAfterOtherOutcomes(t *testing.T) {
	b, _, _ := newTest(t)
	for _, first := range []Outcome{Failure, Ignore} {
		d, _ := b.Allow()
		d(first)
		d(LateFailure) // ignored: only a success can be amended
	}
	d, _ := b.Allow()
	d(LateFailure) // reported first: a plain failure
	call(b, false)
	call(b, false)
	// Recorded: 2 failures + 2 successes = 2/4, the Ignore counts nothing.
	if b.State() != Open {
		t.Fatalf("state = %v, want open", b.State())
	}
}

func TestLateFailureReopensHalfOpen(t *testing.T) {
	for _, probes := range []int{1, 2} {
		b, c, _ := newTest(t, WithProbes(probes))
		trip(t, b)
		c.Advance(10 * time.Second)
		d, ok := b.Allow()
		if !ok {
			t.Fatal("probe rejected")
		}
		d(Success) // with one probe this closes the breaker
		d(LateFailure)
		if b.State() != Open {
			t.Fatalf("probes %d: state = %v, want open", probes, b.State())
		}
	}
}

func TestLateFailureAgedOutKeepsTheSlotsLiveCounts(t *testing.T) {
	b, c, _ := newTest(t)
	d, _ := b.Allow()
	d(Success)
	c.Advance(10 * time.Second) // one full window: the same slot, a new bucket
	for range 3 {
		call(b, false)
	}
	// The success has left the window: a failed request of its own, and the
	// three live successes sharing its slot must survive (3 + 1 failure).
	d(LateFailure)
	call(b, true)
	call(b, false)
	call(b, false)
	// 5 successes + 2 failures = 2/7. Wiping the slot would leave 2/4 and trip.
	if b.State() != Closed {
		t.Fatal("the late failure wiped the live bucket in its old slot")
	}
}

// Requests that cannot be probes are refused while half-open (and while
// open), admitted while closed; a probe keeps its slot however long its
// answer takes.
func TestAllowProbeEligibility(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(1))
	if done, ok := b.AllowProbe(false); !ok {
		t.Fatal("closed breaker refused a request that cannot be a probe")
	} else {
		done(Success)
	}
	trip(t, b)
	if _, ok := b.AllowProbe(false); ok {
		t.Fatal("open breaker admitted a request")
	}
	c.Advance(testCfg.OpenFor)
	if _, ok := b.AllowProbe(false); ok {
		t.Fatal("half-open breaker admitted a request that cannot be a probe")
	}
	probe, ok := b.AllowProbe(true)
	if !ok {
		t.Fatal("half-open breaker refused an eligible probe")
	}
	c.Advance(10 * testCfg.OpenFor) // a slow but healthy upstream
	if _, ok := b.Allow(); ok {
		t.Fatal("probe slot freed before the probe settled")
	}
	probe(Success)
	if b.State() != Closed {
		t.Fatalf("state = %v after a slow successful probe, want closed", b.State())
	}
}

// A streamed request is a half-open probe only after open_for without an
// eligible probe, one at a time, and loses its slot (outcome ignored) after
// its hold time.
func TestAllowStreamedLastResort(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(2))
	trip(t, b)
	c.Advance(testCfg.OpenFor)
	if _, ok := b.AllowStreamed(time.Second); ok {
		t.Fatal("streamed request admitted as soon as the breaker went half-open")
	}
	c.Advance(testCfg.OpenFor - time.Millisecond)
	if _, ok := b.AllowStreamed(time.Second); ok {
		t.Fatal("streamed request admitted before open_for without eligible probes")
	}
	c.Advance(time.Millisecond)
	stalled, ok := b.AllowStreamed(time.Second)
	if !ok {
		t.Fatal("streamed request refused after open_for without eligible probes")
	}
	if _, ok := b.AllowStreamed(time.Second); ok {
		t.Fatal("a second streamed probe was admitted while one holds a slot")
	}
	// The hold is at least open_for (10s here).
	c.Advance(testCfg.OpenFor)
	next, ok := b.AllowStreamed(time.Second)
	if !ok {
		t.Fatal("expired streamed probe still holds its slot")
	}
	stalled(Ignore) // a client that left; late successes and failures count (see below)
	if b.State() != HalfOpen {
		t.Fatalf("an ignored late outcome changed the state to %v", b.State())
	}
	next(Success)
	last, ok := b.AllowStreamed(time.Second)
	if !ok {
		t.Fatal("settled streamed probe did not free the streamed slot")
	}
	last(Success)
	if b.State() != Closed {
		t.Fatalf("state = %v after two successful streamed probes, want closed", b.State())
	}
}

// A streamed probe that outlived its hold still counts when it settles in
// the same half-open period: a late success is a passed probe, a late
// failure reopens.
func TestExpiredStreamedProbeLateOutcomeCounts(t *testing.T) {
	b, c, _ := newTest(t, WithProbes(1))
	trip(t, b)
	c.Advance(testCfg.OpenFor)
	b.AllowStreamed(0) // goes half-open, refused (not yet quiet)
	c.Advance(testCfg.OpenFor)
	slow, ok := b.AllowStreamed(time.Second)
	if !ok {
		t.Fatal("streamed probe refused")
	}
	c.Advance(2 * testCfg.OpenFor) // past its hold
	if _, ok := b.AllowStreamed(time.Second); !ok {
		t.Fatal("expired streamed probe still holds the slot")
	}
	slow(Success)
	if b.State() != Closed {
		t.Fatalf("state = %v after the late success of an expired probe, want closed", b.State())
	}

	b2, c2, _ := newTest(t, WithProbes(1))
	trip(t, b2)
	c2.Advance(testCfg.OpenFor)
	b2.AllowStreamed(0)
	c2.Advance(testCfg.OpenFor)
	bad, _ := b2.AllowStreamed(time.Second)
	c2.Advance(2 * testCfg.OpenFor)
	b2.AllowStreamed(time.Second) // expires it
	bad(Failure)
	if b2.State() != Open {
		t.Fatalf("state = %v after the late failure of an expired probe, want open", b2.State())
	}
}
