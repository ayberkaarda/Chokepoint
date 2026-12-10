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
