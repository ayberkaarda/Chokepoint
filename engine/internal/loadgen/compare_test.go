package loadgen

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func recordedRamp(t *testing.T) *Report {
	t.Helper()
	b, err := os.ReadFile("testdata/degrading-ramp.json")
	if err != nil {
		t.Fatal(err)
	}
	var rep Report
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	return &rep
}

// slower returns a copy of rep whose target gives out earlier: goodput is
// capped at capRPS and latency is doubled.
func slower(rep *Report, capRPS float64) *Report {
	b, _ := json.Marshal(rep)
	var out Report
	_ = json.Unmarshal(b, &out)
	out.ID, out.Name = "b0b0b0b0b0b0b0b0", "after the rule change"
	for i := range out.Series {
		p := &out.Series[i]
		p.GoodputRPS = min(p.GoodputRPS, capRPS)
		p.AchievedRPS = min(p.AchievedRPS, capRPS)
		p.Latency.P99 *= 2
	}
	out.Summary.Latency.P99 *= 2
	out.Summary.AchievedRPS -= 10
	out.BreakingPoint = nil // recomputed by Compare
	return &out
}

func TestCompareRuns(t *testing.T) {
	a := recordedRamp(t)
	b := slower(a, 250)
	c := Compare(a, b)
	if c.A.ID != a.ID || c.B.ID != b.ID || len(c.Notes) != 0 {
		t.Fatalf("refs %+v %+v notes %v", c.A, c.B, c.Notes)
	}
	if d := c.Overall.LatencyP99Ms; d.B != 2*d.A || d.DeltaPct == nil || *d.DeltaPct != 100 {
		t.Errorf("p99 delta %+v", d)
	}
	if d := c.Overall.AchievedRPS; d.Delta != -10 {
		t.Errorf("achieved delta %+v", d)
	}
	if len(c.Stages) != 1 || c.Stages[0].A != "0.0 open 50->800 rps" {
		t.Errorf("stages %+v", c.Stages)
	}
	k := c.BreakingPoint.KneeOfferedRPS
	if k == nil || k.A != 378 || k.B >= k.A || k.B < 250 {
		t.Errorf("knee delta %+v (b %+v)", k, c.BreakingPoint.B)
	}
	if c.BreakingPoint.PeakGoodputRPS.B > 250 {
		t.Errorf("peak goodput %+v", c.BreakingPoint.PeakGoodputRPS)
	}
	if s := c.SLO.CrossingOfferedRPS; s == nil || s.A != 378 {
		t.Errorf("slo crossing %+v", s)
	}
	if len(c.Series) != len(a.Series) || c.Series[17].A == nil || c.Series[17].B == nil || c.Series[17].B.P99Ms != 2*c.Series[17].A.P99Ms {
		t.Errorf("series %d points", len(c.Series))
	}
	if len(c.ByOffered) == 0 || len(c.ByOffered) > MaxBins+1 {
		t.Fatalf("%d bins", len(c.ByOffered))
	}
	seconds := 0
	for _, bin := range c.ByOffered {
		if bin.A != nil {
			seconds += bin.A.Seconds
			if bin.A.OfferedRPS < bin.FromRPS || bin.A.OfferedRPS >= bin.ToRPS {
				t.Errorf("bin %+v holds offered %v", bin, bin.A.OfferedRPS)
			}
		}
	}
	if seconds != 40 {
		t.Errorf("bins hold %d seconds of A, want 40", seconds)
	}
}

func TestCompareFlagsMismatches(t *testing.T) {
	a := recordedRamp(t)
	b := slower(a, 250)
	b.Status = StatusRunning
	b.Scenario.Path = "/orders"
	b.Scenario.Stages = append(b.Scenario.Stages, Stage{Model: ModelOpen, Rate: 10, Duration: Duration(time.Second)})
	b.Stages = append(b.Stages, b.Stages[0])
	b.SLO.LatencyMs = 100
	notes := strings.Join(Compare(a, b).Notes, "\n")
	for _, want := range []string{"still running", "different requests", "different stages", "1 phases and run B 2", "different SLOs"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
}

func TestNiceWidth(t *testing.T) {
	for in, want := range map[float64]float64{0.3: 1, 1: 1, 1.5: 2, 3: 5, 7: 10, 32: 50, 120: 200} {
		if got := niceWidth(in); got != want {
			t.Errorf("niceWidth(%v) = %v, want %v", in, got, want)
		}
	}
}

// hostile strings in every user-controlled field of a report.
const (
	xssName   = `</title><script>alert(1)</script><svg onload=alert(2)>`
	xssHeader = `"><img src=x onerror=alert(3)>`
	xssPath   = `/x"><script>alert(4)</script>`
)

func hostile(rep *Report) *Report {
	b, _ := json.Marshal(rep)
	var out Report
	_ = json.Unmarshal(b, &out)
	out.Name = xssName
	out.Target = `javascript:alert(5)`
	out.Scenario.Path = xssPath
	out.Scenario.Headers = map[string]string{`X-<b>`: xssHeader, "Authorization": "[REDACTED]"}
	return &out
}

func TestHTMLReportEscapesUserStrings(t *testing.T) {
	a := hostile(recordedRamp(t))
	b := hostile(slower(recordedRamp(t), 250))
	b.Name = xssName + "B"
	for name, render := range map[string]func(*bytes.Buffer) error{
		"single":  func(w *bytes.Buffer) error { return WriteHTML(w, a, nil, time.Unix(0, 0)) },
		"compare": func(w *bytes.Buffer) error { return WriteHTML(w, a, b, time.Unix(0, 0)) },
	} {
		var buf bytes.Buffer
		if err := render(&buf); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		doc := buf.String()
		lower := strings.ToLower(doc)
		for _, bad := range []string{"<script", "<img", "<svg onload", "<b>", "javascript:alert(5)\""} {
			if strings.Contains(lower, bad) {
				t.Errorf("%s: unescaped %q in the document", name, bad)
			}
		}
		// The strings are there, escaped.
		for _, want := range []string{"&lt;/title&gt;&lt;script&gt;alert(1)&lt;/script&gt;", "&#34;&gt;&lt;img src=x onerror=alert(3)&gt;", "X-&lt;b&gt;"} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s: escaped %q missing", name, want)
			}
		}
		// Every element and attribute is one the template writes: no event
		// handler attributes at all.
		if regexp.MustCompile(`<[^>]*\son[a-z]+=`).MatchString(lower) {
			t.Errorf("%s: an event handler attribute in the document", name)
		}
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") || strings.Contains(lower, "src=") && !strings.Contains(lower, "src=x") {
			t.Errorf("%s: the document references an external resource", name)
		}
		if m := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]*)">`).FindStringSubmatch(doc); m == nil || html.UnescapeString(m[1]) != metaCSP {
			t.Errorf("%s: meta CSP missing", name)
		}
		if strings.Count(doc, "<svg ") != 3 {
			t.Errorf("%s: %d charts, want 3", name, strings.Count(doc, "<svg "))
		}
	}
}

func TestHTMLReportStyleMatchesItsHash(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteHTML(&buf, recordedRamp(t), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	doc := buf.String()
	i, j := strings.Index(doc, "<style>"), strings.Index(doc, "</style>")
	if i < 0 || j < i || doc[i+len("<style>"):j] != reportCSS {
		t.Fatal("the style element is not the hashed style sheet")
	}
	if strings.Count(doc, "<style") != 1 || strings.Contains(doc, " style=") {
		t.Error("styles outside the hashed sheet are blocked by the CSP")
	}
	if !strings.Contains(ReportCSP, "default-src 'none'") || !strings.Contains(ReportCSP, "frame-ancestors 'none'") || strings.Contains(ReportCSP, "unsafe") {
		t.Errorf("policy %q", ReportCSP)
	}
	for _, want := range []string{"Knee (goodput &lt; 90% of offered)", "378 req/s (s 17)", "341 req/s (s 15–16)", "high"} {
		if !strings.Contains(doc, want) {
			t.Errorf("report lacks %q", want)
		}
	}
}

// handRun is a small open-model report built by hand.
func handRun(id string, offered, goodput, errPct, p99 []float64, lastOK float64) *Report {
	r := &Report{ID: id, Status: StatusCompleted, Target: "self",
		Scenario: Scenario{Path: "/", Method: "GET", Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: Duration(time.Duration(len(offered)) * time.Second)}}},
		SLO:      &SLOResult{Percentile: 99, LatencyMs: 250, SustainS: 2, LastOKOfferedRPS: lastOK},
	}
	for i := range offered {
		r.Series = append(r.Series, Point{T: i, Offered: int64(offered[i]), GoodputRPS: goodput[i], ErrorRate: errPct[i] / 100,
			Responses: int64(offered[i]), Latency: Percentiles{P99: p99[i]}})
	}
	return r
}

func TestCompareBinsAndSigns(t *testing.T) {
	a := handRun("a", []float64{100, 100, 100, 100}, []float64{90, 100, 80, 100}, []float64{10, 0, 20, 0}, []float64{10, 30, 20, 5}, 300)
	b := handRun("b", []float64{100, 100, 100, 100}, []float64{100, 100, 100, 100}, []float64{0, 0, 0, 0}, []float64{1, 2, 3, 4}, 250)
	c := Compare(a, b)
	if len(c.ByOffered) != 1 {
		t.Fatalf("bins %+v", c.ByOffered)
	}
	bin := c.ByOffered[0]
	if bin.FromRPS != 100 || bin.ToRPS != 105 {
		t.Errorf("bin edges %v-%v, want 100-105 (width 5 for 100/25)", bin.FromRPS, bin.ToRPS)
	}
	if x := bin.A; x == nil || x.Seconds != 4 || x.OfferedRPS != 100 || x.GoodputRPS != 92.5 || x.ErrorPct != 7.5 || x.MaxP99Ms != 30 {
		t.Errorf("bin A %+v, want 4 s, offered 100, goodput 92.5, error 7.5 %%, max p99 30", x)
	}
	if x := bin.B; x == nil || x.GoodputRPS != 100 || x.ErrorPct != 0 || x.MaxP99Ms != 4 {
		t.Errorf("bin B %+v", x)
	}
	if d := c.SLO.LastOKOfferedRPS; d == nil || d.Delta != -50 || *d.DeltaPct != -16.7 {
		t.Errorf("last ok delta %+v, want B - A = -50", d)
	}
	// A crossing without its details (a hand-made report) is not followed.
	a.SLO.Crossed, b.SLO.Crossed = true, true
	if c := Compare(a, b); c.SLO.CrossingOfferedRPS != nil {
		t.Errorf("crossing delta from missing fields: %+v", c.SLO.CrossingOfferedRPS)
	}
	var buf bytes.Buffer
	if err := WriteHTML(&buf, a, b, time.Now()); err != nil || !strings.Contains(buf.String(), "not crossed") {
		t.Errorf("render with a crossing without details: %v", err)
	}
	// At most MaxBins+1 bins.
	var off, ones []float64
	for i := 1; i <= 250; i++ {
		off, ones = append(off, float64(i)), append(ones, 1)
	}
	if n := len(Compare(handRun("x", off, off, ones, ones, 0), handRun("y", off, off, ones, ones, 0)).ByOffered); n != MaxBins+1 {
		t.Errorf("%d bins for 1..250 req/s, want %d", n, MaxBins+1)
	}
}

func TestHTMLReportDeltaCells(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteHTML(&buf, recordedRamp(t), slower(recordedRamp(t), 250), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<td>-10 (-9.8%)</td>", "<td>&#43;10004.1 (&#43;100.0%)</td>", "<td>-94 (-24.9%)</td>"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("report lacks %q", want)
		}
	}
}

func TestHTMLReportPolicy(t *testing.T) {
	sum := sha256.Sum256([]byte(reportCSS))
	hash := "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
	want := "default-src 'none'; style-src '" + hash + "'; img-src 'none'; base-uri 'none'; form-action 'none'"
	if metaCSP != want {
		t.Errorf("meta policy %q, want %q", metaCSP, want)
	}
	if ReportCSP != want+"; frame-ancestors 'none'" {
		t.Errorf("header policy %q", ReportCSP)
	}
}

func TestHTMLReportSLOLines(t *testing.T) {
	a := recordedRamp(t)
	b := slower(a, 250)
	render := func() string {
		var buf bytes.Buffer
		if err := WriteHTML(&buf, a, b, time.Now()); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if doc := render(); len(regexp.MustCompile(`<path class="ref " d="M[0-9.]+ [0-9.]+H`).FindAllString(doc, -1)) != 1 || strings.Contains(doc, `class="ref a"`) {
		t.Error("one shared SLO line expected")
	}
	b.SLO.LatencyMs = 100
	doc := render()
	if !strings.Contains(doc, `class="ref a"`) || !strings.Contains(doc, `class="ref b"`) || !strings.Contains(doc, "B SLO p99 100 ms") {
		t.Error("one SLO line per run expected when the objectives differ")
	}
}

func TestHTMLReportIsBounded(t *testing.T) {
	// An hour-long run, the longest the limits allow, compared with itself.
	n := int(MaxDurationCeiling / time.Second)
	rep := &Report{ID: "long", Status: StatusCompleted, Scenario: Scenario{Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: Duration(MaxDurationCeiling)}}}}
	for i := range n {
		rep.Series = append(rep.Series, Point{T: i, Offered: 100, GoodputRPS: 100, Responses: 100, Latency: Percentiles{P99: float64(10 + i%7)}})
	}
	var buf bytes.Buffer
	if err := WriteHTML(&buf, rep, rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	doc := buf.String()
	if buf.Len() > 600<<10 {
		t.Errorf("%d bytes", buf.Len())
	}
	if rows := strings.Count(doc, "<tr><td>"); rows > maxTableRows+40 {
		t.Errorf("%d table rows", rows)
	}
	if dots := strings.Count(doc, "<circle"); dots > 2*maxDots {
		t.Errorf("%d dots", dots)
	}
	for _, m := range regexp.MustCompile(`points="([^"]*)"`).FindAllStringSubmatch(doc, -1) {
		if k := len(strings.Fields(m[1])); k > maxChartPoints {
			t.Errorf("a line with %d points", k)
		}
	}
	if !strings.Contains(doc, "one second in 6 of 3600") {
		t.Error("the table does not say it is downsampled")
	}
	// The p99 line keeps the worst of each merged run of seconds.
	if got := downsample([][2]float64{{0, 1}, {1, 9}, {2, 3}, {3, 4}}, 2, maxOf); len(got) != 2 || got[0] != [2]float64{0, 9} || got[1] != [2]float64{2, 4} {
		t.Errorf("downsample %v", got)
	}
}

func TestManagerRefusesRunsLongerThanTheCeiling(t *testing.T) {
	if _, err := NewManager(Options{Self: "127.0.0.1:1", Limits: Limits{MaxDuration: 2 * time.Hour}}); err == nil {
		t.Fatal("a 2 h maximum run duration was accepted")
	}
}

func TestLatencyChartKeepsSpikesWhenDownsampled(t *testing.T) {
	// One second at 10 s among an hour at 10 ms: merged into a run of
	// seconds, the spike must still reach the top of the latency chart.
	rep := &Report{ID: "spike", Scenario: Scenario{Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: Duration(MaxDurationCeiling)}}}}
	for i := range int(MaxDurationCeiling / time.Second) {
		p99 := 10.0
		if i == 1801 {
			p99 = 10000
		}
		rep.Series = append(rep.Series, Point{T: i, Offered: 100, GoodputRPS: 100, Responses: 100, Latency: Percentiles{P99: p99}})
	}
	lat := charts([]*Report{rep}, []string{"Run"}, []string{"a"}, []*BreakingPoint{DetectBreakingPoint(rep)})[1]
	top := math.Inf(1)
	for _, l := range lat.Lines {
		for _, xy := range strings.Fields(l.Points) {
			y, _ := strconv.ParseFloat(xy[strings.IndexByte(xy, ',')+1:], 64)
			top = min(top, y)
		}
	}
	if top != plotYTop {
		t.Errorf("highest point of the p99 line at y=%v, want the top of the plot (%v)", top, plotYTop)
	}
}
