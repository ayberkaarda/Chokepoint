package loadgen

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html/template"
	"io"
	"math"
	"slices"
	"strings"
	"time"
)

// The HTML report is one self-contained document: no scripts, no external
// assets, charts as inline SVG, one inline style sheet allowed by its hash.
// Every string from a scenario (name, path, headers) goes through
// html/template's contextual escaping.

const reportCSS = `
:root{--surface:#fff;--plane:#f9f9f9;--ink:#191919;--ink2:#666;--grid:#e6e6e6;--axis:#bdbdbd;--a:#257de0;--b:#f47230;--ref:#8a8a8a;--bad:#dc3c3d}
@media (prefers-color-scheme:dark){:root{--surface:#191919;--plane:#0b0b0b;--ink:#efefef;--ink2:#9c9c9c;--grid:#2c2c2c;--axis:#4a4a4a;--a:#338ced;--b:#e76624;--ref:#8a8a8a;--bad:#eb6263}}
*{box-sizing:border-box}
body{margin:0;background:var(--plane);color:var(--ink);font:14px/1.45 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
main{max-width:980px;margin:0 auto;padding:24px 16px 48px}
h1{font-size:20px;margin:0 0 4px}h2{font-size:16px;margin:28px 0 8px}
.sub,.note,figcaption,.muted{color:var(--ink2)}
.card{background:var(--surface);border:1px solid var(--grid);border-radius:8px;padding:12px 16px;margin:8px 0}
.runs{display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:12px}
.key{display:inline-block;width:12px;height:12px;border-radius:3px;vertical-align:-1px;margin-right:6px}
.key.a{background:var(--a)}.key.b{background:var(--b)}
dl{display:grid;grid-template-columns:max-content 1fr;gap:2px 12px;margin:8px 0 0}dt{color:var(--ink2)}dd{margin:0;overflow-wrap:anywhere}
table{border-collapse:collapse;width:100%;font-variant-numeric:tabular-nums}
th,td{text-align:right;padding:4px 8px;border-bottom:1px solid var(--grid);white-space:nowrap}
th:first-child,td:first-child{text-align:left;white-space:normal}
thead th{color:var(--ink2);font-weight:600}
.notes li{margin:2px 0}
figure{margin:0}svg{display:block;width:100%;height:auto}
svg text{fill:var(--ink2);font-size:11px}
.grid{stroke:var(--grid);stroke-width:1}.axis{stroke:var(--axis);stroke-width:1}
.ln{fill:none;stroke-width:2;stroke-linejoin:round;stroke-linecap:round}
.ln.a{stroke:var(--a)}.ln.b{stroke:var(--b)}
.ln.off{stroke-width:1.5;stroke-dasharray:5 4;opacity:.75}
.dot.a{fill:var(--a)}.dot.b{fill:var(--b)}.dot{stroke:var(--surface);stroke-width:2}
.ref{stroke:var(--ref);stroke-width:1.5;stroke-dasharray:3 3;fill:none}.ref.a{stroke:var(--a)}.ref.b{stroke:var(--b)}
.mark.a{stroke:var(--a)}.mark.b{stroke:var(--b)}.mark{stroke-width:1.5;stroke-dasharray:2 3}
.lbl.a{fill:var(--a)}.lbl.b{fill:var(--b)}
.legend{display:flex;gap:16px;flex-wrap:wrap;margin:4px 0 6px;color:var(--ink2);font-size:13px}
.legend .dash{display:inline-block;width:18px;border-top:2px dashed var(--ref);vertical-align:3px;margin-right:6px}
details{margin-top:8px}summary{cursor:pointer;color:var(--ink2)}
.worse{color:var(--bad)}
`

// ReportCSP is the Content-Security-Policy of the HTML reports: nothing may
// load or run except the report's own style sheet.
var ReportCSP = "default-src 'none'; style-src '" + cssHash() + "'; img-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// metaCSP is the same policy for a saved copy opened from disk
// (frame-ancestors is not allowed in a meta element).
var metaCSP = "default-src 'none'; style-src '" + cssHash() + "'; img-src 'none'; base-uri 'none'; form-action 'none'"

func cssHash() string {
	sum := sha256.Sum256([]byte(reportCSS))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}

var reportTmpl = template.Must(template.New("report").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="{{.CSP}}">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>{{.Title}}</title>
<style>` + reportCSS + `</style>
</head>
<body>
<main>
<h1>{{.Title}}</h1>
<p class="sub">Chokepoint load {{if .Compare}}comparison{{else}}run report{{end}}, generated {{.Generated}}. Latency is measured from each request's intended send time; goodput counts answers below 400.</p>
{{if .Notes}}<div class="card"><ul class="notes">{{range .Notes}}<li>{{.}}</li>{{end}}</ul></div>{{end}}

<h2>Runs</h2>
<div class="runs">
{{range .Runs}}<div class="card">
<div><span class="key {{.Class}}"></span><strong>{{.Label}}</strong> {{.Name}}</div>
<dl>
<dt>Run</dt><dd>{{.ID}} ({{.Status}})</dd>
<dt>Request</dt><dd>{{.Method}} {{.Path}}</dd>
<dt>Target</dt><dd>{{.Target}}</dd>
<dt>Started</dt><dd>{{.Started}}</dd>
<dt>Stages</dt><dd>{{range $i, $s := .Stages}}{{if $i}}; {{end}}{{$s}}{{end}}</dd>
{{if .SLO}}<dt>SLO</dt><dd>{{.SLO}}</dd>{{end}}
{{range .Headers}}<dt>Header</dt><dd>{{.Name}}: {{.Value}}</dd>{{end}}
</dl>
</div>
{{end}}</div>

<h2>Breaking point</h2>
<div class="card"><table>
<thead><tr><th></th>{{range .Runs}}<th><span class="key {{.Class}}"></span>{{.Label}}</th>{{end}}{{if .Compare}}<th>B − A</th>{{end}}</tr></thead>
<tbody>{{range .Breaking}}<tr><td>{{.Name}}</td>{{range .Cells}}<td>{{.}}</td>{{end}}</tr>{{end}}</tbody>
</table>
{{range .Runs}}{{if .BPReason}}<p class="note"><strong>{{.Label}}:</strong> {{.BPReason}}</p>{{end}}{{end}}
</div>

<h2>Overall</h2>
<div class="card"><table>
<thead><tr><th>Metric</th>{{range .Runs}}<th><span class="key {{.Class}}"></span>{{.Label}}</th>{{end}}{{if .Compare}}<th>B − A</th>{{end}}</tr></thead>
<tbody>{{range .Overall}}<tr><td>{{.Name}}</td>{{range .Cells}}<td>{{.}}</td>{{end}}</tr>{{end}}</tbody>
</table></div>

<h2>Stages</h2>
<div class="card"><table>
<thead><tr><th>Phase</th><th>Run</th><th>Achieved/s</th><th>Goodput/s</th><th>Error %</th><th>p50 ms</th><th>p95 ms</th><th>p99 ms</th></tr></thead>
<tbody>{{range .Stages}}<tr><td>{{.Phase}}</td><td>{{.Run}}</td>{{range .Cells}}<td>{{.}}</td>{{end}}</tr>{{end}}</tbody>
</table></div>

{{range .Charts}}<h2>{{.Title}}</h2>
<figure class="card">
<div class="legend">{{range .Legend}}<span>{{if .Class}}<span class="key {{.Class}}"></span>{{else}}<span class="dash"></span>{{end}}{{.Text}}</span>{{end}}</div>
<svg viewBox="0 0 {{.W}} {{.H}}" role="img" aria-label="{{.Title}}">
<title>{{.Title}}</title>
{{range .YTicks}}<line class="grid" x1="{{.X1}}" x2="{{.X2}}" y1="{{.Y}}" y2="{{.Y}}"/><text x="{{.LX}}" y="{{.LY}}" text-anchor="end">{{.Label}}</text>
{{end}}{{range .XTicks}}<text x="{{.X}}" y="{{.LY}}" text-anchor="middle">{{.Label}}</text>
{{end}}<line class="axis" x1="{{.X0}}" x2="{{.X1}}" y1="{{.Y0}}" y2="{{.Y0}}"/>
{{range .Refs}}<path class="ref {{.Class}}" d="{{.D}}"/>{{if .Label}}<text x="{{.LX}}" y="{{.LY}}" text-anchor="end">{{.Label}}</text>{{end}}
{{end}}{{range .Marks}}<line class="mark {{.Class}}" x1="{{.X}}" x2="{{.X}}" y1="{{.Y1}}" y2="{{.Y2}}"/><text class="lbl {{.Class}}" x="{{.LX}}" y="{{.LY}}">{{.Label}}</text>
{{end}}{{range .Lines}}<polyline class="ln {{.Class}}" points="{{.Points}}"/>
{{end}}{{range .Dots}}<circle class="dot {{.Class}}" cx="{{.X}}" cy="{{.Y}}" r="4"><title>{{.Tip}}</title></circle>
{{end}}<text x="{{.XLabelX}}" y="{{.H}}" dy="-4" text-anchor="middle">{{.XLabel}}</text>
</svg>
<figcaption>{{.Caption}}</figcaption>
</figure>
{{end}}
<h2>Series</h2>
<div class="card"><details><summary>Per-second data ({{if .SeriesStride}}one second in {{.SeriesStride}} of {{.SeriesTotal}}; the JSON report has them all{{else}}{{len .Series}} seconds{{end}})</summary>
<table>
<thead><tr><th>t (s)</th>{{range .Runs}}<th>{{.Label}} offered</th><th>{{.Label}} goodput</th><th>{{.Label}} err %</th><th>{{.Label}} p99 ms</th>{{end}}</tr></thead>
<tbody>{{range .Series}}<tr><td>{{.T}}</td>{{range .Cells}}<td>{{.}}</td>{{end}}</tr>{{end}}</tbody>
</table></details></div>
</main>
</body>
</html>
`))

type htmlRun struct {
	Label, Class                           string
	ID, Name, Status, Method, Path, Target string
	Started, SLO, BPReason                 string
	Stages                                 []string
	Headers                                []htmlHeader
}

type htmlHeader struct{ Name, Value string }

type htmlRow struct {
	Name  string
	Cells []string
}

type htmlStageRow struct {
	Phase, Run string
	Cells      []string
}

type htmlSeriesRow struct {
	T     int
	Cells []string
}

type htmlView struct {
	Title, Generated, CSP string
	Compare               bool
	Notes                 []string
	Runs                  []htmlRun
	Breaking, Overall     []htmlRow
	Stages                []htmlStageRow
	Charts                []svgChart
	Series                []htmlSeriesRow
	// SeriesStride is k when only every k-th second is listed.
	SeriesStride, SeriesTotal int
}

// Bounds of an HTML report, whatever the run length: points per chart line,
// dots per run and rows of the series table. Longer runs are downsampled.
const (
	maxChartPoints = 600
	maxDots        = 600
	maxTableRows   = 600
)

// stride is the step that keeps n items within limit.
func stride(n, limit int) int {
	return max(1, (n+limit-1)/limit)
}

// downsample merges runs of consecutive points so that at most limit
// remain: x is the first of each run, y the aggregate of its values.
func downsample(pts [][2]float64, limit int, agg func([]float64) float64) [][2]float64 {
	k := stride(len(pts), limit)
	if k == 1 {
		return pts
	}
	out := make([][2]float64, 0, limit)
	for i := 0; i < len(pts); i += k {
		end := min(i+k, len(pts))
		ys := make([]float64, 0, k)
		for _, p := range pts[i:end] {
			ys = append(ys, p[1])
		}
		out = append(out, [2]float64{pts[i][0], agg(ys)})
	}
	return out
}

func mean(v []float64) float64 {
	t := 0.0
	for _, x := range v {
		t += x
	}
	return t / float64(len(v))
}

func maxOf(v []float64) float64 { return slices.Max(v) }

// WriteHTML renders the report of one run (b nil) or the comparison of b
// with a as a self-contained HTML document. Serve it with ReportCSP.
func WriteHTML(w io.Writer, a, b *Report, now time.Time) error {
	reps := []*Report{a}
	if b != nil {
		reps = append(reps, b)
	}
	v := htmlView{Generated: now.UTC().Format(time.RFC3339), CSP: metaCSP, Compare: b != nil, Notes: []string{}}
	labels, classes := []string{"A", "B"}, []string{"a", "b"}
	if b == nil {
		labels[0] = "Run"
		v.Title = "Load run " + runTitle(a)
	} else {
		v.Title = "Load runs compared: " + runTitle(a) + " vs " + runTitle(b)
	}
	var cmp *Comparison
	if b != nil {
		cmp = Compare(a, b)
		v.Notes = cmp.Notes
	} else if a.Status == StatusRunning {
		v.Notes = append(v.Notes, "the run is still going: its numbers are not final")
	}
	bps := make([]*BreakingPoint, len(reps))
	for i, r := range reps {
		bps[i] = breakingOf(r)
		v.Runs = append(v.Runs, htmlRunOf(r, labels[i], classes[i], bps[i]))
	}

	// Breaking point and SLO rows.
	cells := func(f func(i int) string, d *Delta) []string {
		out := make([]string, 0, 3)
		for i := range reps {
			out = append(out, f(i))
		}
		if b != nil {
			out = append(out, fmtDelta(d))
		}
		return out
	}
	kneeRPS := func(i int) string {
		if k := bps[i].Knee; k != nil {
			return fmt.Sprintf("%g req/s (s %d)", k.OfferedRPS, k.Second)
		}
		return "none"
	}
	var dKnee, dSust, dPeak, dCross *Delta
	if cmp != nil {
		dKnee, dSust, dPeak, dCross = cmp.BreakingPoint.KneeOfferedRPS, cmp.BreakingPoint.SustainableRPS, &cmp.BreakingPoint.PeakGoodputRPS, cmp.SLO.CrossingOfferedRPS
	}
	v.Breaking = []htmlRow{
		{"Knee (goodput < 90% of offered)", cells(kneeRPS, dKnee)},
		{"Confidence", cells(func(i int) string { return bps[i].Confidence }, nil)},
		{"Last offered rate kept up", cells(func(i int) string {
			if k := bps[i].Knee; k != nil {
				return fmt.Sprintf("%g req/s", k.LastOKOfferedRPS)
			}
			return "–"
		}, nil)},
		{"Max sustainable rate within SLO", cells(func(i int) string {
			s := bps[i].Sustainable
			switch {
			case s == nil:
				return "no SLO"
			case !s.Found:
				return "none"
			}
			return fmt.Sprintf("%g req/s (s %d–%d)", s.MaxRPS, s.FromS, s.ToS)
		}, dSust)},
		{"Peak goodput (3 s smoothed)", cells(func(i int) string { return fmt.Sprintf("%g req/s", bps[i].PeakGoodputRPS) }, dPeak)},
		{"SLO crossing", cells(func(i int) string {
			s := reps[i].SLO
			switch {
			case s == nil:
				return "no SLO"
			case !s.Crossed || s.OfferedRPS == nil || s.Second == nil || s.ValueMs == nil:
				return "not crossed"
			}
			return fmt.Sprintf("%g req/s (s %d, %g ms)", *s.OfferedRPS, *s.Second, *s.ValueMs)
		}, dCross)},
	}
	if b == nil {
		for i := range v.Breaking {
			v.Breaking[i].Cells = v.Breaking[i].Cells[:1]
		}
	}

	// Overall rows.
	var sd SummaryDelta
	if cmp != nil {
		sd = cmp.Overall
	} else {
		sd = summaryDelta(&a.Summary, &a.Summary)
	}
	for _, m := range []struct {
		name string
		d    Delta
	}{
		{"Offered req/s", sd.OfferedRPS}, {"Achieved req/s", sd.AchievedRPS}, {"Goodput req/s", sd.GoodputRPS},
		{"Error %", sd.ErrorPct}, {"Missed sends", sd.Missed},
		{"Latency p50 ms", sd.LatencyP50Ms}, {"Latency p95 ms", sd.LatencyP95Ms}, {"Latency p99 ms", sd.LatencyP99Ms},
		{"Service time p99 ms", sd.ServiceP99Ms},
	} {
		row := htmlRow{Name: m.name, Cells: []string{fmtNum(m.d.A)}}
		if b != nil {
			d := m.d
			row.Cells = append(row.Cells, fmtNum(d.B), fmtDelta(&d))
		}
		v.Overall = append(v.Overall, row)
	}

	// Stage rows, interleaved by position.
	n := 0
	for _, r := range reps {
		n = max(n, len(r.Stages))
	}
	for i := range n {
		for j, r := range reps {
			if i >= len(r.Stages) {
				continue
			}
			s := &r.Stages[i]
			v.Stages = append(v.Stages, htmlStageRow{Phase: phaseLabel(s), Run: labels[j], Cells: []string{
				fmtNum(s.Summary.AchievedRPS), fmtNum(goodput(&s.Summary)), fmtNum(round3(s.Summary.ErrorRate * 100)),
				fmtNum(s.Summary.Latency.P50), fmtNum(s.Summary.Latency.P95), fmtNum(s.Summary.Latency.P99),
			}})
		}
	}

	// Series table and charts.
	var other *Report
	if b != nil {
		other = b
	}
	aligned := alignSeries(a, orEmpty(other))
	k := stride(len(aligned), maxTableRows)
	if k > 1 {
		v.SeriesStride, v.SeriesTotal = k, len(aligned)
	}
	for n, p := range aligned {
		if n%k != 0 {
			continue
		}
		row := htmlSeriesRow{T: p.T}
		for _, sp := range []*SidePoint{p.A, p.B}[:len(reps)] {
			if sp == nil {
				row.Cells = append(row.Cells, "", "", "", "")
				continue
			}
			p99 := ""
			if sp.Responses > 0 {
				p99 = fmtNum(sp.P99Ms)
			}
			row.Cells = append(row.Cells, fmtNum(sp.OfferedRPS), fmtNum(sp.GoodputRPS), fmtNum(sp.ErrorPct), p99)
		}
		v.Series = append(v.Series, row)
	}
	runs := make([]chartRun, 0, len(reps))
	for i, r := range reps {
		runs = append(runs, chartRun{rep: r, label: labels[i], class: classes[i], bp: bps[i]})
	}
	v.Charts = charts(runs)

	return reportTmpl.Execute(w, v)
}

func orEmpty(r *Report) *Report {
	if r == nil {
		return &Report{}
	}
	return r
}

func runTitle(r *Report) string {
	if r.Name != "" {
		return r.Name
	}
	return r.ID
}

func htmlRunOf(r *Report, label, class string, bp *BreakingPoint) htmlRun {
	h := htmlRun{
		Label: label, Class: class, ID: r.ID, Name: r.Name, Status: r.Status, Method: r.Scenario.Method,
		Path: r.Scenario.Path, Target: r.Target, BPReason: bp.Reason,
	}
	if r.Started != nil {
		h.Started = r.Started.UTC().Format(time.RFC3339)
	}
	for i := range r.Stages {
		h.Stages = append(h.Stages, phaseLabel(&r.Stages[i]))
	}
	if s := r.SLO; s != nil {
		h.SLO = fmt.Sprintf("p%g ≤ %g ms, sustained %d s", s.Percentile, s.LatencyMs, s.SustainS)
	}
	names := make([]string, 0, len(r.Scenario.Headers))
	for k := range r.Scenario.Headers {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		h.Headers = append(h.Headers, htmlHeader{Name: k, Value: r.Scenario.Headers[k]})
	}
	return h
}

func fmtNum(v float64) string {
	switch {
	case v == math.Trunc(v) && math.Abs(v) < 1e15:
		return fmt.Sprintf("%.0f", v)
	case math.Abs(v) >= 100:
		return fmt.Sprintf("%.1f", v)
	}
	return fmt.Sprintf("%.3g", v)
}

func fmtDelta(d *Delta) string {
	if d == nil {
		return "–"
	}
	s := fmtNum(d.Delta)
	if d.Delta > 0 {
		s = "+" + s
	}
	if d.DeltaPct != nil {
		s += fmt.Sprintf(" (%+.1f%%)", *d.DeltaPct)
	}
	return s
}

// svgChart is one inline SVG chart; coordinates are precomputed.
type svgChart struct {
	Title, Caption, XLabel string
	W, H                   int
	X0, X1, Y0             float64
	XLabelX                float64
	YTicks                 []yTick
	XTicks                 []xTick
	Lines                  []svgLine
	Dots                   []svgDot
	Refs                   []svgRef
	Marks                  []svgMark
	Legend                 []legendItem
}

type yTick struct {
	X1, X2, Y, LX, LY float64
	Label             string
}

type xTick struct {
	X, LY float64
	Label string
}

type svgLine struct{ Class, Points string }

type svgDot struct {
	Class, Tip string
	X, Y       float64
}

type svgRef struct {
	Class    string
	D, Label string
	LX, LY   float64
}

type svgMark struct {
	Class, Label      string
	X, Y1, Y2, LX, LY float64
}

type legendItem struct{ Class, Text string }

const (
	chartW, chartH                   = 720, 260
	padL, padR, padT, padB           = 56.0, 16.0, 14.0, 34.0
	plotX0, plotX1, plotY0, plotYTop = padL, chartW - padR, chartH - padB, padT
)

// scale maps a value range onto the plot area.
type scale struct {
	lo, hi, from, to float64
	log              bool
}

func (s scale) at(v float64) float64 {
	lo, hi := s.lo, s.hi
	if s.log {
		v, lo, hi = math.Log10(max(v, s.lo)), math.Log10(lo), math.Log10(hi)
	}
	if hi == lo {
		return s.from
	}
	return math.Round((s.from+(v-lo)/(hi-lo)*(s.to-s.from))*10) / 10
}

// linTicks returns round ticks from 0 to at least hi.
func linTicks(hi float64) (float64, []float64) {
	if hi <= 0 {
		hi = 1
	}
	step := niceWidth(hi / 5)
	top := math.Ceil(hi/step) * step
	var t []float64
	for v := 0.0; v <= top+step/2; v += step {
		t = append(t, v)
	}
	return top, t
}

func newChart(title, caption, xlabel string) svgChart {
	return svgChart{Title: title, Caption: caption, XLabel: xlabel, W: chartW, H: chartH, X0: plotX0, X1: plotX1, Y0: plotY0, XLabelX: (plotX0 + plotX1) / 2}
}

func (c *svgChart) yTicks(ys scale, ticks []float64, unit string) {
	for _, v := range ticks {
		y := ys.at(v)
		c.YTicks = append(c.YTicks, yTick{X1: plotX0, X2: plotX1, Y: y, LX: plotX0 - 6, LY: y + 4, Label: fmtNum(v) + unit})
	}
}

func (c *svgChart) xTicks(xs scale, ticks []float64) {
	for _, v := range ticks {
		c.XTicks = append(c.XTicks, xTick{X: xs.at(v), LY: plotY0 + 15, Label: fmtNum(v)})
	}
}

func points(xs, ys scale, pts [][2]float64) string {
	var sb strings.Builder
	for i, p := range pts {
		if i > 0 {
			sb.WriteByte(' ')
		}
		fmt.Fprintf(&sb, "%g,%g", xs.at(p[0]), ys.at(p[1]))
	}
	return sb.String()
}

// chartRun is one run as the charts draw it.
type chartRun struct {
	rep          *Report
	label, class string
	bp           *BreakingPoint
}

func charts(runs []chartRun) []svgChart {
	reps := make([]*Report, 0, len(runs))
	for _, cr := range runs {
		reps = append(reps, cr.rep)
	}
	maxT, maxRate, maxLat, minLat := 1.0, 1.0, 1.0, math.Inf(1)
	var slo *SLOResult // the highest objective, for the scale
	for _, r := range reps {
		for _, p := range r.Series {
			maxT = max(maxT, float64(p.T))
			maxRate = max(maxRate, float64(p.Offered), p.GoodputRPS)
			if p.Responses > 0 {
				maxLat = max(maxLat, p.Latency.P99)
				minLat = min(minLat, p.Latency.P99)
			}
		}
		if r.SLO != nil && (slo == nil || r.SLO.LatencyMs > slo.LatencyMs) {
			slo = r.SLO
		}
	}
	_, tTicks := linTicks(maxT)
	tTop := tTicks[len(tTicks)-1]
	xsT := scale{lo: 0, hi: tTop, from: plotX0, to: plotX1}
	rateTop, rateTicks := linTicks(maxRate)
	ysRate := scale{lo: 0, hi: rateTop, from: plotY0, to: plotYTop}

	// 1. Goodput and offered over time.
	c1 := newChart("Goodput and offered rate over time",
		"Solid: goodput (answers below 400 per second). Dashed: offered requests per second (scheduled). Dotted verticals mark each run's knee.", "elapsed seconds")
	c1.yTicks(ysRate, rateTicks, "")
	c1.xTicks(xsT, tTicks)
	for i, cr := range runs {
		r := cr.rep
		var off, good [][2]float64
		for _, p := range r.Series {
			if p.Offered > 0 {
				off = append(off, [2]float64{float64(p.T), float64(p.Offered)})
			}
			good = append(good, [2]float64{float64(p.T), p.GoodputRPS})
		}
		off, good = downsample(off, maxChartPoints, mean), downsample(good, maxChartPoints, mean)
		c1.Lines = append(c1.Lines, svgLine{Class: cr.class + " off", Points: points(xsT, ysRate, off)}, svgLine{Class: cr.class, Points: points(xsT, ysRate, good)})
		c1.Legend = append(c1.Legend, legendItem{Class: cr.class, Text: cr.label + " goodput (dashed: offered)"})
		if k := cr.bp.Knee; k != nil {
			x := xsT.at(float64(k.Second))
			c1.Marks = append(c1.Marks, svgMark{Class: cr.class, Label: fmt.Sprintf("%s knee %g req/s", cr.label, k.OfferedRPS), X: x, Y1: plotY0, Y2: plotYTop, LX: x + 4, LY: plotYTop + 10 + 13*float64(i)})
		}
	}

	// 2. p99 over time, log scale.
	if math.IsInf(minLat, 1) {
		minLat = 1
	}
	lo := math.Pow(10, math.Floor(math.Log10(max(minLat, 0.01))))
	hi := math.Pow(10, math.Ceil(math.Log10(max(maxLat, lo*10))))
	if slo != nil {
		hi = max(hi, math.Pow(10, math.Ceil(math.Log10(slo.LatencyMs*1.01))))
	}
	ysLat := scale{lo: lo, hi: hi, from: plotY0, to: plotYTop, log: true}
	c2 := newChart("p99 latency over time",
		"Logarithmic scale. Latency from the intended send time; seconds without responses are gaps.", "elapsed seconds")
	var latTicks []float64
	for v := lo; v <= hi*1.001; v *= 10 {
		latTicks = append(latTicks, v)
	}
	c2.yTicks(ysLat, latTicks, " ms")
	c2.xTicks(xsT, tTicks)
	// One objective line, gray, when the runs share it; one per run, in its
	// color, when they differ.
	same := true
	if len(reps) == 2 {
		sa, sb := reps[0].SLO, reps[1].SLO
		same = sa != nil && sb != nil && sa.LatencyMs == sb.LatencyMs && sa.Percentile == sb.Percentile
	}
	for i, cr := range runs {
		r := cr.rep
		o := r.SLO
		if o == nil || same && i > 0 {
			continue
		}
		y := ysLat.at(o.LatencyMs)
		ref := svgRef{D: fmt.Sprintf("M%g %gH%g", plotX0, y, plotX1), Label: fmt.Sprintf("SLO p%g %g ms", o.Percentile, o.LatencyMs), LX: plotX1 - 4, LY: y - 4}
		if !same {
			ref.Class, ref.Label = cr.class, cr.label+" "+ref.Label
		}
		c2.Refs = append(c2.Refs, ref)
	}
	if len(c2.Refs) > 0 {
		c2.Legend = append(c2.Legend, legendItem{Text: "SLO"})
	}
	for _, cr := range runs {
		r := cr.rep
		var seg [][2]float64
		flush := func() {
			if len(seg) > 0 {
				seg = downsample(seg, maxChartPoints, maxOf)
				c2.Lines = append(c2.Lines, svgLine{Class: cr.class, Points: points(xsT, ysLat, seg)})
			}
			seg = nil
		}
		for _, p := range r.Series {
			if p.Responses == 0 {
				flush()
				continue
			}
			seg = append(seg, [2]float64{float64(p.T), p.Latency.P99})
		}
		flush()
		c2.Legend = append(c2.Legend, legendItem{Class: cr.class, Text: cr.label + " p99"})
	}

	// 3. Goodput against offered rate.
	xsRate := scale{lo: 0, hi: rateTop, from: plotX0, to: plotX1}
	c3 := newChart("Goodput against offered rate",
		"One dot per open-model second (every k-th second past 600 seconds; hover for values). Dashed diagonal: goodput equal to the offered rate.", "offered requests per second")
	c3.yTicks(ysRate, rateTicks, "")
	c3.xTicks(xsRate, rateTicks)
	c3.Refs = append(c3.Refs, svgRef{D: fmt.Sprintf("M%g %gL%g %g", xsRate.at(0), ysRate.at(0), xsRate.at(rateTop), ysRate.at(rateTop))})
	c3.Legend = append(c3.Legend, legendItem{Text: "goodput = offered"})
	for _, cr := range runs {
		r := cr.rep
		var open []bpSecond
		for _, s := range bpSeconds(r, nil) {
			if s.open {
				open = append(open, s)
			}
		}
		k := stride(len(open), maxDots)
		for n, s := range open {
			if n%k != 0 {
				continue
			}
			c3.Dots = append(c3.Dots, svgDot{Class: cr.class, X: xsRate.at(s.offered), Y: ysRate.at(s.good),
				Tip: fmt.Sprintf("%s, second %d: offered %g, goodput %g req/s", cr.label, s.t, s.offered, s.good)})
		}
		c3.Legend = append(c3.Legend, legendItem{Class: cr.class, Text: cr.label})
	}
	return []svgChart{c1, c2, c3}
}
