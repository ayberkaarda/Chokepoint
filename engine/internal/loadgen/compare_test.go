package loadgen

import (
	"bytes"
	"encoding/json"
	"html"
	"os"
	"regexp"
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
