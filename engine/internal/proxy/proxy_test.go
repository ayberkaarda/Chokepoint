package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/goleak"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type seen struct {
	path, host, xff, conn, custom string
	body                          string
}

func newUpstream(t *testing.T, name string, got chan<- seen) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{
			path: r.URL.Path, host: r.Header.Get("X-Forwarded-Host"), xff: r.Header.Get("X-Forwarded-For"),
			conn: r.Header.Get("X-Hop"), custom: r.Header.Get("X-Custom"), body: string(b),
		}
		w.Header().Set("X-Upstream", name)
		w.Header().Set("Connection", "X-Secret")
		w.Header().Set("X-Secret", "leak")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, name)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestForwardsByRoute(t *testing.T) {
	got := make(chan seen, 4)
	orders := newUpstream(t, "orders", got)
	other := newUpstream(t, "other", got)

	cfg := &config.Config{
		Upstreams: map[string]config.Upstream{"orders": {URL: orders.URL}},
		Routes: []config.Route{
			{Match: config.Match{PathPrefix: "/orders", Method: []string{"POST"}}, Upstream: "orders"},
		},
	}
	fallback, _ := url.Parse(other.URL)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	metrics, err := telemetry.NewRequestMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}

	p := New(cfg, Options{Fallback: fallback, Metrics: metrics})
	defer p.CloseIdleConnections()
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	client := front.Client()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/orders/1?x=y", strings.NewReader("payload"))
	req.Header.Set("Connection", "X-Hop")
	req.Header.Set("X-Hop", "drop-me")
	req.Header.Set("X-Custom", "keep")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusCreated || string(body) != "orders" {
		t.Fatalf("got %d %q, want 201 orders", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Secret") != "" {
		t.Error("hop-by-hop response header leaked")
	}
	s := <-got
	if s.path != "/orders/1" || s.body != "payload" || s.custom != "keep" {
		t.Errorf("upstream saw %+v", s)
	}
	if s.conn != "" {
		t.Error("hop-by-hop request header forwarded")
	}
	if s.xff == "" || s.host == "" {
		t.Errorf("missing X-Forwarded-* headers: %+v", s)
	}

	// GET does not match the POST-only route and goes to the fallback.
	resp, err = client.Get(front.URL + "/orders")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "other" {
		t.Errorf("fallback body = %q", body)
	}
	<-got
	client.CloseIdleConnections()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if sum, ok := md.Data.(metricdata.Sum[int64]); ok && md.Name == telemetry.RequestsMetric {
				for _, dp := range sum.DataPoints {
					v, _ := dp.Attributes.Value("route")
					routes[v.AsString()] = true
				}
			}
		}
	}
	if !routes["/orders"] || !routes[UnmatchedRoute] {
		t.Errorf("route labels recorded = %v", routes)
	}
}

func TestNoRouteNoFallback(t *testing.T) {
	p := New(&config.Config{}, Options{})
	defer p.CloseIdleConnections()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestUpstreamDown(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	target, _ := url.Parse(dead.URL)
	dead.Close()

	p := New(&config.Config{}, Options{Fallback: target})
	defer p.CloseIdleConnections()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

func TestSetConfigSwaps(t *testing.T) {
	p := New(&config.Config{Version: 1}, Options{})
	p.SetConfig(&config.Config{Version: 2})
	if p.Config().Version != 2 {
		t.Errorf("version = %d", p.Config().Version)
	}
}

func TestJoinPath(t *testing.T) {
	cases := map[[2]string]string{
		{"", "/a"}:      "/a",
		{"/", "/a"}:     "/a",
		{"/api", "/a"}:  "/api/a",
		{"/api/", "/a"}: "/api/a",
		{"/api", "a"}:   "/api/a",
	}
	for in, want := range cases {
		if got := joinPath(in[0], in[1]); got != want {
			t.Errorf("joinPath(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

type recorded struct {
	route string
	code  int
}

type fakeRecorder struct {
	mu  sync.Mutex
	got []recorded
}

func (f *fakeRecorder) Record(route string, status int, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d < 0 {
		route += " (negative duration)"
	}
	f.got = append(f.got, recorded{route, status})
}

func TestStatsRecorderSeesEveryRequest(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer up.Close()
	rec := &fakeRecorder{}
	p := New(&config.Config{Routes: []config.Route{{Match: config.Match{PathPrefix: "/a"}, Upstream: up.URL}}},
		Options{Stats: rec})
	defer p.CloseIdleConnections()
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for _, path := range []string{"/a/1", "/b"} {
		resp, err := front.Client().Get(front.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := []recorded{{"/a", http.StatusAccepted}, {UnmatchedRoute, http.StatusNotFound}}
	if len(rec.got) != 2 || rec.got[0] != want[0] || rec.got[1] != want[1] {
		t.Errorf("recorded %v, want %v", rec.got, want)
	}
}
