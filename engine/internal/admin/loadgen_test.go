package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
)

// loadgenFixture is an admin API with a load generator whose data plane is a
// test server counting its requests.
func loadgenFixture(t *testing.T, opts Options) (*fixture, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	dp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(dp.Close)
	m, err := loadgen.NewManager(loadgen.Options{Self: strings.TrimPrefix(dp.URL, "http://")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	opts.Loadgen = m
	return newFixture(t, opts), &hits
}

const shortScenario = `{"name":"smoke","path":"/orders","headers":{"X-Api-Key":"secret-key"},
  "stages":[{"model":"open","rate":20,"duration":"1s"}],"slo":{"latency_ms":250}}`

func TestLoadgenRunLifecycle(t *testing.T) {
	f, hits := loadgenFixture(t, Options{Token: "tok"})
	auth := map[string]string{"Authorization": "Bearer tok", "Content-Type": "application/json"}

	resp, body := f.do(t, call{method: http.MethodPost, path: "/loadgen/runs", body: shortScenario, header: auth})
	expect(t, resp, body, http.StatusCreated)
	started := decode[loadgen.Report](t, body)
	if started.ID == "" || started.Status != loadgen.StatusRunning || resp.Header.Get("Location") != "/loadgen/runs/"+started.ID {
		t.Fatalf("start answer %s (Location %q)", body, resp.Header.Get("Location"))
	}
	if strings.Contains(string(body), "secret-key") {
		t.Errorf("credential header echoed: %s", body)
	}

	// One run at a time.
	resp, body = f.do(t, call{method: http.MethodPost, path: "/loadgen/runs", body: shortScenario, header: auth})
	expect(t, resp, body, http.StatusConflict)
	if !strings.Contains(string(body), started.ID) {
		t.Errorf("conflict should name the running run: %s", body)
	}

	var rep loadgen.Report
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/runs/" + started.ID, header: auth})
		expect(t, resp, body, http.StatusOK)
		if rep = decode[loadgen.Report](t, body); rep.Status != loadgen.StatusRunning {
			break
		}
	}
	if rep.Status != loadgen.StatusCompleted || rep.Summary.Sent != 20 || rep.Summary.Codes["2xx"] != 20 || hits.Load() != 20 {
		t.Fatalf("final report %s, hits %d", body, hits.Load())
	}
	if rep.SLO == nil || rep.SLO.Crossed || len(rep.Series) == 0 {
		t.Errorf("slo %+v series %d", rep.SLO, len(rep.Series))
	}

	resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/runs", header: auth})
	expect(t, resp, body, http.StatusOK)
	list := decode[struct {
		Runs []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Path   string `json:"path"`
		} `json:"runs"`
		Limits map[string]float64 `json:"limits"`
	}](t, body)
	if len(list.Runs) != 1 || list.Runs[0].ID != started.ID || list.Runs[0].Path != "/orders" || list.Limits["max_rps"] != loadgen.DefaultMaxRPS {
		t.Errorf("list %s", body)
	}

	resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/runs/nope", header: auth})
	expect(t, resp, body, http.StatusNotFound)
	resp, body = f.do(t, call{method: http.MethodGet, path: "/loadgen/runs"})
	expect(t, resp, body, http.StatusUnauthorized)
}

func TestLoadgenStop(t *testing.T) {
	f, _ := loadgenFixture(t, Options{})
	resp, body := f.do(t, call{method: http.MethodPost, path: "/loadgen/runs",
		body: `{"path":"/","stages":[{"model":"closed","concurrency":2,"duration":"1m"}]}`})
	expect(t, resp, body, http.StatusCreated)
	id := decode[loadgen.Report](t, body).ID
	time.Sleep(200 * time.Millisecond)
	resp, body = f.do(t, call{method: http.MethodPost, path: "/loadgen/runs/" + id + "/stop"})
	expect(t, resp, body, http.StatusOK)
	if rep := decode[loadgen.Report](t, body); rep.Status != loadgen.StatusStopped || rep.Ended == nil {
		t.Errorf("stop answer %s", body)
	}
	resp, body = f.do(t, call{method: http.MethodPost, path: "/loadgen/runs/nope/stop"})
	expect(t, resp, body, http.StatusNotFound)
}

func TestLoadgenRefusals(t *testing.T) {
	f, hits := loadgenFixture(t, Options{})
	cases := []struct {
		name   string
		body   string
		header map[string]string
		code   int
		detail string
	}{
		{"bad JSON", `{"path":`, nil, http.StatusBadRequest, ""},
		{"unknown field", `{"path":"/","url":"http://evil.test","stages":[]}`, nil, http.StatusBadRequest, "unknown field"},
		{"trailing data", `{"path":"/","stages":[{"model":"open","rate":1,"duration":"1s"}]} {}`, nil, http.StatusBadRequest, "trailing"},
		{"form body", `path=/`, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType, ""},
		{"absolute URL", `{"path":"http://evil.test/","stages":[{"model":"open","rate":1,"duration":"1s"}]}`, nil, http.StatusUnprocessableEntity, "single /"},
		{"foreign target", `{"target":"http://169.254.169.254","path":"/","stages":[{"model":"open","rate":1,"duration":"1s"}]}`, nil, http.StatusUnprocessableEntity, "not allowed"},
		{"over the rate cap", `{"path":"/","stages":[{"model":"open","rate":1e9,"duration":"1s"}]}`, nil, http.StatusUnprocessableEntity, "rates must be"},
		{"too long", `{"path":"/","stages":[{"model":"open","rate":1,"duration":"1h"}]}`, nil, http.StatusUnprocessableEntity, "duration must be from 1s"},
		{"foreign origin", shortScenario, map[string]string{"Origin": "http://evil.test"}, http.StatusForbidden, ""},
		{"too large", `{"name":"` + strings.Repeat("x", DefaultMaxScenario) + `"}`, nil, http.StatusRequestEntityTooLarge, ""},
	}
	for _, c := range cases {
		resp, body := f.do(t, call{method: http.MethodPost, path: "/loadgen/runs", body: c.body, header: c.header})
		if resp.StatusCode != c.code || !strings.Contains(string(body), c.detail) {
			t.Errorf("%s: %d %s, want %d with %q", c.name, resp.StatusCode, body, c.code, c.detail)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("refused scenarios sent %d requests", hits.Load())
	}

	off := newFixture(t, Options{})
	resp, body := off.do(t, call{method: http.MethodGet, path: "/loadgen/runs"})
	expect(t, resp, body, http.StatusNotFound)
}

func TestWebSocketFrameCarriesRunProgress(t *testing.T) {
	f, _ := loadgenFixture(t, Options{Interval: 100 * time.Millisecond})
	resp, body := f.do(t, call{method: http.MethodPost, path: "/loadgen/runs",
		body: `{"name":"ws","path":"/","stages":[{"model":"open","rate":50,"duration":"3s"}]}`})
	expect(t, resp, body, http.StatusCreated)
	id := decode[loadgen.Report](t, body).ID

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := dialWS(t, ctx, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	for {
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("no frame with run progress: %v", err)
		}
		var fr struct {
			Runs []loadgen.Progress `json:"runs"`
		}
		if err := json.Unmarshal(msg, &fr); err != nil {
			t.Fatal(err)
		}
		if len(fr.Runs) == 1 && fr.Runs[0].ID == id && fr.Runs[0].Status == loadgen.StatusRunning && fr.Runs[0].Sent > 0 && fr.Runs[0].OfferedRPS > 0 {
			return
		}
	}
}
