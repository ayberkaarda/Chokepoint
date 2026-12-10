package stats

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 250_000_000)} }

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

const maxRelErr = 1.0 / 64

func TestBucketLayout(t *testing.T) {
	if got := bucketLower(numBuckets); got != maxTrackable {
		t.Fatalf("top bound = %d, want %d", got, maxTrackable)
	}
	for i := 0; i < numBuckets; i++ {
		lo, hi := bucketLower(i), bucketUpper(i)
		if hi <= lo {
			t.Fatalf("bucket %d empty: [%d,%d)", i, lo, hi)
		}
		if bucketIndex(lo) != i || bucketIndex(hi-1) != i {
			t.Fatalf("bucket %d bounds [%d,%d) map to %d/%d", i, lo, hi, bucketIndex(lo), bucketIndex(hi-1))
		}
	}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 200_000; n++ {
		v := int64(math.Exp(rng.Float64() * math.Log(float64(maxTrackable-1))))
		mid := bucketMid(bucketIndex(v))
		if v > 0 && math.Abs(float64(mid-v))/float64(v) > maxRelErr {
			t.Fatalf("value %d represented as %d", v, mid)
		}
	}
	if bucketIndex(-5) != 0 || bucketIndex(math.MaxInt64) != numBuckets-1 {
		t.Fatal("out-of-range values not clamped")
	}
}

func exactQuantile(sorted []time.Duration, q float64) time.Duration {
	rank := int(math.Ceil(q * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	return sorted[rank-1]
}

func TestPercentileAccuracy(t *testing.T) {
	dists := map[string]func(r *rand.Rand) time.Duration{
		"lognormal": func(r *rand.Rand) time.Duration {
			return time.Duration(math.Exp(math.Log(20e6) + r.NormFloat64()))
		},
		"bimodal": func(r *rand.Rand) time.Duration {
			if r.Float64() < 0.9 {
				return time.Duration(2e6 + r.NormFloat64()*3e5)
			}
			return time.Duration(300e6 + r.NormFloat64()*40e6)
		},
		"wide": func(r *rand.Rand) time.Duration {
			return time.Duration(math.Exp(r.Float64() * math.Log(60e9)))
		},
	}
	for name, gen := range dists {
		for seed := int64(1); seed <= 3; seed++ {
			t.Run(fmt.Sprintf("%s/seed%d", name, seed), func(t *testing.T) {
				clk := newClock()
				e := New(WithClock(clk.Now))
				rng := rand.New(rand.NewSource(seed))
				samples := make([]time.Duration, 0, 100_000)
				for i := 0; i < 100_000; i++ {
					d := gen(rng)
					if d < 0 {
						d = 0
					}
					samples = append(samples, d)
					e.Record("r", 200, d)
					if i%2000 == 1999 {
						clk.Advance(time.Second)
					}
				}
				sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
				s := e.Snapshot("r", 5*time.Minute)
				if s.Count != int64(len(samples)) {
					t.Fatalf("count = %d, want %d", s.Count, len(samples))
				}
				if s.Max != samples[len(samples)-1] {
					t.Fatalf("max = %v, want %v", s.Max, samples[len(samples)-1])
				}
				for _, c := range []struct {
					q   float64
					got time.Duration
				}{{0.50, s.P50}, {0.95, s.P95}, {0.99, s.P99}} {
					want := exactQuantile(samples, c.q)
					if rel := math.Abs(float64(c.got-want)) / float64(want); rel > maxRelErr {
						t.Errorf("p%v = %v, exact %v, rel err %.4f > %.4f", c.q*100, c.got, want, rel, maxRelErr)
					}
				}
				if len(s.Buckets) == 0 || len(s.Buckets) > displayBuckets {
					t.Fatalf("display buckets = %d", len(s.Buckets))
				}
				var sum int64
				for i, b := range s.Buckets {
					sum += b.Count
					if i > 0 && b.UpperBound <= s.Buckets[i-1].UpperBound {
						t.Fatal("display buckets not ascending")
					}
				}
				if sum != s.Count {
					t.Fatalf("display buckets sum %d, want %d", sum, s.Count)
				}
			})
		}
	}
}

func TestWindowAgingAndGaps(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now), WithHistory(time.Minute))

	for i := 0; i < 10; i++ {
		e.Record("r", 200, time.Millisecond)
	}
	e.Record("r", 503, 50*time.Millisecond)
	clk.Advance(2 * time.Second)
	for i := 0; i < 5; i++ {
		e.Record("r", 404, 2*time.Millisecond)
	}
	// Windows hold complete seconds only: the current one counts once it ends.
	if got := e.Snapshot("r", 10*time.Second); got.Count != 11 {
		t.Fatalf("running second counted: count = %d, want 11", got.Count)
	}
	clk.Advance(time.Second)

	s := e.Snapshot("r", 10*time.Second)
	if s.Count != 16 || s.Errors != 1 {
		t.Fatalf("count/errors = %d/%d, want 16/1", s.Count, s.Errors)
	}
	if s.Codes[2] != 10 || s.Codes[4] != 5 || s.Codes[5] != 1 || len(s.Codes) != 3 {
		t.Fatalf("codes = %v", s.Codes)
	}
	if math.Abs(s.ErrorRate-1.0/16) > 1e-12 {
		t.Fatalf("error rate = %v", s.ErrorRate)
	}
	if s.Max != 50*time.Millisecond {
		t.Fatalf("max = %v", s.Max)
	}
	// The route exists for 3 complete seconds of the window, so RPS is over 3s.
	if math.Abs(s.RPS-16.0/3) > 1e-9 {
		t.Fatalf("rps = %v, want 16/3", s.RPS)
	}
	if got := e.Snapshot("r", time.Second); got.Count != 5 || got.Window != time.Second {
		t.Fatalf("1s window count = %d window %v", got.Count, got.Window)
	}
	if got := e.Snapshot("r", 0); got.Window != time.Minute || got.Count != 16 {
		t.Fatalf("full window = %v count %d", got.Window, got.Count)
	}
	if got := e.Snapshot("r", time.Hour); got.Window != time.Minute {
		t.Fatalf("window not capped: %v", got.Window)
	}

	pts := e.Series("r", 4)
	if len(pts) != 4 {
		t.Fatalf("series len = %d", len(pts))
	}
	wantCounts := []int64{0, 11, 0, 5}
	for i, p := range pts {
		if p.Count != wantCounts[i] {
			t.Fatalf("series[%d].count = %d, want %d (%v)", i, p.Count, wantCounts[i], pts)
		}
		if i > 0 && p.Time.Sub(pts[i-1].Time) != time.Second {
			t.Fatal("series not one second apart")
		}
	}
	if pts[1].Errors != 1 || pts[1].P50 < 980*time.Microsecond || pts[1].P50 > 1020*time.Microsecond {
		t.Fatalf("series[1] = %+v", pts[1])
	}
	if pts[3].Time.Unix() != clk.Now().Unix()-1 {
		t.Fatal("series does not end at the last complete second")
	}

	// The first batch ages out of a 2s window, then out of everything.
	clk.Advance(time.Second)
	if got := e.Snapshot("r", 2*time.Second); got.Count != 5 {
		t.Fatalf("after aging count = %d, want 5", got.Count)
	}
	clk.Advance(58 * time.Second)
	if got := e.Snapshot("r", time.Minute); got.Count != 5 {
		t.Fatalf("at edge count = %d, want 5", got.Count)
	}
	clk.Advance(time.Second)
	if got := e.Snapshot("r", time.Minute); got.Count != 0 || got.P99 != 0 || len(got.Buckets) != 0 {
		t.Fatalf("expired data still visible: %+v", got)
	}
}

func TestRingReuseClearsOldSecond(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now), WithHistory(10*time.Second))
	for i := 0; i < 7; i++ {
		e.Record("r", 200, time.Second)
	}
	// ringLen is history+1, so this lands on the same slot.
	clk.Advance(11 * time.Second)
	e.Record("r", 200, time.Millisecond)
	clk.Advance(time.Second)
	s := e.Snapshot("r", 10*time.Second)
	if s.Count != 1 || s.Max != time.Millisecond {
		t.Fatalf("recycled slot kept old data: count %d max %v", s.Count, s.Max)
	}
}

func TestClockJumps(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now), WithHistory(time.Minute))
	for i := 0; i < 5; i++ {
		e.Record("r", 200, time.Millisecond)
	}

	// Backwards by 2s: lands on an unused slot and is kept.
	clk.Advance(-2 * time.Second)
	for i := 0; i < 3; i++ {
		e.Record("r", 200, time.Millisecond)
	}
	clk.Advance(time.Second)
	if got := e.Snapshot("r", time.Second); got.Count != 3 {
		t.Fatalf("after backward jump count = %d, want 3", got.Count)
	}
	clk.Advance(2 * time.Second) // one second after the first batch
	if got := e.Snapshot("r", 5*time.Second); got.Count != 8 {
		t.Fatalf("after return count = %d, want 8", got.Count)
	}

	// Backwards by more than the history onto a slot that holds a later
	// second: the record is dropped and the newer data survives.
	clk.Advance(-62 * time.Second)
	e.Record("r", 200, time.Hour)
	clk.Advance(62 * time.Second)
	if got := e.Snapshot("r", 5*time.Second); got.Count != 8 || got.Max != time.Millisecond {
		t.Fatalf("stale record overwrote newer slot: count %d max %v", got.Count, got.Max)
	}

	// Forward by far more than the history: everything is stale.
	clk.Advance(time.Hour)
	if got := e.Snapshot("r", time.Minute); got.Count != 0 {
		t.Fatalf("after forward jump count = %d", got.Count)
	}
	for _, p := range e.Series("r", 60) {
		if p.Count != 0 {
			t.Fatalf("after forward jump series = %+v", p)
		}
	}
	e.Record("r", 200, time.Millisecond)
	clk.Advance(time.Second)
	if got := e.Snapshot("r", time.Minute); got.Count != 1 {
		t.Fatalf("after forward jump new count = %d", got.Count)
	}
}

func TestRoutesForgetAndUnknown(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	e.Record("b", 200, time.Millisecond)
	e.Record("a", 200, time.Millisecond)
	if got := e.Routes(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("routes = %v", got)
	}
	e.Forget("a")
	e.Forget("missing")
	if got := e.Routes(); len(got) != 1 || got[0] != "b" {
		t.Fatalf("routes after forget = %v", got)
	}
	s := e.Snapshot("a", time.Minute)
	if s.Count != 0 || s.Route != "a" || s.Buckets == nil || s.Codes == nil {
		t.Fatalf("unknown snapshot = %+v", s)
	}
	pts := e.Series("a", 30)
	if len(pts) != 30 || pts[29].Count != 0 {
		t.Fatalf("unknown series = %d points", len(pts))
	}
	e.Record("a", 200, time.Millisecond)
	clk.Advance(time.Second)
	if got := e.Snapshot("a", time.Minute); got.Count != 1 {
		t.Fatalf("re-added route count = %d", got.Count)
	}
	if len(e.Series("b", 0)) != 1 || len(e.Series("b", 10_000)) != 300 {
		t.Fatal("series length not clamped")
	}
}

func TestStatusClasses(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	for _, code := range []int{0, 101, 200, 302, 499, 500, 599, 600, -1} {
		e.Record("r", code, time.Millisecond)
	}
	clk.Advance(time.Second)
	s := e.Snapshot("r", time.Second)
	want := map[int]int64{0: 3, 1: 1, 2: 1, 3: 1, 4: 1, 5: 2}
	for k, v := range want {
		if s.Codes[k] != v {
			t.Fatalf("codes = %v, want %v", s.Codes, want)
		}
	}
	if s.Errors != 2 {
		t.Fatalf("errors = %d", s.Errors)
	}
}

func TestJSONShape(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	e.Record("orders", 200, 1500*time.Microsecond)
	e.Record("orders", 503, 3*time.Millisecond)
	clk.Advance(time.Second)
	raw, err := json.Marshal(e.Snapshot("orders", time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"route", "window_s", "count", "errors", "rps", "error_rate",
		"p50_ms", "p95_ms", "p99_ms", "max_ms", "buckets", "codes"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("missing key %q in %s", k, raw)
		}
	}
	if got["window_s"].(float64) != 60 || got["max_ms"].(float64) != 3 {
		t.Fatalf("bad durations in %s", raw)
	}
	codes := got["codes"].(map[string]any)
	if codes["2xx"].(float64) != 1 || codes["5xx"].(float64) != 1 {
		t.Fatalf("bad codes in %s", raw)
	}
	b := got["buckets"].([]any)[0].(map[string]any)
	if _, ok := b["le_ms"]; !ok {
		t.Fatalf("bucket shape in %s", raw)
	}

	raw, err = json.Marshal(e.Series("orders", 1))
	if err != nil {
		t.Fatal(err)
	}
	var pts []map[string]any
	if err := json.Unmarshal(raw, &pts); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"time", "count", "errors", "p50_ms", "p99_ms"} {
		if _, ok := pts[0][k]; !ok {
			t.Fatalf("missing key %q in %s", k, raw)
		}
	}

	raw, err = json.Marshal(e.Snapshot("none", time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["buckets"] == nil || got["codes"] == nil {
		t.Fatalf("empty snapshot has null collections: %s", raw)
	}
}

func TestConcurrentWritersAndReaders(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	const writers, perWriter = 16, 5000
	routes := []string{"a", "b", "c", "d"}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, r := range e.Routes() {
					s := e.Snapshot(r, time.Minute)
					if s.P50 > s.P99 || s.P99 > s.Max {
						t.Errorf("inconsistent snapshot %+v", s)
						return
					}
					_ = e.Series(r, 10)
				}
				e.Forget("scratch")
			}
		}()
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < perWriter; i++ {
				e.Record(routes[(w+i)%len(routes)], 200+rng.Intn(4)*100, time.Duration(rng.Int63n(int64(time.Second))))
				if i%500 == 0 {
					e.Record("scratch", 200, time.Millisecond)
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	clk.Advance(time.Second)

	var total int64
	for _, r := range routes {
		total += e.Snapshot(r, 5*time.Minute).Count
	}
	if total != writers*perWriter {
		t.Fatalf("total = %d, want %d", total, writers*perWriter)
	}
}

func TestRecordDoesNotAllocate(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	e.Record("orders", 200, time.Millisecond)
	allocs := testing.AllocsPerRun(1000, func() {
		e.Record("orders", 200, 3*time.Millisecond)
		e.Record("orders", 503, 40*time.Millisecond)
	})
	if allocs != 0 {
		t.Fatalf("Record allocates %v times per run", allocs)
	}
	// Recycling a slot after the ring wraps must not allocate either.
	for i := 0; i < 302; i++ {
		clk.Advance(time.Second)
		e.Record("orders", 200, time.Millisecond)
	}
	allocs = testing.AllocsPerRun(100, func() {
		clk.Advance(time.Second)
		e.Record("orders", 200, time.Millisecond)
	})
	if allocs != 0 {
		t.Fatalf("Record on a recycled slot allocates %v times per run", allocs)
	}
}

func BenchmarkRecord(b *testing.B) {
	e := New()
	routes := []string{"orders", "users", "search", "health"}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			e.Record(routes[i&3], 200, time.Duration(i&0xffff)*time.Microsecond)
			i++
		}
	})
}

func BenchmarkRecordSingleRoute(b *testing.B) {
	e := New()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			e.Record("orders", 200, time.Duration(i&0xffff)*time.Microsecond)
			i++
		}
	})
}

func BenchmarkSnapshot5m(b *testing.B) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	rng := rand.New(rand.NewSource(1))
	for s := 0; s < 300; s++ {
		for i := 0; i < 100; i++ {
			e.Record("orders", 200, time.Duration(rng.Int63n(int64(time.Second))))
		}
		clk.Advance(time.Second)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = e.Snapshot("orders", 5*time.Minute)
	}
}

// TestQuantileRank pins the nearest-rank rule: the q-quantile of n samples is
// the ceil(q*n)-th smallest.
func TestQuantileRank(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	for _, d := range []time.Duration{time.Millisecond, 10 * time.Millisecond, 100 * time.Millisecond} {
		e.Record("r", 200, d)
	}
	clk.Advance(time.Second)
	s := e.Snapshot("r", time.Second)
	near := func(got, want time.Duration) bool {
		return math.Abs(float64(got-want)) <= float64(want)*maxRelErr
	}
	// ceil(0.5*3) = 2: the middle sample; floor would pick the first.
	if !near(s.P50, 10*time.Millisecond) {
		t.Errorf("p50 = %v, want about 10ms", s.P50)
	}
	if s.P99 != 100*time.Millisecond && !near(s.P99, 100*time.Millisecond) {
		t.Errorf("p99 = %v, want about 100ms", s.P99)
	}
}

// TestPercentileAboveTrackable: ranks in the overflow bucket report the exact
// maximum instead of the bucket's meaningless midpoint.
func TestPercentileAboveTrackable(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	for i := 0; i < 99; i++ {
		e.Record("r", 200, 100*time.Second)
	}
	e.Record("r", 200, 200*time.Second)
	clk.Advance(time.Second)
	s := e.Snapshot("r", time.Second)
	if s.P50 != 200*time.Second || s.P99 != 200*time.Second || s.Max != 200*time.Second {
		t.Errorf("p50 %v p99 %v max %v, want all 200s", s.P50, s.P99, s.Max)
	}
}

// TestOneSecondWindowIsAFullSecond: queried at any phase of the running
// second, a one-second snapshot of a steady 1000 req/s stream reports one
// full second: 1000 requests and 1000 req/s.
func TestOneSecondWindowIsAFullSecond(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_100, 0)}
	e := New(WithClock(clk.Now))
	for range 3000 {
		e.Record("r", 200, time.Millisecond)
		clk.Advance(time.Millisecond)
	}
	for _, phase := range []time.Duration{0, 200 * time.Millisecond, 999 * time.Millisecond} {
		// Keep recording during the running second: it must not count.
		e.Record("r", 200, time.Millisecond)
		clk.Advance(phase)
		s := e.Snapshot("r", time.Second)
		if s.Count != 1000 || s.RPS != 1000 {
			t.Errorf("phase %v: count %d rps %v, want 1000 and 1000", phase, s.Count, s.RPS)
		}
		clk.Advance(-phase)
	}
}

// TestReaderDiscardsSlotRecycledDuringCopy drives the torn-read check in
// route.add: a writer wraps the ring onto the slot while a reader copies it.
// Without the re-check the reader would report the new second's counts as
// the old second's.
func TestReaderDiscardsSlotRecycledDuringCopy(t *testing.T) {
	r := &route{slots: make([]atomic.Pointer[slot], 3)}
	r.slotFor(10, 3).count.Store(7)
	testHookAfterCopy = func() { r.slotFor(13, 3).count.Add(1) } // same ring position
	defer func() { testHookAfterCopy = nil }()
	a, tmp := new(agg), new(agg)
	if r.add(a, 10, 3, tmp) || a.count != 0 {
		t.Fatalf("torn copy accepted: count %d", a.count)
	}
}

func TestQuantileMatchesSnapshot(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_200, 0)}
	e := New(WithClock(clk.Now))
	if d, n := e.Quantile("none", 10*time.Second, 0.95); d != 0 || n != 0 {
		t.Errorf("unknown route: %v, %d", d, n)
	}
	for i := range 2000 {
		e.Record("r", 200, time.Duration(1+i%100)*time.Millisecond)
		clk.Advance(time.Millisecond)
	}
	clk.Advance(time.Second)
	s := e.Snapshot("r", 10*time.Second)
	for q, want := range map[float64]time.Duration{0.5: s.P50, 0.95: s.P95, 0.99: s.P99} {
		got, n := e.Quantile("r", 10*time.Second, q)
		if got != want || n != s.Count {
			t.Errorf("Quantile(%v) = %v over %d, Snapshot says %v over %d", q, got, n, want, s.Count)
		}
	}
}
