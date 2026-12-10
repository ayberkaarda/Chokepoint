package admin

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
)

// finishedRun starts a scenario and waits for its final report.
func finishedRun(t *testing.T, f *fixture, scenario string, header map[string]string) string {
	t.Helper()
	resp, body := f.do(t, call{method: http.MethodPost, path: "/loadgen/runs", body: scenario, header: header})
	expect(t, resp, body, http.StatusCreated)
	id := decode[loadgen.Report](t, body).ID
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/runs/" + id, header: header})
		expect(t, resp, body, http.StatusOK)
		if decode[loadgen.Report](t, body).Status != loadgen.StatusRunning {
			return id
		}
	}
	t.Fatalf("run %s did not end", id)
	return ""
}

func TestCompareRunsAndHTMLReports(t *testing.T) {
	f, _ := loadgenFixture(t, Options{Token: "tok"})
	auth := map[string]string{"Authorization": "Bearer tok", "Content-Type": "application/json"}
	a := finishedRun(t, f, `{"name":"before <script>alert(1)</script>","path":"/orders","headers":{"X-Note":"\"><img src=x onerror=alert(2)>"},
	  "stages":[{"model":"open","rate":20,"duration":"1s"}],"slo":{"latency_ms":250}}`, auth)
	b := finishedRun(t, f, `{"name":"after","path":"/orders","stages":[{"model":"open","rate":40,"duration":"1s"}],"slo":{"latency_ms":250}}`, auth)

	resp, body := f.do(t, call{method: http.MethodGet, path: "/loadgen/compare?a=" + a + "&b=" + b, header: auth})
	expect(t, resp, body, http.StatusOK)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("compare JSON Cache-Control %q", resp.Header.Get("Cache-Control"))
	}
	c := decode[loadgen.Comparison](t, body)
	if c.A.ID != a || c.B.ID != b || c.Overall.OfferedRPS.A != 20 || c.Overall.OfferedRPS.B != 40 || c.Overall.OfferedRPS.Delta != 20 {
		t.Errorf("comparison %s", body)
	}
	if len(c.Stages) != 1 || len(c.Series) == 0 || c.SLO.A == nil || c.BreakingPoint.A == nil || c.BreakingPoint.A.Detected {
		t.Errorf("comparison %s", body)
	}

	for _, path := range []string{"/loadgen/compare.html?a=" + a + "&b=" + b, "/loadgen/runs/" + a + "/report.html"} {
		resp, body = f.do(t, call{method: http.MethodGet, path: path, header: auth})
		expect(t, resp, body, http.StatusOK)
		h := resp.Header
		if h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("Content-Security-Policy") != loadgen.ReportCSP || h.Get("Cache-Control") != "no-store" ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" || h.Get("Content-Disposition") != "" {
			t.Errorf("%s: headers %v", path, h)
		}
		doc := strings.ToLower(string(body))
		if strings.Contains(doc, "<script") || strings.Contains(doc, "<img") || !strings.Contains(doc, "&lt;script&gt;alert(1)") {
			t.Errorf("%s: user strings not escaped", path)
		}
	}
	resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/runs/" + a + "/report.html?download=1", header: auth})
	expect(t, resp, body, http.StatusOK)
	if got := resp.Header.Get("Content-Disposition"); got != `attachment; filename="chokepoint-run-`+a+`.html"` {
		t.Errorf("Content-Disposition %q", got)
	}

	for _, c := range []struct {
		path   string
		code   int
		detail string
	}{
		{"/loadgen/compare?a=" + a, http.StatusBadRequest, "two runs"},
		{"/loadgen/compare.html?b=" + b, http.StatusBadRequest, "two runs"},
		{"/loadgen/compare?a=" + a + "&b=nope", http.StatusNotFound, "b: no run nope in memory"},
		{"/loadgen/compare.html?a=nope&b=" + b, http.StatusNotFound, "a: no run nope"},
		{"/loadgen/runs/nope/report.html", http.StatusNotFound, "no such load run"},
	} {
		resp, body = f.do(t, call{method: http.MethodGet, path: c.path, header: auth})
		if resp.StatusCode != c.code || !strings.Contains(string(body), c.detail) || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			t.Errorf("%s: %d %s, want %d with %q", c.path, resp.StatusCode, body, c.code, c.detail)
		}
	}
	// The token applies to the reports like to every endpoint.
	resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/compare.html?a=" + a + "&b=" + b})
	expect(t, resp, body, http.StatusUnauthorized)
}
