package loadgen

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
)

// Comparison sets two reports side by side: B is compared with A (deltas
// are B − A).
type Comparison struct {
	A RunRef `json:"a"`
	B RunRef `json:"b"`
	// Notes flags what makes the comparison weaker: runs still going,
	// different scenarios, stages that do not line up.
	Notes         []string       `json:"notes"`
	Overall       SummaryDelta   `json:"overall"`
	Stages        []StageDelta   `json:"stages"`
	SLO           SLODelta       `json:"slo"`
	BreakingPoint BreakingDelta  `json:"breaking_point"`
	Series        []AlignedPoint `json:"series"`
	ByOffered     []OfferedBin   `json:"by_offered"`
}

// RunRef identifies one side of a comparison.
type RunRef struct {
	ID        string     `json:"id"`
	Name      string     `json:"name,omitempty"`
	Status    string     `json:"status"`
	Target    string     `json:"target"`
	Method    string     `json:"method"`
	Path      string     `json:"path"`
	Started   *time.Time `json:"started,omitempty"`
	DurationS float64    `json:"duration_s"`
}

// Delta is one metric of both runs; Delta is B − A and DeltaPct the change
// relative to A (absent when A is zero).
type Delta struct {
	A        float64  `json:"a"`
	B        float64  `json:"b"`
	Delta    float64  `json:"delta"`
	DeltaPct *float64 `json:"delta_pct,omitempty"`
}

func delta(a, b float64) Delta {
	d := Delta{A: a, B: b, Delta: round3(b - a)}
	if a != 0 {
		p := math.Round((b-a)/math.Abs(a)*1000) / 10
		d.DeltaPct = &p
	}
	return d
}

// SummaryDelta compares two summaries.
type SummaryDelta struct {
	OfferedRPS   Delta `json:"offered_rps"`
	AchievedRPS  Delta `json:"achieved_rps"`
	GoodputRPS   Delta `json:"goodput_rps"`
	ErrorPct     Delta `json:"error_pct"`
	Missed       Delta `json:"missed"`
	LatencyP50Ms Delta `json:"latency_p50_ms"`
	LatencyP95Ms Delta `json:"latency_p95_ms"`
	LatencyP99Ms Delta `json:"latency_p99_ms"`
	ServiceP99Ms Delta `json:"service_p99_ms"`
}

func summaryDelta(a, b *Summary) SummaryDelta {
	return SummaryDelta{
		OfferedRPS: delta(a.OfferedRPS, b.OfferedRPS), AchievedRPS: delta(a.AchievedRPS, b.AchievedRPS),
		GoodputRPS:   delta(goodput(a), goodput(b)),
		ErrorPct:     delta(round3(a.ErrorRate*100), round3(b.ErrorRate*100)),
		Missed:       delta(float64(a.Missed), float64(b.Missed)),
		LatencyP50Ms: delta(a.Latency.P50, b.Latency.P50), LatencyP95Ms: delta(a.Latency.P95, b.Latency.P95),
		LatencyP99Ms: delta(a.Latency.P99, b.Latency.P99), ServiceP99Ms: delta(a.Service.P99, b.Service.P99),
	}
}

// goodput is answers below 400 per second of a summary.
func goodput(s *Summary) float64 {
	if s.DurationS <= 0 {
		return 0
	}
	n := s.Codes["1xx"] + s.Codes["2xx"] + s.Codes["3xx"]
	return round1(float64(n) / s.DurationS)
}

// StageDelta compares the phase at the same position in both runs.
type StageDelta struct {
	Index int `json:"index"`
	// Phase labels as "stage.step" with the profile, e.g. "0.0 open 50->800".
	A     string       `json:"a"`
	B     string       `json:"b"`
	Delta SummaryDelta `json:"delta"`
}

// SLODelta compares the SLO crossings.
type SLODelta struct {
	A *SLOSide `json:"a,omitempty"`
	B *SLOSide `json:"b,omitempty"`
	// CrossingOfferedRPS compares the offered rate at the crossing when both
	// runs crossed.
	CrossingOfferedRPS *Delta `json:"crossing_offered_rps,omitempty"`
	LastOKOfferedRPS   *Delta `json:"last_ok_offered_rps,omitempty"`
}

// SLOSide is one run's SLO outcome.
type SLOSide struct {
	Percentile       float64  `json:"percentile"`
	LatencyMs        float64  `json:"latency_ms"`
	Crossed          bool     `json:"crossed"`
	Second           *int     `json:"second,omitempty"`
	OfferedRPS       *float64 `json:"offered_rps,omitempty"`
	LastOKOfferedRPS float64  `json:"last_ok_offered_rps"`
}

// BreakingDelta compares the breaking points.
type BreakingDelta struct {
	A *BreakingPoint `json:"a,omitempty"`
	B *BreakingPoint `json:"b,omitempty"`
	// KneeOfferedRPS when both runs have a knee; SustainableRPS when both
	// found a sustainable rate; PeakGoodputRPS always.
	KneeOfferedRPS *Delta `json:"knee_offered_rps,omitempty"`
	SustainableRPS *Delta `json:"sustainable_rps,omitempty"`
	PeakGoodputRPS Delta  `json:"peak_goodput_rps"`
}

// AlignedPoint is one elapsed second of both runs.
type AlignedPoint struct {
	T int        `json:"t"`
	A *SidePoint `json:"a,omitempty"`
	B *SidePoint `json:"b,omitempty"`
}

// SidePoint is the part of a series point a comparison shows.
type SidePoint struct {
	OfferedRPS  float64 `json:"offered_rps"`
	AchievedRPS float64 `json:"achieved_rps"`
	GoodputRPS  float64 `json:"goodput_rps"`
	ErrorPct    float64 `json:"error_pct"`
	P50Ms       float64 `json:"p50_ms"`
	P95Ms       float64 `json:"p95_ms"`
	P99Ms       float64 `json:"p99_ms"`
	Responses   int64   `json:"responses"`
}

func sidePoint(p *Point) *SidePoint {
	return &SidePoint{
		OfferedRPS: float64(p.Offered), AchievedRPS: p.AchievedRPS, GoodputRPS: p.GoodputRPS,
		ErrorPct: round3(p.ErrorRate * 100), P50Ms: p.Latency.P50, P95Ms: p.Latency.P95, P99Ms: p.Latency.P99,
		Responses: p.Responses,
	}
}

// OfferedBin aggregates the open-model seconds of each run whose offered
// rate falls in [FromRPS, ToRPS): the curves aligned by load rather than by
// time.
type OfferedBin struct {
	FromRPS float64  `json:"from_rps"`
	ToRPS   float64  `json:"to_rps"`
	A       *BinSide `json:"a,omitempty"`
	B       *BinSide `json:"b,omitempty"`
}

// BinSide is one run's seconds in a bin: means of offered, goodput and error
// percentage, and the worst p99.
type BinSide struct {
	Seconds    int     `json:"seconds"`
	OfferedRPS float64 `json:"offered_rps"`
	GoodputRPS float64 `json:"goodput_rps"`
	ErrorPct   float64 `json:"error_pct"`
	MaxP99Ms   float64 `json:"max_p99_ms"`
}

// MaxBins sets the bin width of a comparison: the offered range divided by
// MaxBins, rounded up to a round number, so there are at most MaxBins+1
// bins.
const MaxBins = 25

// Compare compares report b with report a.
func Compare(a, b *Report) *Comparison {
	c := &Comparison{A: runRef(a), B: runRef(b), Notes: []string{}}
	for _, r := range []*Report{a, b} {
		if r.Status == StatusRunning {
			c.Notes = append(c.Notes, fmt.Sprintf("run %s is still running: its numbers are not final", r.ID))
		}
		if r.Status == StatusStopped {
			c.Notes = append(c.Notes, fmt.Sprintf("run %s was stopped before the end of its stages", r.ID))
		}
	}
	if a.Target != b.Target || a.Scenario.Path != b.Scenario.Path || a.Scenario.Method != b.Scenario.Method {
		c.Notes = append(c.Notes, "the runs target different requests (target, method or path differ)")
	}
	if !sameShape(a.Scenario.Stages, b.Scenario.Stages) {
		c.Notes = append(c.Notes, "the runs have different stages: stages are compared by position, and the series by elapsed second and offered rate")
	}
	c.Overall = summaryDelta(&a.Summary, &b.Summary)

	c.Stages = []StageDelta{}
	for i := range min(len(a.Stages), len(b.Stages)) {
		c.Stages = append(c.Stages, StageDelta{Index: i, A: phaseLabel(&a.Stages[i]), B: phaseLabel(&b.Stages[i]), Delta: summaryDelta(&a.Stages[i].Summary, &b.Stages[i].Summary)})
	}
	if len(a.Stages) != len(b.Stages) {
		c.Notes = append(c.Notes, fmt.Sprintf("run A has %d phases and run B %d: only the first %d are compared", len(a.Stages), len(b.Stages), len(c.Stages)))
	}

	c.SLO = SLODelta{A: sloSide(a.SLO), B: sloSide(b.SLO)}
	if sa, sb := c.SLO.A, c.SLO.B; sa != nil && sb != nil {
		if sa.Percentile != sb.Percentile || sa.LatencyMs != sb.LatencyMs {
			c.Notes = append(c.Notes, "the runs have different SLOs")
		}
		if sa.Crossed && sb.Crossed && sa.OfferedRPS != nil && sb.OfferedRPS != nil {
			d := delta(*sa.OfferedRPS, *sb.OfferedRPS)
			c.SLO.CrossingOfferedRPS = &d
		}
		d := delta(sa.LastOKOfferedRPS, sb.LastOKOfferedRPS)
		c.SLO.LastOKOfferedRPS = &d
	}

	ba, bb := breakingOf(a), breakingOf(b)
	c.BreakingPoint = BreakingDelta{A: ba, B: bb, PeakGoodputRPS: delta(ba.PeakGoodputRPS, bb.PeakGoodputRPS)}
	if ba.Knee != nil && bb.Knee != nil {
		d := delta(ba.Knee.OfferedRPS, bb.Knee.OfferedRPS)
		c.BreakingPoint.KneeOfferedRPS = &d
	}
	if sa, sb := ba.Sustainable, bb.Sustainable; sa != nil && sb != nil && sa.Found && sb.Found {
		d := delta(sa.MaxRPS, sb.MaxRPS)
		c.BreakingPoint.SustainableRPS = &d
	}

	c.Series = alignSeries(a, b)
	c.ByOffered = binByOffered(a, b)
	return c
}

func runRef(r *Report) RunRef {
	return RunRef{
		ID: r.ID, Name: r.Name, Status: r.Status, Target: r.Target, Method: r.Scenario.Method, Path: r.Scenario.Path,
		Started: r.Started, DurationS: r.Progress.DurationS,
	}
}

func sameShape(a, b []Stage) bool {
	return slices.EqualFunc(a, b, func(x, y Stage) bool {
		return x.Model == y.Model && x.Duration == y.Duration && x.Rate == y.Rate && x.Steps == y.Steps &&
			x.Concurrency == y.Concurrency && x.ThinkTime == y.ThinkTime &&
			ptrEq(x.ToRate, y.ToRate) && ptrEq(x.ToConcurrency, y.ToConcurrency)
	})
}

func ptrEq[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// phaseLabel describes a phase in a few words.
func phaseLabel(s *StageSum) string {
	if s.Model == ModelOpen {
		if s.ToRate != 0 && s.ToRate != s.Rate {
			return fmt.Sprintf("%d.%d open %g->%g rps", s.Stage, s.Step, s.Rate, s.ToRate)
		}
		return fmt.Sprintf("%d.%d open %g rps", s.Stage, s.Step, s.Rate)
	}
	if s.ToConc != 0 && s.ToConc != s.Concurrency {
		return fmt.Sprintf("%d.%d closed %d->%d workers", s.Stage, s.Step, s.Concurrency, s.ToConc)
	}
	return fmt.Sprintf("%d.%d closed %d workers", s.Stage, s.Step, s.Concurrency)
}

func sloSide(s *SLOResult) *SLOSide {
	if s == nil {
		return nil
	}
	return &SLOSide{
		Percentile: s.Percentile, LatencyMs: s.LatencyMs, Crossed: s.Crossed, Second: s.Second,
		OfferedRPS: s.OfferedRPS, LastOKOfferedRPS: s.LastOKOfferedRPS,
	}
}

// breakingOf returns the report's breaking point, computing it for a report
// without one.
func breakingOf(r *Report) *BreakingPoint {
	if r.BreakingPoint != nil {
		return r.BreakingPoint
	}
	return DetectBreakingPoint(r)
}

// alignSeries pairs the points of both runs by elapsed second.
func alignSeries(a, b *Report) []AlignedPoint {
	byT := map[int]*AlignedPoint{}
	for i := range a.Series {
		p := &a.Series[i]
		byT[p.T] = &AlignedPoint{T: p.T, A: sidePoint(p)}
	}
	for i := range b.Series {
		p := &b.Series[i]
		if ap, ok := byT[p.T]; ok {
			ap.B = sidePoint(p)
		} else {
			byT[p.T] = &AlignedPoint{T: p.T, B: sidePoint(p)}
		}
	}
	out := make([]AlignedPoint, 0, len(byT))
	for _, t := range slices.Sorted(maps.Keys(byT)) {
		out = append(out, *byT[t])
	}
	return out
}

// binByOffered aggregates both runs' open-model seconds into at most
// MaxBins+1 bins of a round width over the offered rate.
func binByOffered(a, b *Report) []OfferedBin {
	sa, sb := bpSeconds(a, nil), bpSeconds(b, nil)
	hi := 0.0
	for _, s := range slices.Concat(sa, sb) {
		if s.open {
			hi = max(hi, s.offered)
		}
	}
	if hi == 0 {
		return []OfferedBin{}
	}
	width := niceWidth(hi / MaxBins)
	n := int(hi/width) + 1
	bins := make([]OfferedBin, n)
	for i := range bins {
		bins[i].FromRPS, bins[i].ToRPS = float64(i)*width, float64(i+1)*width
	}
	add := func(r *Report, secs []bpSecond, side func(*OfferedBin) **BinSide) {
		p99 := map[int]float64{}
		for _, p := range r.Series {
			p99[p.T] = p.Latency.P99
		}
		for _, s := range secs {
			if !s.open {
				continue
			}
			bs := side(&bins[int(s.offered/width)])
			if *bs == nil {
				*bs = &BinSide{}
			}
			x := *bs
			x.Seconds++
			x.OfferedRPS += s.offered
			x.GoodputRPS += s.good
			x.MaxP99Ms = max(x.MaxP99Ms, p99[s.t])
		}
	}
	add(a, sa, func(b *OfferedBin) **BinSide { return &b.A })
	add(b, sb, func(b *OfferedBin) **BinSide { return &b.B })
	errs := func(r *Report) map[int]float64 {
		m := map[int]float64{}
		for _, p := range r.Series {
			m[p.T] = p.ErrorRate * 100
		}
		return m
	}
	ea, eb := errs(a), errs(b)
	for _, side := range []struct {
		secs []bpSecond
		errs map[int]float64
		get  func(*OfferedBin) *BinSide
	}{
		{sa, ea, func(b *OfferedBin) *BinSide { return b.A }},
		{sb, eb, func(b *OfferedBin) *BinSide { return b.B }},
	} {
		for _, s := range side.secs {
			if s.open {
				side.get(&bins[int(s.offered/width)]).ErrorPct += side.errs[s.t]
			}
		}
	}
	out := make([]OfferedBin, 0, n)
	for _, bin := range bins {
		if bin.A == nil && bin.B == nil {
			continue
		}
		for _, x := range []*BinSide{bin.A, bin.B} {
			if x != nil {
				k := float64(x.Seconds)
				x.OfferedRPS, x.GoodputRPS, x.ErrorPct = round1(x.OfferedRPS/k), round1(x.GoodputRPS/k), round3(x.ErrorPct/k)
			}
		}
		out = append(out, bin)
	}
	return out
}

// niceWidth rounds w up to 1, 2 or 5 times a power of ten.
func niceWidth(w float64) float64 {
	if w <= 1 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(w)))
	for _, m := range []float64{1, 2, 5, 10} {
		if m*p >= w {
			return m * p
		}
	}
	return 10 * p
}
