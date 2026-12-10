package loadgen

import (
	"math"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// Report is the state of a run: live while it runs, final once it ends.
// See the package documentation for the JSON shape.
type Report struct {
	ID       string     `json:"id"`
	Name     string     `json:"name,omitempty"`
	Status   string     `json:"status"`
	Target   string     `json:"target"`
	Created  time.Time  `json:"created"`
	Started  *time.Time `json:"started,omitempty"`
	Ended    *time.Time `json:"ended,omitempty"`
	Scenario Scenario   `json:"scenario"`
	Progress Progress   `json:"progress"`
	Summary  Summary    `json:"summary"`
	Stages   []StageSum `json:"stages"`
	Series   []Point    `json:"series"`
	SLO      *SLOResult `json:"slo,omitempty"`
	// BreakingPoint locates where the target stopped keeping up.
	BreakingPoint *BreakingPoint `json:"breaking_point,omitempty"`
}

// Progress is the short form of a run, pushed on the admin WebSocket and
// listed by the API.
type Progress struct {
	ID        string  `json:"id"`
	Name      string  `json:"name,omitempty"`
	Status    string  `json:"status"`
	ElapsedS  float64 `json:"elapsed_s"`
	DurationS float64 `json:"duration_s"`
	Stage     int     `json:"stage"`
	Step      int     `json:"step"`
	// The last complete second; once the run has ended, its last second
	// with traffic (the trailing seconds that only waited for answers are
	// skipped), so a finished run keeps the figures it ended on.
	OfferedRPS   float64 `json:"offered_rps"`
	AchievedRPS  float64 `json:"achieved_rps"`
	LatencyP99Ms float64 `json:"latency_p99_ms"`
	ErrorRate    float64 `json:"error_rate"`
	InFlight     int64   `json:"in_flight"`
	QueueDepth   int64   `json:"queue_depth"`
	// Whole run so far.
	Sent       int64 `json:"sent"`
	Missed     int64 `json:"missed"`
	SLOCrossed bool  `json:"slo_crossed"`
}

// Percentiles are latencies in milliseconds.
type Percentiles struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

// Summary aggregates a stage or the whole run.
type Summary struct {
	DurationS float64 `json:"duration_s"`
	// Offered counts intended sends (open model) or sends (closed model).
	Offered  int64 `json:"offered"`
	Sent     int64 `json:"sent"`
	Missed   int64 `json:"missed"`
	Late     int64 `json:"late"`
	Canceled int64 `json:"canceled"`
	// Expired counts intended sends that waited longer than the request
	// timeout for an in-flight slot: never sent, counted as timeouts.
	Expired int64 `json:"expired"`
	// Responses counts finished requests: answered, timed out (expired
	// included) or failed to connect.
	Responses  int64            `json:"responses"`
	Codes      map[string]int64 `json:"codes"`
	Errors     map[string]int64 `json:"errors"`
	ErrorRate  float64          `json:"error_rate"`
	OfferedRPS float64          `json:"offered_rps"`
	// AchievedRPS is HTTP answers (any status) per second.
	AchievedRPS float64 `json:"achieved_rps"`
	// Latency is measured from the intended send time (coordinated omission
	// corrected); Service from the actual send. They are equal for closed
	// stages.
	Latency Percentiles `json:"latency_ms"`
	Service Percentiles `json:"service_ms"`
}

// StageSum describes one phase: a stage, or one step of a stepped stage.
type StageSum struct {
	Stage       int     `json:"stage"`
	Step        int     `json:"step"`
	Model       string  `json:"model"`
	StartS      float64 `json:"start_s"`
	Rate        float64 `json:"rate,omitempty"`
	ToRate      float64 `json:"to_rate,omitempty"`
	Concurrency int     `json:"concurrency,omitempty"`
	ToConc      int     `json:"to_concurrency,omitempty"`
	Summary     Summary `json:"summary"`
}

// Point is one second of a run.
type Point struct {
	T     int       `json:"t"`
	Time  time.Time `json:"time"`
	Stage int       `json:"stage"`
	Step  int       `json:"step"`
	// Requests scheduled in this second.
	Offered   int64            `json:"offered"`
	Sent      int64            `json:"sent"`
	Missed    int64            `json:"missed"`
	Late      int64            `json:"late"`
	Expired   int64            `json:"expired"`
	Responses int64            `json:"responses"`
	Codes     map[string]int64 `json:"codes"`
	Errors    map[string]int64 `json:"errors"`
	ErrorRate float64          `json:"error_rate"`
	// AchievedRPS counts HTTP answers (any status) that arrived during this
	// second; timeouts and connection failures are not answers.
	AchievedRPS float64 `json:"achieved_rps"`
	// GoodputRPS counts the answers of AchievedRPS with a status below 400.
	GoodputRPS float64     `json:"goodput_rps"`
	Latency    Percentiles `json:"latency_ms"`
	Service    Percentiles `json:"service_ms"`
	// InFlight and QueueDepth are the most requests in flight (sent, not
	// yet answered) and intended sends waiting for an in-flight slot (open
	// model) seen during this second, sampled every 100 ms.
	InFlight   int64 `json:"in_flight"`
	QueueDepth int64 `json:"queue_depth"`
}

// SLOResult evaluates the scenario's SLO over the series and per stage.
type SLOResult struct {
	Percentile float64 `json:"percentile"`
	LatencyMs  float64 `json:"latency_ms"`
	SustainS   int     `json:"sustain_s"`
	// Crossed is true once a crossing has been found; the fields below then
	// describe the first second of it.
	Crossed    bool       `json:"crossed"`
	Second     *int       `json:"second,omitempty"`
	Time       *time.Time `json:"time,omitempty"`
	Stage      *int       `json:"stage,omitempty"`
	Step       *int       `json:"step,omitempty"`
	OfferedRPS *float64   `json:"offered_rps,omitempty"`
	ValueMs    *float64   `json:"value_ms,omitempty"`
	// LastOKOfferedRPS is the highest offered rate of a second that met the
	// SLO before the crossing (or in the whole run without one).
	LastOKOfferedRPS float64 `json:"last_ok_offered_rps"`
	// Stages has one verdict per phase, over all its requests.
	Stages []StageVerdict `json:"stages"`
}

// StageVerdict says whether a phase as a whole met the SLO.
type StageVerdict struct {
	Stage   int     `json:"stage"`
	Step    int     `json:"step"`
	ValueMs float64 `json:"value_ms"`
	Pass    bool    `json:"pass"`
}

func msOf(d time.Duration) float64 {
	return math.Round(float64(d)/float64(time.Microsecond)) / 1000
}

func percentiles(h *stats.Histogram) Percentiles {
	return Percentiles{
		P50: msOf(h.Quantile(0.50)), P90: msOf(h.Quantile(0.90)), P95: msOf(h.Quantile(0.95)),
		P99: msOf(h.Quantile(0.99)), Max: msOf(h.Max()),
	}
}

func classKey(class int) string {
	if class >= 1 && class <= 5 {
		return string(rune('0'+class)) + "xx"
	}
	return "other"
}

// outcomes turns raw counters into the codes map, the errors map, the
// response count and the error rate. Errors are 4xx and 5xx answers,
// timeouts, connection failures and missed sends (the queue was full, so
// they were never sent: a user arriving then would have been turned away).
// The error rate is errors over responses plus missed sends. Missed sends
// have no latency, so when there are any the percentiles of that second or
// stage are a lower bound.
func outcomes(codes *[6]int64, timeouts, connErrs, missed int64) (map[string]int64, map[string]int64, int64, float64) {
	cm, em := map[string]int64{}, map[string]int64{}
	var n, bad int64
	for i, c := range codes {
		if c == 0 {
			continue
		}
		cm[classKey(i)] = c
		n += c
		if i == 4 || i == 5 || i == 0 {
			em[classKey(i)] = c
			bad += c
		}
	}
	if timeouts > 0 {
		em[errTimeout] = timeouts
	}
	if connErrs > 0 {
		em[errConnection] = connErrs
	}
	if missed > 0 {
		em[errMissed] = missed
	}
	n += timeouts + connErrs
	bad += timeouts + connErrs + missed
	rate := 0.0
	if n+missed > 0 {
		rate = math.Round(float64(bad)/float64(n+missed)*1e4) / 1e4
	}
	return cm, em, n, rate
}

func rps(n int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return math.Round(float64(n)/d.Seconds()*10) / 10
}

func summarize(t *tally, d time.Duration) Summary {
	cm, em, n, rate := outcomes(&t.codes, t.timeouts, t.connErrs, t.missed)
	return Summary{
		DurationS: math.Round(d.Seconds()*1000) / 1000,
		Offered:   t.offered, Sent: t.sent, Missed: t.missed, Late: t.late, Canceled: t.canceled, Expired: t.expired,
		Responses: n, Codes: cm, Errors: em, ErrorRate: rate,
		OfferedRPS: rps(t.offered, d), AchievedRPS: rps(answered(&t.codes), d),
		Latency: percentiles(&t.lat), Service: percentiles(&t.svc),
	}
}

// phaseAt returns the index of the phase running at offset t.
func (c *compiled) phaseAt(t time.Duration) int {
	for i := len(c.phases) - 1; i >= 0; i-- {
		if t >= c.phases[i].start {
			return i
		}
	}
	return 0
}

// elapsedLocked is how far the run has got, capped at its planned length.
func (r *Run) elapsedLocked() time.Duration {
	if r.started.IsZero() {
		return 0
	}
	end := time.Now()
	if !r.ended.IsZero() {
		end = r.ended
	}
	return min(end.Sub(r.started), r.c.total)
}

// reportLocked builds the report from the live state. r.mu must be held
// and the run must not have ended yet.
func (r *Run) reportLocked() *Report {
	c := r.c
	rep := &Report{
		ID: r.id, Name: c.sc.Name, Status: r.status, Target: "self", Created: r.created,
		Scenario: c.sc, Stages: make([]StageSum, 0, len(c.phases)), Series: make([]Point, 0, len(r.secs)),
	}
	if !c.self {
		rep.Target = c.base
	}
	if !r.started.IsZero() {
		t := r.started.UTC()
		rep.Started = &t
	}
	if !r.ended.IsZero() {
		t := r.ended.UTC()
		rep.Ended = &t
	}
	elapsed := r.elapsedLocked()
	rep.Summary = summarize(&r.total, elapsed)

	for i := range c.phases {
		ph := &c.phases[i]
		d := ph.dur
		if elapsed < ph.start+ph.dur {
			d = max(elapsed-ph.start, 0)
		}
		ss := StageSum{Stage: ph.stage, Step: ph.step, Model: ph.model, StartS: ph.start.Seconds(), Summary: summarize(&r.phases[i], d)}
		if ph.model == ModelOpen {
			ss.Rate, ss.ToRate = ph.rate0, ph.rate1
		} else {
			ss.Concurrency, ss.ToConc = ph.conc0, ph.conc1
		}
		rep.Stages = append(rep.Stages, ss)
	}

	// While running, the second in progress (and those after it) are left
	// out: their requests are still being scheduled.
	limit := len(r.secs)
	if r.ended.IsZero() {
		limit = min(limit, int(time.Since(r.started)/time.Second))
	}
	for i := 0; i < limit && i < len(r.secs); i++ {
		s := r.secs[i]
		cm, em, n, rate := outcomes(&s.codes, s.timeouts, s.connErrs, s.missed)
		ph := &c.phases[c.phaseAt(time.Duration(i)*time.Second)]
		rep.Series = append(rep.Series, Point{
			T: i, Time: r.started.Add(time.Duration(i) * time.Second).UTC().Truncate(time.Millisecond),
			Stage: ph.stage, Step: ph.step,
			Offered: s.offered, Sent: s.sent, Missed: s.missed, Late: s.late, Expired: s.expired,
			Responses: n, Codes: cm, Errors: em, ErrorRate: rate, AchievedRPS: float64(s.done), GoodputRPS: float64(s.good),
			Latency: percentiles(&s.lat), Service: percentiles(&s.svc),
			InFlight: s.peakInFlight, QueueDepth: s.peakQueue,
		})
	}
	var value func(int) (float64, bool)
	if c.slo != nil {
		rep.SLO = r.evaluateSLO(rep)
		q := c.slo.Percentile / 100
		value = func(i int) (float64, bool) {
			if r.secs[i].lat.Count() == 0 {
				return 0, false
			}
			return msOf(r.secs[i].lat.Quantile(q)), true
		}
	}
	rep.BreakingPoint = detectBreakingPoint(bpSeconds(rep, value), c.slo)
	rep.Progress = r.progress(rep, elapsed)
	return rep
}

// sloScan looks at the first n seconds for the first one whose percentile is
// above the SLO and stays above it for SustainS seconds with responses (or,
// once the run has ended, until the series ends). It returns that second's
// index (-1 without a crossing) and the highest offered count of a second
// that met the SLO before it. r.mu must be held.
func (r *Run) sloScan(n int) (int, float64) {
	slo := r.c.slo
	q := slo.Percentile / 100
	value := func(i int) (float64, bool) {
		s := r.secs[i]
		if s.lat.Count() == 0 {
			return 0, false
		}
		return msOf(s.lat.Quantile(q)), true
	}
	lastOK := 0.0
	for i := 0; i < n; i++ {
		v, ok := value(i)
		if !ok {
			continue
		}
		if v <= slo.LatencyMs {
			lastOK = max(lastOK, float64(r.secs[i].offered))
			continue
		}
		above, back := 1, false
		for j := i + 1; j < n && above < slo.SustainS; j++ {
			w, ok := value(j)
			if !ok {
				continue // seconds without responses neither confirm nor end it
			}
			if w <= slo.LatencyMs {
				back = true
				break
			}
			above++
		}
		// Above the SLO until the last second with responses counts as a
		// crossing only once the run has ended: a running one may still come
		// back below it.
		if above >= slo.SustainS || (!r.ended.IsZero() && !back) {
			return i, lastOK
		}
	}
	return -1, lastOK
}

// evaluateSLO reports the crossing within the report's series and judges
// each phase as a whole. r.mu must be held.
func (r *Run) evaluateSLO(rep *Report) *SLOResult {
	slo := r.c.slo
	q := slo.Percentile / 100
	res := &SLOResult{Percentile: slo.Percentile, LatencyMs: slo.LatencyMs, SustainS: slo.SustainS, Stages: []StageVerdict{}}
	idx, lastOK := r.sloScan(len(rep.Series))
	res.LastOKOfferedRPS = lastOK
	if idx >= 0 {
		p := rep.Series[idx]
		sec, stage, step, offered, at := p.T, p.Stage, p.Step, float64(p.Offered), p.Time
		val := msOf(r.secs[idx].lat.Quantile(q))
		res.Crossed = true
		res.Second, res.Time, res.Stage, res.Step, res.OfferedRPS, res.ValueMs = &sec, &at, &stage, &step, &offered, &val
	}
	for i := range r.c.phases {
		t := &r.phases[i]
		if t.lat.Count() == 0 {
			continue
		}
		v := msOf(t.lat.Quantile(q))
		res.Stages = append(res.Stages, StageVerdict{Stage: r.c.phases[i].stage, Step: r.c.phases[i].step, ValueMs: v, Pass: v <= slo.LatencyMs})
	}
	return res
}

// progress condenses a report. r.mu must be held.
func (r *Run) progress(rep *Report, elapsed time.Duration) Progress {
	ph := &r.c.phases[r.curPhase]
	p := Progress{
		ID: r.id, Name: r.c.sc.Name, Status: r.status,
		ElapsedS: math.Round(elapsed.Seconds()*10) / 10, DurationS: r.c.total.Seconds(),
		Stage: ph.stage, Step: ph.step,
		Sent: rep.Summary.Sent, Missed: rep.Summary.Missed,
		SLOCrossed: rep.SLO != nil && rep.SLO.Crossed,
	}
	if n := len(rep.Series); n > 0 {
		last := rep.Series[n-1]
		if !r.ended.IsZero() {
			for i := n - 1; i >= 0; i-- {
				if pt := rep.Series[i]; pt.Offered > 0 || pt.Sent > 0 {
					last = pt
					break
				}
			}
		}
		p.OfferedRPS, p.AchievedRPS, p.LatencyP99Ms, p.ErrorRate = float64(last.Offered), last.AchievedRPS, last.Latency.P99, last.ErrorRate
		p.InFlight, p.QueueDepth = last.InFlight, last.QueueDepth
	}
	return p
}

// Report returns the run's report: the final one once the run has ended.
// The caller must not modify it.
func (r *Run) Report() *Report {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return r.final
	}
	return r.reportLocked()
}

// Progress returns the run's short form.
func (r *Run) Progress() Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return r.final.Progress
	}
	return r.progressOnlyLocked()
}

// progressOnlyLocked computes progress from the totals and the last
// complete second, without building a report. r.mu must be held.
func (r *Run) progressOnlyLocked() Progress {
	rep := &Report{Summary: Summary{Sent: r.total.sent, Missed: r.total.missed}}
	complete := 0
	if !r.started.IsZero() {
		complete = min(int(time.Since(r.started)/time.Second), len(r.secs))
	}
	if complete > 0 {
		s := r.secs[complete-1]
		_, _, _, rate := outcomes(&s.codes, s.timeouts, s.connErrs, s.missed)
		rep.Series = []Point{{
			Offered: s.offered, AchievedRPS: float64(s.done), ErrorRate: rate, Latency: Percentiles{P99: msOf(s.lat.Quantile(0.99))},
			InFlight: s.peakInFlight, QueueDepth: s.peakQueue,
		}}
	}
	if r.c.slo != nil {
		idx, _ := r.sloScan(complete)
		rep.SLO = &SLOResult{Crossed: idx >= 0}
	}
	return r.progress(rep, r.elapsedLocked())
}

// answered is the number of HTTP answers among the status classes.
func answered(codes *[6]int64) int64 {
	var n int64
	for _, c := range codes {
		n += c
	}
	return n
}
