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
	// bpMinLag: an unloaded latency below this is not compensated (less
	// than a tenth of a second's answers land in the next second).
	bpMinLag = 0.1
	// bpMaxLag caps the compensated latency, in seconds.
	bpMaxLag = 30.0
	// bpMinLagSeconds is the fewest seconds that kept up the lag is
	// estimated from.
	bpMinLagSeconds = 3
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
	// LagS is the unloaded latency (the 10th percentile of the per-second
	// medians) by which the offered rate is shifted before it is compared
	// with goodput, which counts answers when they arrive; 0 below 0.1 s.
	LagS float64 `json:"lag_s"`
	// Unstable is set without a knee when goodput fell short of the offered
	// rate on average, in dips too short to confirm a knee (confidence low).
	Unstable bool `json:"unstable,omitempty"`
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
	Second int `json:"second"`
	Stage  int `json:"stage"`
	Step   int `json:"step"`
	// OfferedRPS is the offered rate at the knee, shifted by LagS when
	// there is one (the rate whose answers were due in that second).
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
	// Reason says why nothing could be found, when it was not for lack of
	// a qualifying window.
	Reason string `json:"reason,omitempty"`
}

// bpSecond is one second as the detector sees it.
type bpSecond struct {
	t, stage, step int
	open           bool
	offered        float64
	good           float64
	p50            float64 // median latency, ms
	hasP50         bool
	errRate        float64
	value          float64 // the SLO percentile, ms
	hasValue       bool
	expected       float64 // offered shifted by the lag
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
		if p.Responses > 0 {
			s.p50, s.hasP50 = p.Latency.P50, true
		}
		s.errRate = p.ErrorRate
		if value != nil {
			s.value, s.hasValue = value(i)
		}
		out = append(out, s)
	}
	return out
}

// pointValue reads the SLO percentile from a series point, which carries
// p50, p90, p95 and p99; nil for another percentile.
func pointValue(rep *Report, pct float64) func(int) (float64, bool) {
	pick := map[float64]func(*Percentiles) float64{
		50: func(p *Percentiles) float64 { return p.P50 }, 90: func(p *Percentiles) float64 { return p.P90 },
		95: func(p *Percentiles) float64 { return p.P95 }, 99: func(p *Percentiles) float64 { return p.P99 },
	}[pct]
	if pick == nil {
		return nil
	}
	return func(i int) (float64, bool) {
		p := &rep.Series[i]
		if p.Responses == 0 {
			return 0, false
		}
		return pick(&p.Latency), true
	}
}

// DetectBreakingPoint computes the breaking point of a report from its
// series. Without the per-second histograms the SLO percentile is read from
// the points, so the sustainable rate is only found for p50, p90, p95 and
// p99 SLOs; for others Sustainable.Reason says so.
func DetectBreakingPoint(rep *Report) *BreakingPoint {
	var slo *SLO
	if rep.SLO != nil {
		slo = &SLO{Percentile: rep.SLO.Percentile, LatencyMs: rep.SLO.LatencyMs, SustainS: rep.SLO.SustainS}
	}
	var value func(int) (float64, bool)
	if slo != nil {
		value = pointValue(rep, slo.Percentile)
	}
	bp := detectBreakingPoint(bpSeconds(rep, value), slo)
	if slo != nil && value == nil {
		bp.Sustainable = &Sustainable{Percentile: slo.Percentile, LatencyMs: slo.LatencyMs, SustainS: slo.SustainS,
			Reason: fmt.Sprintf("the report's points carry p50, p90, p95 and p99 only, not p%g", slo.Percentile)}
	}
	return bp
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// unloadedLag estimates the latency at low load, in seconds: the 10th
// percentile of the per-second median latencies of the open-model seconds
// that kept up (at most 1 % errors and at least half the offered count
// answered well; a lagged ramp delivers less than its own second's offered
// count, an overloaded target far less). With fewer than bpMinLagSeconds
// such seconds, or below bpMinLag, it is 0. The shift never drops more
// than a quarter of the open seconds.
func unloadedLag(secs []bpSecond) float64 {
	var p50 []float64
	open := 0
	for _, s := range secs {
		if !s.open {
			continue
		}
		open++
		if s.hasP50 && s.errRate <= 0.01 && s.good >= 0.5*s.offered {
			p50 = append(p50, s.p50)
		}
	}
	if len(p50) < bpMinLagSeconds {
		return 0
	}
	slices.Sort(p50)
	lag := min(p50[len(p50)/10]/1000, bpMaxLag, float64(open)/4)
	if lag < bpMinLag {
		return 0
	}
	return math.Round(lag*1000) / 1000
}

// shift sets each second's expected goodput: the offered requests whose
// answers, taking lag seconds, were due in that second (across stage
// boundaries too: answers arrive whatever stage is running).
func shift(secs []bpSecond, lag float64) {
	byT := make(map[int]*bpSecond, len(secs))
	for i := range secs {
		byT[secs[i].t] = &secs[i]
	}
	k := int(math.Floor(lag))
	f := lag - float64(k)
	from := func(t int) float64 {
		if o, ok := byT[t]; ok {
			return o.offered
		}
		return 0
	}
	for i := range secs {
		s := &secs[i]
		s.expected = (1-f)*from(s.t-k) + f*from(s.t-k-1)
	}
}

// detectBreakingPoint finds the knee in the open-model seconds and the
// highest sustainable rate in all seconds.
func detectBreakingPoint(secs []bpSecond, slo *SLO) *BreakingPoint {
	bp := &BreakingPoint{
		Method: BreakingMethod, Confidence: ConfidenceNone,
		Threshold: bpThreshold, SmoothingS: bpSmoothS, ConfirmS: bpConfirmS,
	}
	secs = slices.Clone(secs)
	bp.LagS = unloadedLag(secs)
	shift(secs, bp.LagS)
	if slo != nil {
		bp.Sustainable = sustainable(secs, slo)
	}
	var open []bpSecond
	for _, s := range secs {
		if s.open && s.expected > 0 {
			open = append(open, s)
		}
	}
	bp.Points = len(open)
	if len(open) < bpMinPoints {
		bp.Reason = fmt.Sprintf("too little data: %d open-model seconds with offered load, at least %d are needed", len(open), bpMinPoints)
		return bp
	}

	// Smoothed ratio: goodput over expected goodput summed over the seconds
	// within bpSmoothS/2 of each second (seconds without offered load are
	// absent, so a gap narrows the window instead of counting as zero).
	half := bpSmoothS / 2
	ratio := make([]float64, len(open))
	smoothGood := make([]float64, len(open))
	for i, s := range open {
		var g, o float64
		n := 0
		for j := max(i-half, 0); j <= min(i+half, len(open)-1); j++ {
			if abs(open[j].t-s.t) <= half {
				g += open[j].good
				o += open[j].expected
				n++
			}
		}
		ratio[i] = g / o
		smoothGood[i] = g / float64(n)
		bp.PeakGoodputRPS = max(bp.PeakGoodputRPS, round1(smoothGood[i]))
	}

	// confirmed: bpConfirmS consecutive elapsed seconds from i on, all
	// short (a gap, such as a closed stage between two open ones, breaks
	// the run).
	confirmed := func(i int) bool {
		if i+bpConfirmS > len(open) {
			return false
		}
		for j := i; j < i+bpConfirmS; j++ {
			if ratio[j] >= bpThreshold || open[j].t-open[i].t != j-i {
				return false
			}
		}
		return true
	}
	healthy, everHealthy, lastOK, warmup, from := 0, 0, 0.0, -1, 0
	for i := 0; i < len(open); i++ {
		if ratio[i] >= bpThreshold {
			healthy++
			everHealthy++
			lastOK = max(lastOK, open[i].expected)
			continue
		}
		if !confirmed(i) {
			if i+bpConfirmS > len(open) && allBelow(ratio[i:]) && healthy >= bpMinBaseline && open[len(open)-1].t-open[i].t == len(open)-1-i {
				bp.Reason = fmt.Sprintf("goodput fell short of the offered rate only in the last %d s of the run; %d s are needed to confirm a knee", len(open)-i, bpConfirmS)
				return bp
			}
			continue // a blip: neither a knee nor a healthy second
		}
		if healthy < bpMinBaseline {
			// Short before a baseline: a warm-up (a slow start, a lag the
			// shift did not cover). The baseline is counted again after it.
			for i+1 < len(open) && ratio[i+1] < bpThreshold {
				i++
			}
			warmup, healthy, lastOK, from = open[i].t, 0, 0, i+1
			continue
		}
		// The smoothed window reaches one second ahead, so the run can start
		// on the last second that still kept up (the end of a step before a
		// higher one). The knee is the run's first second that was short by
		// itself; the seconds before it kept up.
		k := i
		for k < i+bpConfirmS-1 && open[k].good >= bpThreshold*open[k].expected {
			healthy++
			lastOK = max(lastOK, open[k].expected)
			k++
		}
		bp.setKnee(open, ratio, smoothGood, k, healthy, lastOK, warmup)
		return bp
	}
	if healthy < bpMinBaseline {
		if everHealthy == 0 {
			bp.Reason = fmt.Sprintf("goodput was below %.0f%% of the offered rate from the start (%d s kept up, %d needed): the run started past the breaking point", bpThreshold*100, healthy, bpMinBaseline)
		} else {
			bp.Reason = fmt.Sprintf("goodput was below %.0f%% of the offered rate up to second %d and only %d s kept up after it (%d needed): the run started past the breaking point or never settled", bpThreshold*100, warmup, healthy, bpMinBaseline)
		}
		return bp
	}
	var good, expected float64
	short := 0
	for i := from; i < len(open); i++ {
		good += open[i].good
		expected += open[i].expected
		if ratio[i] < bpThreshold {
			short++
		}
	}
	if good < bpThreshold*expected {
		bp.Unstable, bp.Confidence = true, ConfidenceLow
		bp.Reason = fmt.Sprintf("unstable: goodput was %.0f%% of the offered rate on average and short in %d of %d s, in dips shorter than the %d s that confirm a knee", 100*good/expected, short, len(open)-from, bpConfirmS)
		return bp
	}
	maxOffered := 0.0
	for _, s := range open {
		maxOffered = max(maxOffered, s.expected)
	}
	bp.Reason = fmt.Sprintf("no knee: goodput kept up with the offered rate up to %.0f req/s; the breaking point, if any, is above the tested range", maxOffered)
	return bp
}

// setKnee records the knee at open[i] and judges its confidence.
func (bp *BreakingPoint) setKnee(open []bpSecond, ratio, smoothGood []float64, i, healthy int, lastOK float64, warmup int) {
	s := open[i]
	offered := round1(s.expected)
	bp.Detected = true
	bp.Knee = &Knee{
		Second: s.t, Stage: s.stage, Step: s.step, OfferedRPS: offered,
		GoodputRPS: round1(smoothGood[i]), Ratio: round3(ratio[i]),
		LastOKOfferedRPS: round1(lastOK), BaselineS: healthy,
	}
	after := slices.Clone(ratio[i:])
	slices.Sort(after)
	median := after[len(after)/2]
	note := ""
	if warmup >= 0 {
		note = fmt.Sprintf(" (after a warm-up shortfall up to second %d)", warmup)
	}
	switch {
	case offered <= bp.Knee.LastOKOfferedRPS:
		bp.Confidence = ConfidenceLow
		bp.Reason = fmt.Sprintf("goodput fell below %.0f%% of the offered rate at second %d, but the offered rate (%.0f req/s) was not above what had been sustained before (%.0f req/s): the target degraded over time rather than with rate%s", bpThreshold*100, s.t, offered, lastOK, note)
	case healthy >= bpHighBaseline && median < bpDeepDrop:
		bp.Confidence = ConfidenceHigh
		bp.Reason = fmt.Sprintf("goodput kept up for %d s up to %.0f req/s offered, then fell below %.0f%% of the offered rate at %.0f req/s and stayed there (median ratio after the knee %.2f)%s", healthy, lastOK, bpThreshold*100, offered, median, note)
	default:
		bp.Confidence = ConfidenceMedium
		bp.Reason = fmt.Sprintf("goodput kept up for %d s up to %.0f req/s offered, then fell below %.0f%% of the offered rate at %.0f req/s for at least %d s (median ratio after the knee %.2f)%s", healthy, lastOK, bpThreshold*100, offered, bpConfirmS, median, note)
	}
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
// consecutive seconds within the SLO and keeping up with the offered rate
// (goodput against the lag-shifted offered rate).
func sustainable(secs []bpSecond, slo *SLO) *Sustainable {
	res := &Sustainable{Percentile: slo.Percentile, LatencyMs: slo.LatencyMs, SustainS: slo.SustainS}
	n := slo.SustainS
	for i := 0; i+n <= len(secs); i++ {
		w := secs[i : i+n]
		if w[n-1].t-w[0].t != n-1 {
			continue // not consecutive seconds
		}
		var good, expected, worst float64
		rate := math.Inf(1)
		ok := true
		for _, s := range w {
			if !s.hasValue || s.value > slo.LatencyMs {
				ok = false
				break
			}
			good += s.good
			expected += s.expected
			worst = max(worst, s.value)
			rate = min(rate, s.offered)
		}
		if !ok || expected <= 0 || good < bpThreshold*expected {
			continue
		}
		if !res.Found || rate > res.MaxRPS {
			res.Found, res.MaxRPS, res.FromS, res.ToS, res.ValueMs = true, rate, w[0].t, w[n-1].t, worst
		}
	}
	return res
}
