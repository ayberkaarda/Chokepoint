package loadgen

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// curve builds n open-model seconds with the given offered rate, goodput
// and percentile per second.
func curve(n int, offered func(t int) float64, good func(t int, off float64) float64, value func(t int, off float64) float64) []bpSecond {
	out := make([]bpSecond, 0, n)
	for t := 0; t < n; t++ {
		off := offered(t)
		if off <= 0 {
			continue
		}
		s := bpSecond{t: t, open: true, offered: math.Round(off), good: math.Round(good(t, off))}
		if value != nil {
			s.value, s.hasValue = value(t, off), true
		}
		out = append(out, s)
	}
	return out
}

func ramp(from, step float64) func(int) float64 {
	return func(t int) float64 { return from + step*float64(t) }
}

// collapse keeps up to capacity, then loses goodput fast (a target whose
// queue runs away).
func collapse(capacity float64) func(int, float64) float64 {
	return func(_ int, off float64) float64 {
		if off <= capacity {
			return off
		}
		return capacity * math.Exp(-(off-capacity)/40)
	}
}

func TestBreakingPointCleanKnee(t *testing.T) {
	bp := detectBreakingPoint(curve(40, ramp(50, 10), collapse(300), nil), nil)
	if !bp.Detected || bp.Knee == nil {
		t.Fatalf("no knee: %+v", bp)
	}
	if bp.Confidence != ConfidenceHigh {
		t.Errorf("confidence %q, want high (%s)", bp.Confidence, bp.Reason)
	}
	if k := bp.Knee; k.OfferedRPS < 290 || k.OfferedRPS > 330 || k.LastOKOfferedRPS < 270 || k.LastOKOfferedRPS > k.OfferedRPS {
		t.Errorf("knee %+v, want about 300 req/s", k)
	}
	if bp.PeakGoodputRPS < 270 || bp.PeakGoodputRPS > 310 {
		t.Errorf("peak goodput %v, want about 300", bp.PeakGoodputRPS)
	}
	if bp.Sustainable != nil {
		t.Error("sustainable reported without an SLO")
	}
}

func TestBreakingPointPlateau(t *testing.T) {
	// A rate limiter: goodput flat at 200 req/s whatever is offered.
	bp := detectBreakingPoint(curve(40, ramp(50, 10), func(_ int, off float64) float64 { return min(off, 200) }, nil), nil)
	if !bp.Detected {
		t.Fatalf("no knee: %+v", bp)
	}
	// Short by more than 10 % from 222 req/s on.
	if k := bp.Knee; k.OfferedRPS < 215 || k.OfferedRPS > 245 {
		t.Errorf("knee at %v req/s, want about 222", k.OfferedRPS)
	}
	if bp.PeakGoodputRPS != 200 {
		t.Errorf("peak goodput %v, want 200", bp.PeakGoodputRPS)
	}
}

func TestBreakingPointNoisy(t *testing.T) {
	// Noisy offered rate (±10 %), noisy goodput (±8 %) and an empty second
	// every 7: the knee must stay near the capacity for every seed.
	for seed := range uint64(50) {
		rng := rand.New(rand.NewPCG(seed, 7))
		noise := func(p float64) float64 { return 1 + p*(2*rng.Float64()-1) }
		offered := func(t int) float64 {
			if t%7 == 6 {
				return 0
			}
			return (50 + 10*float64(t)) * noise(0.1)
		}
		good := func(t int, off float64) float64 { return collapse(300)(t, off) * noise(0.08) }
		bp := detectBreakingPoint(curve(45, offered, good, nil), nil)
		if !bp.Detected {
			t.Fatalf("seed %d: no knee: %s", seed, bp.Reason)
		}
		if k := bp.Knee; k.OfferedRPS < 260 || k.OfferedRPS > 380 {
			t.Errorf("seed %d: knee at %v req/s (second %d), want near 300", seed, k.OfferedRPS, k.Second)
		}
	}
}

func TestBreakingPointMonotonicNoKnee(t *testing.T) {
	bp := detectBreakingPoint(curve(40, ramp(50, 10), func(_ int, off float64) float64 { return 0.97 * off }, nil), nil)
	if bp.Detected || bp.Knee != nil || bp.Confidence != ConfidenceNone {
		t.Fatalf("knee claimed on a curve without one: %+v", bp)
	}
	if !strings.Contains(bp.Reason, "no knee") || bp.Points != 40 {
		t.Errorf("reason %q, points %d", bp.Reason, bp.Points)
	}
}

func TestBreakingPointNeedsEnoughData(t *testing.T) {
	bp := detectBreakingPoint(curve(6, ramp(100, 100), collapse(300), nil), nil)
	if bp.Detected || bp.Confidence != ConfidenceNone || !strings.Contains(bp.Reason, "too little data") {
		t.Fatalf("%+v", bp)
	}
	// Short from the first second: no baseline, no knee.
	bp = detectBreakingPoint(curve(30, ramp(400, 10), collapse(300), nil), nil)
	if bp.Detected || !strings.Contains(bp.Reason, "from the start") {
		t.Fatalf("%+v", bp)
	}
	// Short only in the last two seconds: not confirmed.
	bp = detectBreakingPoint(curve(30, ramp(50, 10), collapse(330), nil), nil)
	if bp.Detected || !strings.Contains(bp.Reason, "last") {
		t.Fatalf("%+v", bp)
	}
	// A two-second blip is not a knee.
	blip := func(t int, off float64) float64 {
		if t == 10 || t == 11 {
			return off / 2
		}
		return off
	}
	bp = detectBreakingPoint(curve(30, ramp(50, 10), blip, nil), nil)
	if bp.Detected {
		t.Fatalf("blip taken for a knee: %+v", bp.Knee)
	}
}

func TestBreakingPointConstantRateIsLowConfidence(t *testing.T) {
	// The same offered rate throughout, the target degrading over time.
	bp := detectBreakingPoint(curve(30, func(int) float64 { return 200 }, func(t int, off float64) float64 {
		if t >= 15 {
			return off / 3
		}
		return off
	}, nil), nil)
	if !bp.Detected || bp.Confidence != ConfidenceLow {
		t.Fatalf("%+v", bp)
	}
}

func TestBreakingPointSkipsClosedSeconds(t *testing.T) {
	secs := curve(40, ramp(50, 10), collapse(300), nil)
	for i := range secs {
		secs[i].open = false
	}
	bp := detectBreakingPoint(secs, nil)
	if bp.Detected || bp.Points != 0 {
		t.Fatalf("%+v", bp)
	}
}

func TestSustainableRate(t *testing.T) {
	value := func(_ int, off float64) float64 {
		if off < 280 {
			return 20
		}
		return 600
	}
	slo := &SLO{Percentile: 99, LatencyMs: 250, SustainS: 2}
	bp := detectBreakingPoint(curve(40, ramp(50, 10), collapse(300), value), slo)
	s := bp.Sustainable
	if s == nil || !s.Found {
		t.Fatalf("%+v", s)
	}
	// Seconds 21 (260) and 22 (270) are the last pair within 250 ms.
	if s.MaxRPS != 260 || s.FromS != 21 || s.ToS != 22 || s.ValueMs != 20 {
		t.Errorf("sustainable %+v, want 260 req/s over seconds 21-22", s)
	}

	// Within the SLO but short of the offered rate does not count.
	bp = detectBreakingPoint(curve(40, ramp(50, 10), func(_ int, off float64) float64 { return off / 2 }, value), slo)
	if bp.Sustainable.Found {
		t.Errorf("sustainable without keeping up: %+v", bp.Sustainable)
	}
	// A gap breaks a window.
	secs := curve(10, func(t int) float64 {
		if t%2 == 1 {
			return 0
		}
		return 100
	}, func(_ int, off float64) float64 { return off }, func(int, float64) float64 { return 1 })
	if s := sustainable(secs, slo); s.Found {
		t.Errorf("window across gaps: %+v", s)
	}
}

// TestBreakingPointOfTheRecordedRamp runs the detector on the report of the
// degrading ramp recorded for docs/benchmarks/p5-degrading-ramp.md.
func TestBreakingPointOfTheRecordedRamp(t *testing.T) {
	b, err := os.ReadFile("testdata/degrading-ramp.json")
	if err != nil {
		t.Fatal(err)
	}
	var rep Report
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	bp := DetectBreakingPoint(&rep)
	if !bp.Detected || bp.Confidence != ConfidenceHigh {
		t.Fatalf("%+v", bp)
	}
	// The degrading upstream has no steady state above 400 req/s.
	if k := bp.Knee; k.OfferedRPS < 330 || k.OfferedRPS > 420 {
		t.Errorf("knee %+v", k)
	}
	if s := bp.Sustainable; !s.Found || s.MaxRPS < 300 || s.MaxRPS > 400 || s.MaxRPS > bp.Knee.OfferedRPS {
		t.Errorf("sustainable %+v", s)
	}
	// The report's own breaking point (computed from the histograms) agrees.
	if rep.BreakingPoint == nil || rep.BreakingPoint.Knee == nil || rep.BreakingPoint.Knee.Second != bp.Knee.Second {
		t.Errorf("recorded %+v, recomputed %+v", rep.BreakingPoint, bp.Knee)
	}
}

// TestBreakingPointOfARateLimitedTarget ramps a real run past a target that
// answers 429 above 100 requests per second.
func TestBreakingPointOfARateLimitedTarget(t *testing.T) {
	var mu sync.Mutex
	var window time.Time
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		now := time.Now()
		if now.Sub(window) >= time.Second {
			window, n = now, 0
		}
		n++
		over := n > 100
		mu.Unlock()
		if over {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Path: "/", Timeout: dur(2 * time.Second),
		Stages: []Stage{{Model: ModelOpen, Rate: 40, ToRate: ptr(260.0), Duration: dur(12 * time.Second)}},
		SLO:    &SLO{LatencyMs: 250},
	})
	bp := rep.BreakingPoint
	if bp == nil || !bp.Detected {
		t.Fatalf("no breaking point: %+v", bp)
	}
	if k := bp.Knee; k.OfferedRPS < 100 || k.OfferedRPS > 190 {
		t.Errorf("knee %+v, want about 111 req/s", k)
	}
	if bp.PeakGoodputRPS < 80 || bp.PeakGoodputRPS > 130 {
		t.Errorf("peak goodput %v, want about 100", bp.PeakGoodputRPS)
	}
	if s := bp.Sustainable; s == nil || !s.Found || s.MaxRPS > 130 {
		t.Errorf("sustainable %+v", s)
	}
}

// lagged builds a 50 -> 800 req/s ramp over 40 s against a target with
// capacity 400 req/s whose answers take lag seconds: goodput in second t is
// the offered load of t-lag, capped at the capacity, and latency grows once
// the target is past it.
func lagged(lag float64) []bpSecond {
	rate := func(x float64) float64 {
		if x < 0 {
			return 0
		}
		return 50 + 18.75*x
	}
	k := math.Floor(lag)
	f := lag - k
	var out []bpSecond
	for t := 0; t < 40; t++ {
		due := (1-f)*rate(float64(t)-k) + f*rate(float64(t)-k-1)
		p50 := lag * 1000
		if rate(float64(t)) > 400 {
			p50 += 300 * (rate(float64(t)) - 400) / 18.75
		}
		out = append(out, bpSecond{t: t, open: true, offered: math.Round(rate(float64(t))), good: math.Round(min(due, 400)), p50: p50, hasP50: true})
	}
	return out
}

func TestBreakingPointCompensatesLatency(t *testing.T) {
	for _, lag := range []float64{0, 0.5, 1, 2} {
		bp := detectBreakingPoint(lagged(lag), nil)
		if !bp.Detected {
			t.Fatalf("lag %v s: no knee: %s", lag, bp.Reason)
		}
		wantLag := lag
		if lag < bpMinLag {
			wantLag = 0
		}
		if bp.LagS != wantLag {
			t.Errorf("lag %v s: estimated %v", lag, bp.LagS)
		}
		// Short of 90 % from 444 req/s on; the capacity is 400.
		if k := bp.Knee; k.OfferedRPS < 430 || k.OfferedRPS > 480 || k.LastOKOfferedRPS < 400 || bp.Confidence != ConfidenceHigh {
			t.Errorf("lag %v s: knee %+v (%s), want about 444 req/s, high", lag, k, bp.Confidence)
		}
		if bp.PeakGoodputRPS != 400 {
			t.Errorf("lag %v s: peak goodput %v", lag, bp.PeakGoodputRPS)
		}
	}
}

func TestBreakingPointWarmUpDoesNotEndTheScan(t *testing.T) {
	// The first 4 s are short (a slow start), then the target keeps up
	// until its capacity of 300 req/s.
	secs := curve(40, ramp(50, 10), func(t int, off float64) float64 {
		if t < 4 {
			return off / 4
		}
		return collapse(300)(t, off)
	}, nil)
	bp := detectBreakingPoint(secs, nil)
	if !bp.Detected || bp.Knee.OfferedRPS < 290 || bp.Knee.OfferedRPS > 330 || !strings.Contains(bp.Reason, "warm-up") {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointConfirmsWithinOneStage(t *testing.T) {
	// Two dips, each too short for a knee, at the end of one open stage and
	// the start of the next, with a closed stage between them.
	var secs []bpSecond
	for t := 0; t < 80; t++ {
		s := bpSecond{t: t, offered: 100, good: 100, open: true}
		switch {
		case t < 30:
			if t >= 28 {
				s.good = 30
			}
		case t < 50:
			s.stage, s.open = 1, false
		default:
			s.stage = 2
			if t < 53 {
				s.good = 30
			}
		}
		secs = append(secs, s)
	}
	if bp := detectBreakingPoint(secs, nil); bp.Detected || bp.Unstable {
		t.Fatalf("dips in different stages taken for a knee: %+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointUnstable(t *testing.T) {
	// 10 s that keep up, then 4 s stalls each followed by a 1 s flush:
	// short by 20 % on average, never 5 s in a row once smoothed.
	pattern := []float64{0.6, 0.6, 0.6, 0.6, 1.6}
	bp := detectBreakingPoint(curve(40, func(int) float64 { return 200 }, func(t int, off float64) float64 {
		if t < 10 {
			return off
		}
		return off * pattern[(t-10)%5]
	}, nil), nil)
	if bp.Detected || !bp.Unstable || bp.Confidence != ConfidenceLow || !strings.Contains(bp.Reason, "unstable") {
		t.Fatalf("%+v", bp)
	}
}

func TestBreakingPointSmoothsBunchedAnswers(t *testing.T) {
	// Answers bunch: five seconds at 85 %, then one at 160 % (97.5 % on
	// average). Unsmoothed, five short seconds in a row would be a knee.
	pattern := []float64{0.85, 0.85, 0.85, 0.85, 0.85, 1.6}
	bp := detectBreakingPoint(curve(42, ramp(50, 5), func(t int, off float64) float64 { return off * pattern[t%6] }, nil), nil)
	if bp.Detected || bp.Unstable || !strings.Contains(bp.Reason, "no knee") {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointMediumConfidence(t *testing.T) {
	// A shallow plateau: goodput flat at 200 req/s while the offered rate
	// reaches only 256, plus one deep dip at the very end.
	bp := detectBreakingPoint(curve(40, ramp(100, 4), func(t int, off float64) float64 {
		if t == 39 {
			return 0.3 * off
		}
		return min(off, 200)
	}, nil), nil)
	if !bp.Detected || bp.Confidence != ConfidenceMedium || bp.Knee.BaselineS < 5 {
		t.Fatalf("shallow plateau: %+v %+v", bp, bp.Knee)
	}
	// A short baseline: the ramp starts just below the capacity.
	bp = detectBreakingPoint(curve(30, ramp(280, 10), collapse(300), nil), nil)
	if !bp.Detected || bp.Confidence != ConfidenceMedium || bp.Knee.BaselineS != 3 || bp.Knee.OfferedRPS != 310 {
		t.Fatalf("short baseline: %+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointHealthyBelowFullGoodput(t *testing.T) {
	// A target that answers 92 % of requests well (8 % errors) keeps up.
	bp := detectBreakingPoint(curve(40, ramp(50, 10), func(t int, off float64) float64 { return 0.92 * collapse(300)(t, off) }, nil), nil)
	if !bp.Detected || bp.Knee.BaselineS < 20 || bp.Knee.OfferedRPS > 330 {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointLastOKIsTheHighestRate(t *testing.T) {
	// Up to 288 req/s, back down to 200, then a jump past the capacity.
	offered := func(t int) float64 {
		switch {
		case t < 20:
			return 50 + 12.5*float64(t)
		case t < 28:
			return 200
		}
		return 450
	}
	bp := detectBreakingPoint(curve(40, offered, collapse(300), nil), nil)
	if !bp.Detected || bp.Knee.LastOKOfferedRPS != 288 {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointSmoothingRespectsGaps(t *testing.T) {
	// Two segments 10 s apart; the last second before the gap flushes 400
	// answers. Its window holds only itself and the second before it.
	var secs []bpSecond
	for t := range 30 {
		if t >= 10 && t < 20 {
			continue
		}
		s := bpSecond{t: t, open: true, offered: 100, good: 100}
		if t == 9 {
			s.good = 400
		}
		secs = append(secs, s)
	}
	if bp := detectBreakingPoint(secs, nil); bp.PeakGoodputRPS != 250 {
		t.Fatalf("peak goodput %v, want 250", bp.PeakGoodputRPS)
	}
}

func TestBreakingPointInputs(t *testing.T) {
	// Seconds after the planned duration carry only late answers.
	rep := &Report{Scenario: Scenario{Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: Duration(10 * time.Second)}}}}
	for i := range 12 {
		rep.Series = append(rep.Series, Point{T: i, Offered: 100, GoodputRPS: 100, Responses: 100})
	}
	if secs := bpSeconds(rep, nil); len(secs) != 10 {
		t.Errorf("%d seconds, want the 10 planned ones", len(secs))
	}
	// A window with a second without responses does not count.
	slo := &SLO{Percentile: 99, LatencyMs: 250, SustainS: 2}
	secs := []bpSecond{
		{t: 0, offered: 100, good: 100, expected: 100, value: 10, hasValue: true},
		{t: 1, offered: 100, good: 100, expected: 100},
	}
	if s := sustainable(secs, slo); s.Found {
		t.Errorf("window with a second without responses: %+v", s)
	}
	// A percentile the points do not carry is refused with a reason.
	rep.SLO = &SLOResult{Percentile: 99.9, LatencyMs: 250, SustainS: 2}
	if s := DetectBreakingPoint(rep).Sustainable; s == nil || s.Found || !strings.Contains(s.Reason, "p99.9") {
		t.Errorf("p99.9: %+v", s)
	}
}

func TestBreakingPointOfTheRecordedRampExactly(t *testing.T) {
	b, err := os.ReadFile("testdata/degrading-ramp.json")
	if err != nil {
		t.Fatal(err)
	}
	var rep Report
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	bp := DetectBreakingPoint(&rep)
	k := bp.Knee
	if bp.LagS != 0 || bp.PeakGoodputRPS != 339.3 || k.Second != 17 || k.OfferedRPS != 378 || k.GoodputRPS != 249 ||
		k.Ratio != 0.659 || k.LastOKOfferedRPS != 359 || k.BaselineS != 17 {
		t.Errorf("%+v %+v", bp, k)
	}
	if s := bp.Sustainable; s.MaxRPS != 341 || s.FromS != 15 || s.ToS != 16 || s.ValueMs != 22.282 {
		t.Errorf("sustainable %+v", s)
	}
}

// steps is a stepped ramp from 50 req/s, +40 every stepS seconds, against
// a target whose goodput is flat at 300 req/s; each step is its own stage
// when separate is set.
func steps(n, stepS int, separate bool) []bpSecond {
	var out []bpSecond
	for t := range n {
		off := float64(50 + 40*(t/stepS))
		s := bpSecond{t: t, open: true, offered: off, good: min(off, 300)}
		if separate {
			s.stage = t / stepS
		} else {
			s.step = t / stepS
		}
		out = append(out, s)
	}
	return out
}

func TestBreakingPointSteppedRamps(t *testing.T) {
	// 330 req/s is kept up (91 %), 370 is not (81 %): the knee is the
	// first second of the 370 step, not the end of the 330 one.
	for _, c := range []struct {
		name            string
		stepS           int
		separate        bool
		wantS, wantStep int
	}{
		{"4 s steps in one stage", 4, false, 32, 8},
		{"4 s stages", 4, true, 32, 8},
		{"3 s stages", 3, true, 24, 8},
		{"2 s stages", 2, true, 16, 8},
	} {
		bp := detectBreakingPoint(steps(15*c.stepS, c.stepS, c.separate), nil)
		if !bp.Detected {
			t.Errorf("%s: no knee: %s", c.name, bp.Reason)
			continue
		}
		k := bp.Knee
		if k.OfferedRPS != 370 || k.Second != c.wantS || k.LastOKOfferedRPS != 330 || (k.Step != c.wantStep && k.Stage != c.wantStep) {
			t.Errorf("%s: knee %+v, want 370 req/s at second %d after 330", c.name, k, c.wantS)
		}
		if bp.Confidence != ConfidenceHigh && bp.Confidence != ConfidenceMedium {
			t.Errorf("%s: confidence %s (%s)", c.name, bp.Confidence, bp.Reason)
		}
	}
}

func TestBreakingPointLagFromSecondsThatKeptUp(t *testing.T) {
	// A ramp that starts just below the capacity of 280 req/s: four
	// seconds at 10 ms, then a collapse with 4 s medians. The lag must not
	// come from the collapse.
	var secs []bpSecond
	for t := range 40 {
		off := math.Round(250 + 9.75*float64(t))
		s := bpSecond{t: t, open: true, offered: off, good: math.Round(collapse(280)(t, off)), p50: 10, hasP50: true}
		if off > 280 {
			s.p50, s.errRate = 4000, 0.5
		}
		secs = append(secs, s)
	}
	bp := detectBreakingPoint(secs, nil)
	if bp.LagS != 0 || !bp.Detected || bp.Knee.OfferedRPS < 280 || bp.Knee.OfferedRPS > 300 || bp.Knee.BaselineS != 4 || bp.Knee.LastOKOfferedRPS != 279 {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointFractionalLag(t *testing.T) {
	// With a 0.5 s lag the answers due in second t are half of t's offered
	// count and half of t-1's: the knee's rate is that mix, not t's own.
	bp := detectBreakingPoint(lagged(0.5), nil)
	if bp.LagS != 0.5 || !bp.Detected || bp.Knee.Second != 22 || bp.Knee.OfferedRPS != 453.5 || bp.Knee.LastOKOfferedRPS != 434.5 {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointWarmUpResetsTheBaseline(t *testing.T) {
	// Kept up for 3 s, short for 5 (a warm-up), kept up for 4, then short
	// to the end: two smoothed seconds kept up after the warm-up, fewer
	// than the baseline, so no knee (the 2 before the warm-up do not count).
	good := func(t int, off float64) float64 {
		switch {
		case t < 3, t >= 8 && t < 12:
			return off
		}
		return off / 4
	}
	bp := detectBreakingPoint(curve(30, func(int) float64 { return 200 }, good, nil), nil)
	if bp.Detected || !strings.Contains(bp.Reason, "never settled") {
		t.Fatalf("%+v %+v", bp, bp.Knee)
	}
}

func TestBreakingPointShortAtBothEnds(t *testing.T) {
	// Short for 24 s, kept up for 4, short in the last 2: too few seconds
	// kept up for a baseline, so not "short only in the last seconds".
	good := func(t int, off float64) float64 {
		if t >= 24 && t < 28 {
			return off
		}
		return off * 0.3
	}
	bp := detectBreakingPoint(curve(30, func(int) float64 { return 200 }, good, nil), nil)
	if bp.Detected || strings.Contains(bp.Reason, "only in the last") || !strings.Contains(bp.Reason, "never settled") {
		t.Fatalf("%+v", bp)
	}
}

func TestBreakingPointLagNeedsSecondsThatKeptUp(t *testing.T) {
	// Only two seconds kept up (at 1.5 s), too few to estimate a lag from.
	secs := curve(30, func(int) float64 { return 300 }, func(t int, off float64) float64 {
		if t < 2 {
			return off
		}
		return off / 10
	}, nil)
	for i := range secs {
		secs[i].p50, secs[i].hasP50 = 1500, true
		if i >= 2 {
			secs[i].errRate = 0.9
		}
	}
	if bp := detectBreakingPoint(secs, nil); bp.LagS != 0 {
		t.Fatalf("lag %v from two seconds", bp.LagS)
	}
}

func TestBreakingPointLastSecondsAcrossAGap(t *testing.T) {
	// Short in the last 2 s of an open stage and in the 2 s of a later one,
	// with a closed stage between them: short only in the last 2 s (the
	// earlier dip is a blip), not in the last 4.
	var secs []bpSecond
	for t := range 32 {
		s := bpSecond{t: t, open: true, offered: 100, good: 100}
		switch {
		case t >= 20 && t < 30:
			s.stage, s.open = 1, false
		case t >= 30:
			s.stage, s.good = 2, 30
		case t >= 18:
			s.good = 30
		}
		secs = append(secs, s)
	}
	if bp := detectBreakingPoint(secs, nil); bp.Detected || !strings.Contains(bp.Reason, "only in the last 2 s") {
		t.Fatalf("%+v", bp)
	}
}
