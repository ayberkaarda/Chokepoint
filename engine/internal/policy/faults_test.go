package policy

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ayberkaarda/chokepoint/engine/internal/breaker"
	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/faults"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

func faultRoute(prefix, up string, br *config.Breaker, fs ...config.Fault) config.Route {
	r := route(prefix, up, nil, br)
	r.Faults = fs
	return r
}

// faultCount sums chokepoint_faults_injected_total for route /f and type typ.
func faultCount(t *testing.T, reader *sdkmetric.ManualReader, typ string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name != telemetry.FaultsInjectedMetric {
				continue
			}
			for _, dp := range md.Data.(metricdata.Sum[int64]).DataPoints {
				r, _ := dp.Attributes.Value("route")
				k, _ := dp.Attributes.Value("type")
				if r.AsString() == "/f" && k.AsString() == typ {
					sum += dp.Value
				}
			}
		}
	}
	return sum
}

func seededRand(seed uint64) faults.Rand {
	var mu sync.Mutex
	r := rand.New(rand.NewPCG(seed, seed))
	return func() float64 {
		mu.Lock()
		defer mu.Unlock()
		return r.Float64()
	}
}

func TestStatusFaultAnswersWithoutUpstream(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		faultRoute("/f", up.URL, nil, config.Fault{Type: config.FaultStatus, Code: 503, Probability: 1}),
		route("/", up.URL, nil, nil),
	}}, Options{})
	for i := 0; i < 3; i++ {
		rec := f.get("/f")
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(faults.Header) != "status" {
			t.Fatalf("request %d: %d %v", i, rec.Code, rec.Header())
		}
	}
	if up.hits.Load() != 0 {
		t.Errorf("upstream hits = %d, want 0", up.hits.Load())
	}
	if n := faultCount(t, f.reader, "status"); n != 3 {
		t.Errorf("%s{/f,status} = %d, want 3", telemetry.FaultsInjectedMetric, n)
	}
	if rec := f.get("/other"); rec.Code != 200 || rec.Header().Get(faults.Header) != "" {
		t.Errorf("route without faults: %d %v", rec.Code, rec.Header())
	}
}

func TestDelayFaultForwardsLate(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		faultRoute("/f", up.URL, nil, config.Fault{Type: config.FaultDelay, Ms: 50, Probability: 1}),
	}}, Options{})
	start := time.Now()
	rec := f.get("/f")
	if el := time.Since(start); el < 50*time.Millisecond {
		t.Errorf("answered after %v, want at least 50ms", el)
	}
	if rec.Code != 200 || rec.Header().Get(faults.Header) != "delay" || up.hits.Load() != 1 {
		t.Errorf("got %d %v, hits %d", rec.Code, rec.Header(), up.hits.Load())
	}
	if n := faultCount(t, f.reader, "delay"); n != 1 {
		t.Errorf("delay metric = %d", n)
	}
}

// With a seeded source the share of injected answers matches the
// probability, and two runs with the same seed decide identically.
func TestFaultProbabilityIsSeeded(t *testing.T) {
	up := newUpstream(t)
	run := func() []int {
		f := newFixture(t, &config.Config{Routes: []config.Route{
			faultRoute("/f", up.URL, nil, config.Fault{Type: config.FaultStatus, Code: 500, Probability: 0.3}),
		}}, Options{Rand: seededRand(99)})
		codes := make([]int, 2000)
		for i := range codes {
			codes[i] = f.get("/f").Code
		}
		return codes
	}
	a, b := run(), run()
	injected := 0
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("request %d: %d vs %d with the same seed", i, a[i], b[i])
		}
		if a[i] == 500 {
			injected++
		}
	}
	// 0.3 ± 5σ (σ ≈ 20.5 over 2000 draws).
	if injected < 500 || injected > 700 {
		t.Errorf("injected %d of 2000, want about 600", injected)
	}
}

// Injected 5xx answers count as breaker failures; once the breaker is open
// the faults no longer run, and the upstream is spared.
func TestInjected5xxOpensBreaker(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		faultRoute("/f", up.URL, &config.Breaker{ErrorRate: 0.5, MinRequests: 4, OpenFor: 10 * time.Second},
			config.Fault{Type: config.FaultStatus, Code: 503, Probability: 1}),
	}}, Options{})
	for i := 0; i < 4; i++ {
		if rec := f.get("/f"); rec.Header().Get(faults.Header) != "status" {
			t.Fatalf("request %d not injected: %d", i, rec.Code)
		}
	}
	rec := f.get("/f")
	if rec.Code != 503 || rec.Header().Get(faults.Header) != "" || rec.Header().Get(HeaderRetryAfter) == "" {
		t.Fatalf("after 4 injected 503s: %d %v, want the breaker's 503", rec.Code, rec.Header())
	}
	if n := faultCount(t, f.reader, "status"); n != 4 {
		t.Errorf("status faults = %d, want 4 (none while open)", n)
	}
	// Injected 4xx answers do not open it.
	f2 := newFixture(t, &config.Config{Routes: []config.Route{
		faultRoute("/g", up.URL, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second},
			config.Fault{Type: config.FaultStatus, Code: 418, Probability: 1}),
	}}, Options{})
	for i := 0; i < 6; i++ {
		if rec := f2.get("/g"); rec.Code != 418 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
}

func TestReloadSwitchesFaults(t *testing.T) {
	up := newUpstream(t)
	br := &config.Breaker{ErrorRate: 0.9, MinRequests: 100, OpenFor: time.Second}
	cfg := func(v int, fs ...config.Fault) *config.Config {
		return &config.Config{Version: v, Routes: []config.Route{faultRoute("/f", up.URL, br, fs...)}}
	}
	status := config.Fault{Type: config.FaultStatus, Code: 502, Probability: 1}
	f := newFixture(t, cfg(1), Options{})
	if rec := f.get("/f"); rec.Code != 200 {
		t.Fatalf("v1: %d", rec.Code)
	}
	before := stateOf(t, f.proxy, "/f").Breaker()
	f.proxy.SetConfig(cfg(2, status))
	if rec := f.get("/f"); rec.Code != 502 || rec.Header().Get(faults.Header) != "status" {
		t.Fatalf("v2 (fault on): %d %v", rec.Code, rec.Header())
	}
	if stateOf(t, f.proxy, "/f").Breaker() != before {
		t.Error("changing faults replaced the unchanged breaker")
	}
	f.proxy.SetConfig(cfg(3))
	if rec := f.get("/f"); rec.Code != 200 || rec.Header().Get(faults.Header) != "" {
		t.Fatalf("v3 (fault off): %d %v", rec.Code, rec.Header())
	}
	// Faults alone are enough to give a route policy state.
	f.proxy.SetConfig(&config.Config{Version: 4, Routes: []config.Route{faultRoute("/f", up.URL, nil, status)}})
	if st := stateOf(t, f.proxy, "/f"); st == nil || st.Faults() == nil || st.Breaker() != nil {
		t.Fatalf("faults-only route state = %+v", st)
	}
	if rec := f.get("/f"); rec.Code != 502 {
		t.Fatalf("v4: %d", rec.Code)
	}
}

type recorder struct {
	mu    sync.Mutex
	codes []int
}

func (r *recorder) Record(_ string, status int, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.codes = append(r.codes, status)
}

func (r *recorder) all() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.codes...)
}

type sink struct {
	mu      sync.Mutex
	entries []capture.Entry
}

func (s *sink) Add(e capture.Entry) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
	return ""
}

func (s *sink) all() []capture.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]capture.Entry(nil), s.entries...)
}

// liveProxy serves cfg on a real listener with the policy stages, a stats
// recorder and a capture sink.
func liveProxy(t *testing.T, cfg *config.Config) (*httptest.Server, *recorder, *sink, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := telemetry.NewPolicyMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	pol := New(Options{Metrics: m})
	stages := pol.Stages()
	cs := &sink{}
	stages.Capture = proxy.Capture(cs, 1024)
	rec := &recorder{}
	p := proxy.New(cfg, proxy.Options{Stages: stages, Policies: pol, Stats: rec})
	srv := httptest.NewServer(p)
	t.Cleanup(func() {
		srv.Close()
		p.CloseIdleConnections()
	})
	return srv, rec, cs, reader
}

// A drop closes the client's connection without an answer; it is recorded
// as 444 by the statistics and the capture, counted by the metric, and is
// a breaker failure.
func TestDropFaultFromClient(t *testing.T) {
	up := newUpstream(t)
	srv, stats, cs, reader := liveProxy(t, &config.Config{Routes: []config.Route{
		faultRoute("/f", up.URL, &config.Breaker{ErrorRate: 0.5, MinRequests: 3, OpenFor: time.Minute},
			config.Fault{Type: config.FaultDrop, Probability: 1}),
	}})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	for i := 0; i < 3; i++ {
		resp, err := client.Get(srv.URL + "/f")
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("request %d: got %d, want a dropped connection", i, resp.StatusCode)
		}
	}
	// The breaker opened after three drops.
	resp, err := client.Get(srv.URL + "/f")
	if err != nil {
		t.Fatalf("after drops: %v, want the breaker's 503", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("after drops: %d, want 503", resp.StatusCode)
	}
	if up.hits.Load() != 0 {
		t.Errorf("upstream hits = %d", up.hits.Load())
	}
	if n := faultCount(t, reader, "drop"); n != 3 {
		t.Errorf("drop metric = %d, want 3", n)
	}
	// observe finishes after the client saw the close; wait for it.
	deadline := time.Now().Add(5 * time.Second)
	for len(stats.all()) < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	drops := 0
	for _, c := range stats.all() {
		if c == proxy.StatusDropped {
			drops++
		}
	}
	if drops != 3 {
		t.Errorf("stats codes = %v, want three %d", stats.all(), proxy.StatusDropped)
	}
	captured := 0
	for _, e := range cs.all() {
		if e.Status == proxy.StatusDropped && e.Route == "/f" {
			captured++
		}
	}
	if captured != 3 {
		t.Errorf("captured %d drops, want 3", captured)
	}
}

func TestInjectedAnswerIsCaptured(t *testing.T) {
	up := newUpstream(t)
	srv, stats, cs, _ := liveProxy(t, &config.Config{Routes: []config.Route{
		faultRoute("/f", up.URL, nil,
			config.Fault{Type: config.FaultDelay, Ms: 20, Probability: 1},
			config.Fault{Type: config.FaultStatus, Code: 503, Body: "nope", Probability: 1}),
	}})
	resp, err := http.Get(srv.URL + "/f")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || string(body) != "nope" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if got := resp.Header.Values(faults.Header); len(got) != 2 || got[0] != "delay" || got[1] != "status" {
		t.Errorf("%s = %v", faults.Header, got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for (len(cs.all()) == 0 || len(stats.all()) == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	es := cs.all()
	if len(es) != 1 {
		t.Fatalf("captured %d entries", len(es))
	}
	e := es[0]
	if e.Status != 503 || string(e.RespBody) != "nope" || e.RespHeader.Get(faults.Header) == "" || e.Duration < 20*time.Millisecond {
		t.Errorf("entry: status %d body %q header %v duration %v", e.Status, e.RespBody, e.RespHeader, e.Duration)
	}
	if c := stats.all(); len(c) != 1 || c[0] != 503 {
		t.Errorf("stats codes = %v", c)
	}
}

// A client that leaves during an injected delay is recorded as 499, is not
// a breaker failure, and leaves no handler behind (goleak in TestMain).
func TestDelayFaultClientCancel(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		faultRoute("/f", up.URL, &config.Breaker{ErrorRate: 0.5, MinRequests: 1, OpenFor: time.Minute},
			config.Fault{Type: config.FaultDelay, Ms: 60_000, Probability: 1}),
	}}, Options{})
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		start := time.Now()
		f.proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/f", nil).WithContext(ctx))
		cancel()
		if el := time.Since(start); el > 5*time.Second {
			t.Fatalf("handler returned after %v", el)
		}
	}
	if up.hits.Load() != 0 {
		t.Errorf("upstream hits = %d", up.hits.Load())
	}
	if s := stateOf(t, f.proxy, "/f").Breaker().State(); s != breaker.Closed {
		t.Errorf("breaker %v after cancelled delays, want closed", s)
	}
}
