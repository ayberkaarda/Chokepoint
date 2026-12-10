package loadgen

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// Breaking-point detection (see docs/adr/0007-breaking-point-detection.md).
const (
	// BreakingMethod names the knee method in reports.
	BreakingMethod = "goodput-ratio"
	// bpThreshold: a second whose smoothed goodput is below this share of
	// its smoothed offered rate falls short of the offered rate.
	bpThreshold = 0.9
	// bpSmoothS is the width of the centered window the ratio is smoothed
	// over (sums of goodput over sums of offered).
	bpSmoothS = 3
	// bpConfirmS is how many consecutive usable seconds must fall short
	// before a knee is claimed. Smoothing spreads a dip of d seconds over
	// d+2, so 5 lets dips of up to 2 s pass.
	bpConfirmS = 5
	// bpMinBaseline is how many seconds must keep up with the offered rate
	// before the knee; with fewer the target was short from the start.
	bpMinBaseline = 3
	// bpMinPoints is the fewest usable open-model seconds a knee is looked
	// for in.
	bpMinPoints = 8
	// bpHighBaseline and bpDeepDrop separate high from medium confidence: a
	// long baseline and a median ratio after the knee below bpDeepDrop.
	bpHighBaseline = 5
	bpDeepDrop     = 0.75
)

// Confidence levels of a breaking point.
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"
	ConfidenceNone   = "none"
)

// BreakingPoint locates where the target stopped keeping up with the
// offered load: the knee of goodput over offered rate, and the highest
// offered rate sustained within the SLO.
type BreakingPoint struct {
	Method string `json:"method"`
	// Detected is true when a knee was found; Confidence is then high,
	// medium or low, and none otherwise. Reason explains the verdict.
	Detected   bool   `json:"detected"`
	Confidence string `json:"confidence"`
	Reason     string `json:"reason"`
	// Points is the number of usable open-model seconds (offered > 0,
	// within the planned duration).
	Points     int     `json:"points"`
	Threshold  float64 `json:"threshold"`
	SmoothingS int     `json:"smoothing_s"`
	ConfirmS   int     `json:"confirm_s"`
	// PeakGoodputRPS is the highest smoothed goodput over the usable
	// seconds: an estimate of capacity when the run went past it.
	PeakGoodputRPS float64 `json:"peak_goodput_rps"`
	Knee           *Knee   `json:"knee,omitempty"`
	// Sustainable is present when the scenario has an SLO.
	Sustainable *Sustainable `json:"sustainable,omitempty"`
}

// Knee is the first second whose smoothed goodput fell short of the offered
// rate and stayed short.
type Knee struct {
	Second     int     `json:"second"`
	Stage      int     `json:"stage"`
	Step       int     `json:"step"`
	OfferedRPS float64 `json:"offered_rps"`
	// GoodputRPS and Ratio are smoothed (bpSmoothS-second window).
	GoodputRPS float64 `json:"goodput_rps"`
	Ratio      float64 `json:"ratio"`
	// LastOKOfferedRPS is the highest offered rate of a second that kept up
	// before the knee.
	LastOKOfferedRPS float64 `json:"last_ok_offered_rps"`
	BaselineS        int     `json:"baseline_s"`
}

// Sustainable is the highest offered rate held for SustainS consecutive
// seconds with every second's percentile within the SLO and the window's
// goodput at least Threshold of its offered requests.
type Sustainable struct {
	Percentile float64 `json:"percentile"`
	LatencyMs  float64 `json:"latency_ms"`
	SustainS   int     `json:"sustain_s"`
	Found      bool    `json:"found"`
	// MaxRPS is the lowest offered rate within the best window: the rate
	// held for the whole window.
	MaxRPS float64 `json:"max_rps,omitempty"`
	FromS  int     `json:"from_s,omitempty"`
	ToS    int     `json:"to_s,omitempty"`
	// ValueMs is the worst percentile of the window.
	ValueMs float64 `json:"value_ms,omitempty"`
}

// bpSecond is one second as the detector sees it.
type bpSecond struct {
	t, stage, step int
	open           bool
	offered        float64
	good           float64
	value          float64 // the SLO percentile, ms
	hasValue       bool
}

// bpSeconds turns a report's series into detector input: the seconds within
// the planned duration that offered requests. value returns the SLO
// percentile of series point i (false when it had no responses).
func bpSeconds(rep *Report, value func(i int) (float64, bool)) []bpSecond {
	var planned time.Duration
	for _, st := range rep.Scenario.Stages {
		planned += time.Duration(st.Duration)
	}
	limit := int(math.Ceil(planned.Seconds()))
	out := make([]bpSecond, 0, len(rep.Series))
	for i, p := range rep.Series {
		if p.T >= limit || p.Offered == 0 {
			continue
		}
		s := bpSecond{t: p.T, stage: p.Stage, step: p.Step, offered: float64(p.Offered), good: p.GoodputRPS}
		if p.Stage >= 0 && p.Stage < len(rep.Scenario.Stages) {
			s.open = rep.Scenario.Stages[p.Stage].Model == ModelOpen
		}
		if value != nil {
			s.value, s.hasValue = value(i)
		}
		out = append(out, s)
	}
	return out
}

// pointValue reads the SLO percentile from a series point when the report
// carries it (p50, p90, p95 or p99); used where histograms are gone.
func pointValue(rep *Report, pct float64) func(int) (float64, bool) {
	return func(i int) (float64, bool) {
		p := rep.Series[i]
		if p.Responses == 0 {
			return 0, false
		}
		switch pct {
		case 50:
			return p.Latency.P50, true
		case 90:
			return p.Latency.P90, true
		case 95:
			return p.Latency.P95, true
		case 99:
			return p.Latency.P99, true
		}
		return 0, false
	}
}

// DetectBreakingPoint computes the breaking point of a finished report from
// its series (the SLO percentile is read from the points, so it must be
// p50, p90, p95 or p99 for the sustainable rate).
func DetectBreakingPoint(rep *Report) *BreakingPoint {
	var slo *SLO
	if rep.SLO != nil {
		slo = &SLO{Percentile: rep.SLO.Percentile, LatencyMs: rep.SLO.LatencyMs, SustainS: rep.SLO.SustainS}
	}
	var value func(int) (float64, bool)
	if slo != nil {
		value = pointValue(rep, slo.Percentile)
	}
	return detectBreakingPoint(bpSeconds(rep, value), slo)
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// detectBreakingPoint finds the knee in the open-model seconds and the
// highest sustainable rate in all seconds.
func detectBreakingPoint(secs []bpSecond, slo *SLO) *BreakingPoint {
	bp := &BreakingPoint{
		Method: BreakingMethod, Confidence: ConfidenceNone,
		Threshold: bpThreshold, SmoothingS: bpSmoothS, ConfirmS: bpConfirmS,
	}
	if slo != nil {
		bp.Sustainable = sustainable(secs, slo)
	}
	var open []bpSecond
	for _, s := range secs {
		if s.open {
			open = append(open, s)
		}
	}
	bp.Points = len(open)
	if len(open) < bpMinPoints {
		bp.Reason = fmt.Sprintf("too little data: %d open-model seconds with offered load, at least %d are needed", len(open), bpMinPoints)
		return bp
	}

	// Smoothed ratio: goodput over offered summed over the seconds within
	// bpSmoothS/2 of each second (seconds without offered load are absent,
	// so a gap narrows the window instead of counting as zero).
	half := bpSmoothS / 2
	ratio := make([]float64, len(open))
	smoothGood := make([]float64, len(open))
	for i, s := range open {
		var g, o float64
		n := 0
		for j := max(i-half, 0); j <= min(i+half, len(open)-1); j++ {
			if abs(open[j].t-s.t) <= half {
				g += open[j].good
				o += open[j].offered
				n++
			}
		}
		ratio[i] = g / o
		smoothGood[i] = g / float64(n)
		bp.PeakGoodputRPS = max(bp.PeakGoodputRPS, round1(smoothGood[i]))
	}

	healthy, lastOK := 0, 0.0
	for i := range open {
		if ratio[i] >= bpThreshold {
			healthy++
			lastOK = max(lastOK, open[i].offered)
			continue
		}
		confirmed := i+bpConfirmS <= len(open)
		for j := i; confirmed && j < i+bpConfirmS; j++ {
			if ratio[j] >= bpThreshold {
				confirmed = false
			}
		}
		if !confirmed {
			if i+bpConfirmS > len(open) && allBelow(ratio[i:]) {
				bp.Reason = fmt.Sprintf("goodput fell short of the offered rate only in the last %d s of the run; %d s are needed to confirm a knee", len(open)-i, bpConfirmS)
				return bp
			}
			continue // a blip: neither a knee nor a healthy second
		}
		if healthy < bpMinBaseline {
			bp.Reason = fmt.Sprintf("goodput was below %.0f%% of the offered rate from the start (%d s kept up before it, %d needed): the run started past the breaking point", bpThreshold*100, healthy, bpMinBaseline)
			return bp
		}
		s := open[i]
		bp.Detected = true
		bp.Knee = &Knee{
			Second: s.t, Stage: s.stage, Step: s.step, OfferedRPS: s.offered,
			GoodputRPS: round1(smoothGood[i]), Ratio: round3(ratio[i]),
			LastOKOfferedRPS: lastOK, BaselineS: healthy,
		}
		after := slices.Clone(ratio[i:])
		slices.Sort(after)
		median := after[len(after)/2]
		switch {
		case s.offered <= lastOK:
			bp.Confidence = ConfidenceLow
			bp.Reason = fmt.Sprintf("goodput fell below %.0f%% of the offered rate at second %d, but the offered rate (%.0f req/s) was not above what had been sustained before (%.0f req/s): the target degraded over time rather than with rate", bpThreshold*100, s.t, s.offered, lastOK)
		case healthy >= bpHighBaseline && median < bpDeepDrop:
			bp.Confidence = ConfidenceHigh
			bp.Reason = fmt.Sprintf("goodput kept up for %d s up to %.0f req/s offered, then fell below %.0f%% of the offered rate at %.0f req/s and stayed there (median ratio after the knee %.2f)", healthy, lastOK, bpThreshold*100, s.offered, median)
		default:
			bp.Confidence = ConfidenceMedium
			bp.Reason = fmt.Sprintf("goodput kept up for %d s up to %.0f req/s offered, then fell below %.0f%% of the offered rate at %.0f req/s for at least %d s (median ratio after the knee %.2f)", healthy, lastOK, bpThreshold*100, s.offered, bpConfirmS, median)
		}
		return bp
	}
	maxOffered := 0.0
	for _, s := range open {
		maxOffered = max(maxOffered, s.offered)
	}
	bp.Reason = fmt.Sprintf("no knee: goodput kept up with the offered rate up to %.0f req/s; the breaking point, if any, is above the tested range", maxOffered)
	return bp
}

func allBelow(r []float64) bool {
	for _, v := range r {
		if v >= bpThreshold {
			return false
		}
	}
	return true
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// sustainable finds the highest offered rate held for slo.SustainS
// consecutive seconds within the SLO and keeping up with the offered rate.
func sustainable(secs []bpSecond, slo *SLO) *Sustainable {
	res := &Sustainable{Percentile: slo.Percentile, LatencyMs: slo.LatencyMs, SustainS: slo.SustainS}
	n := slo.SustainS
	for i := 0; i+n <= len(secs); i++ {
		w := secs[i : i+n]
		if w[n-1].t-w[0].t != n-1 {
			continue // not consecutive seconds
		}
		var good, offered, worst float64
		rate := math.Inf(1)
		ok := true
		for _, s := range w {
			if !s.hasValue || s.value > slo.LatencyMs {
				ok = false
				break
			}
			good += s.good
			offered += s.offered
			worst = max(worst, s.value)
			rate = min(rate, s.offered)
		}
		if !ok || good < bpThreshold*offered {
			continue
		}
		if !res.Found || rate > res.MaxRPS {
			res.Found, res.MaxRPS, res.FromS, res.ToS, res.ValueMs = true, rate, w[0].t, w[n-1].t, worst
		}
	}
	return res
}
