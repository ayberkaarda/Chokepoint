package policy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/goleak"

	"github.com/ayberkaarda/chokepoint/engine/internal/breaker"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// upstream answers with the status in its status field and counts hits.
type upstream struct {
	*httptest.Server
	hits   atomic.Int64
	status atomic.Int64
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{}
	u.status.Store(http.StatusOK)
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		u.hits.Add(1)
		w.WriteHeader(int(u.status.Load()))
	}))
	t.Cleanup(u.Close)
	return u
}

type fixture struct {
	proxy  *proxy.Proxy
	reader *sdkmetric.ManualReader
	clock  *clock
}

// newFixture builds a proxy with the policy stages; faults, when given, is
// plugged into the Faults slot (after the breaker).
func newFixture(t *testing.T, cfg *config.Config, opts Options, faults ...proxy.Middleware) *fixture {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := telemetry.NewPolicyMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	opts.Metrics = m
	if opts.Clock == nil {
		opts.Clock = clk.Now
	}
	opts.BreakerOptions = append(opts.BreakerOptions, breaker.WithClock(clk.Now))
	pol := New(opts)
	stages := pol.Stages()
	if len(faults) > 0 {
		stages.Faults = faults[0]
	}
	p := proxy.New(cfg, proxy.Options{Stages: stages, Policies: pol})
	t.Cleanup(p.CloseIdleConnections)
	return &fixture{proxy: p, reader: reader, clock: clk}
}

func (f *fixture) get(path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	f.proxy.ServeHTTP(rec, req)
	return rec
}

func route(prefix, up string, rl *config.RateLimit, br *config.Breaker) config.Route {
	return config.Route{Match: config.Match{PathPrefix: prefix}, Upstream: up, RateLimit: rl, Breaker: br}
}

// metricValue sums the data points of an int64 counter or gauge named name
// whose route attribute equals routeName ("" matches any).
func (f *fixture) metricValue(t *testing.T, name, routeName string) (int64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := f.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var sum int64
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name != name {
				continue
			}
			var dps []metricdata.DataPoint[int64]
			switch d := md.Data.(type) {
			case metricdata.Sum[int64]:
				dps = d.DataPoints
			case metricdata.Gauge[int64]:
				dps = d.DataPoints
			}
			for _, dp := range dps {
				if v, ok := dp.Attributes.Value("route"); routeName == "" || (ok && v.AsString() == routeName) {
					sum += dp.Value
					found = true
				}
			}
		}
	}
	return sum, found
}

func TestTokenBucketRouteRejectsWith429(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/limited", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 2, Window: time.Minute}, nil),
		route("/", up.URL, nil, nil),
	}}, Options{})

	for i := 0; i < 2; i++ {
		rec := f.get("/limited")
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
		if got := rec.Header().Get(HeaderLimit); got != "2" {
			t.Errorf("limit header = %q", got)
		}
		if got := rec.Header().Get(HeaderRemaining); got != strconv.Itoa(1-i) {
			t.Errorf("remaining header = %q, want %d", got, 1-i)
		}
	}
	rec := f.get("/limited")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request: %d, want 429", rec.Code)
	}
	if got := rec.Header().Get(HeaderRetryAfter); got != "30" {
		t.Errorf("Retry-After = %q, want 30 (one token per 30s)", got)
	}
	if got := rec.Header().Get(HeaderRemaining); got != "0" {
		t.Errorf("remaining = %q", got)
	}
	if got := rec.Header().Get(HeaderReset); got != "60" {
		t.Errorf("reset = %q, want 60", got)
	}
	if up.hits.Load() != 2 {
		t.Errorf("upstream hits = %d, want 2 (rejected requests must not be forwarded)", up.hits.Load())
	}
	if n, _ := f.metricValue(t, telemetry.RateLimitRejectedMetric, "/limited"); n != 1 {
		t.Errorf("rejected metric = %d, want 1", n)
	}
	// Other routes are not limited.
	if rec := f.get("/other"); rec.Code != http.StatusOK || rec.Header().Get(HeaderLimit) != "" {
		t.Errorf("unlimited route: %d %v", rec.Code, rec.Header())
	}
	// Refill.
	f.clock.Advance(30 * time.Second)
	if rec := f.get("/limited"); rec.Code != http.StatusOK {
		t.Fatalf("after refill: %d", rec.Code)
	}
}

func TestKeySelectors(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/h", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 1, Window: time.Minute, Key: "header:x-api-key"}, nil),
		route("/ip", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 1, Window: time.Minute, Key: "ip"}, nil),
	}}, Options{})

	if f.get("/h", "X-Api-Key", "a").Code != 200 || f.get("/h", "X-Api-Key", "b").Code != 200 {
		t.Fatal("distinct header keys must have their own bucket")
	}
	if f.get("/h", "X-Api-Key", "a").Code != 429 {
		t.Fatal("same header key must share a bucket")
	}
	// Requests without the header share one bucket.
	if f.get("/h").Code != 200 || f.get("/h").Code != 429 {
		t.Fatal("missing header bucket")
	}

	ipReq := func(addr, xff string) int {
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = addr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		f.proxy.ServeHTTP(rec, req)
		return rec.Code
	}
	if ipReq("10.0.0.1:1000", "") != 200 || ipReq("10.0.0.2:1000", "") != 200 {
		t.Fatal("distinct IPs must have their own bucket")
	}
	if ipReq("10.0.0.1:2000", "") != 429 {
		t.Fatal("the same IP on another port must share the bucket")
	}
	if ipReq("10.0.0.1:3000", "1.2.3.4") != 429 {
		t.Fatal("a forged X-Forwarded-For must not buy a fresh bucket")
	}
}

func TestBreakerOpensOn5xxAndFailsFast(t *testing.T) {
	up := newUpstream(t)
	up.status.Store(http.StatusInternalServerError)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 4, OpenFor: 10 * time.Second}),
	}}, Options{})

	for i := 0; i < 4; i++ {
		if rec := f.get("/b"); rec.Code != 500 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	rec := f.get("/b")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("after 4 failures: %d, want 503", rec.Code)
	}
	if got := rec.Header().Get(HeaderRetryAfter); got != "10" {
		t.Errorf("Retry-After = %q, want 10", got)
	}
	if up.hits.Load() != 4 {
		t.Errorf("upstream hits = %d; an open breaker must not contact it", up.hits.Load())
	}
	if v, ok := f.metricValue(t, telemetry.BreakerStateMetric, "/b"); !ok || v != 1 {
		t.Errorf("breaker state gauge = %d (found %v), want 1 (open)", v, ok)
	}

	// After open_for, probes go through; healthy probes close the breaker.
	up.status.Store(http.StatusOK)
	f.clock.Advance(10 * time.Second)
	for i := 0; i < breaker.DefaultProbes; i++ {
		if rec := f.get("/b"); rec.Code != 200 {
			t.Fatalf("probe %d: %d", i, rec.Code)
		}
	}
	if rec := f.get("/b"); rec.Code != 200 {
		t.Fatalf("after successful probes: %d", rec.Code)
	}
	if v, _ := f.metricValue(t, telemetry.BreakerStateMetric, "/b"); v != 0 {
		t.Errorf("breaker state gauge = %d, want 0 (closed)", v)
	}
}

func TestBreakerIgnores4xx(t *testing.T) {
	up := newUpstream(t)
	up.status.Store(http.StatusNotFound)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	for i := 0; i < 10; i++ {
		if rec := f.get("/b"); rec.Code != 404 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
}

// Proxy-generated 502 (nothing listening upstream) counts as a failure.
func TestBreakerCountsProxy502(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	_ = ln.Close()
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", dead, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	for i := 0; i < 2; i++ {
		if rec := f.get("/b"); rec.Code != http.StatusBadGateway {
			t.Fatalf("request %d: %d, want 502", i, rec.Code)
		}
	}
	if rec := f.get("/b"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("after two 502s: %d, want 503", rec.Code)
	}
}

// A client that gives up (499) is not the upstream's fault.
func TestBreakerIgnoresClientCancel(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	for i := 0; i < 4; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		req := httptest.NewRequest(http.MethodGet, "/b", nil).WithContext(ctx)
		f.proxy.ServeHTTP(httptest.NewRecorder(), req)
		cancel()
	}
	st := stateOf(t, f.proxy, "/b")
	if s := st.Breaker().State(); s != breaker.Closed {
		t.Fatalf("breaker %v after client cancels, want closed", s)
	}
}

func stateOf(t *testing.T, p *proxy.Proxy, prefix string) *Route {
	t.Helper()
	for _, rt := range p.Table().Routes() {
		if rt.Name == prefix {
			st, _ := rt.Policy.(*Route)
			return st
		}
	}
	t.Fatalf("route %s not found", prefix)
	return nil
}

func TestReloadKeepsStateOfUnchangedRoutes(t *testing.T) {
	up := newUpstream(t)
	rl := &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 1, Window: time.Minute}
	br := &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: time.Minute}
	cfg := &config.Config{Version: 1, Routes: []config.Route{
		route("/a", up.URL, rl, br),
		route("/b", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 1, Window: time.Minute}, nil),
	}}
	f := newFixture(t, cfg, Options{})
	if f.get("/a").Code != 200 || f.get("/b").Code != 200 {
		t.Fatal("first requests")
	}
	before := stateOf(t, f.proxy, "/a")

	// Same settings for /a (new pointers, equal values), a changed limit for /b.
	f.proxy.SetConfig(&config.Config{Version: 2, Routes: []config.Route{
		route("/a", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 1, Window: time.Minute},
			&config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: time.Minute}),
		route("/b", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 2, Window: time.Minute}, nil),
	}})
	after := stateOf(t, f.proxy, "/a")
	if after.Limiter() != before.Limiter() || after.Breaker() != before.Breaker() {
		t.Fatal("unchanged route lost its limiter or breaker on reload")
	}
	if f.get("/a").Code != 429 {
		t.Fatal("unchanged route: exhausted bucket was reset by the reload")
	}
	if f.get("/b").Code != 200 {
		t.Fatal("changed route must start with a fresh limiter")
	}
	// Removing the policy removes the state.
	f.proxy.SetConfig(&config.Config{Version: 3, Routes: []config.Route{route("/a", up.URL, nil, nil)}})
	if st := stateOf(t, f.proxy, "/a"); st != nil {
		t.Fatalf("route without policies has state %+v", st)
	}
	if f.get("/a").Code != 200 {
		t.Fatal("route without policies must not be limited")
	}
}

// Without Redis, sliding_window limits are enforced locally.
func TestSlidingWindowWithoutRedisFallsBackToLocal(t *testing.T) {
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/s", up.URL, &config.RateLimit{Algo: config.AlgoSlidingWindow, Limit: 1, Window: time.Minute}, nil),
	}}, Options{})
	if f.get("/s").Code != 200 || f.get("/s").Code != 429 {
		t.Fatal("local fallback does not limit")
	}
}

// Fail-open: with Redis unreachable requests pass and the failure is counted.
func TestRedisDownFallsBackToLocal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	rdb := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, DisableIdentity: true, DialTimeout: 100 * time.Millisecond})
	defer func() { _ = rdb.Close() }()
	up := newUpstream(t)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/s", up.URL, &config.RateLimit{Algo: config.AlgoSlidingWindow, Limit: 1, Window: time.Minute}, nil),
	}}, Options{Redis: rdb})
	if rec := f.get("/s"); rec.Code != 200 || rec.Header().Get(HeaderLimit) != "1" {
		t.Fatalf("first request: %d %v, want 200 from the local fallback", rec.Code, rec.Header())
	}
	for i := 0; i < 2; i++ {
		if rec := f.get("/s"); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("request %d: %d, want 429: a Redis outage must not lift the limit", i+2, rec.Code)
		}
	}
	if n, _ := f.metricValue(t, telemetry.RateLimitBackendErrorMetric, ""); n != 3 {
		t.Errorf("backend errors = %d, want 3", n)
	}
}

// End to end against a real Redis: two proxies (two replicas) share a limit.
func TestTwoProxiesShareRedisLimit(t *testing.T) {
	addr := os.Getenv("CHOKEPOINT_TEST_REDIS")
	if addr == "" {
		t.Skip("CHOKEPOINT_TEST_REDIS not set")
	}
	up := newUpstream(t)
	prefix := "/shared-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	cfg := &config.Config{Routes: []config.Route{
		route(prefix, up.URL, &config.RateLimit{Algo: config.AlgoSlidingWindow, Limit: 5, Window: time.Minute}, nil),
	}}
	var fs []*fixture
	for i := 0; i < 2; i++ {
		rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("CHOKEPOINT_TEST_REDIS_PASSWORD"), DisableIdentity: true})
		t.Cleanup(func() { _ = rdb.Close() })
		fs = append(fs, newFixture(t, cfg, Options{Redis: rdb}))
	}
	ok := 0
	for i := 0; i < 20; i++ {
		rec := fs[i%2].get(prefix)
		switch rec.Code {
		case 200:
			ok++
		case 429:
			if rec.Header().Get(HeaderRetryAfter) == "" {
				t.Error("429 without Retry-After")
			}
		default:
			t.Fatalf("status %d", rec.Code)
		}
	}
	if ok != 5 {
		t.Fatalf("two replicas admitted %d, want exactly 5", ok)
	}
}

// The proxy's X-RateLimit-* values replace any the upstream sent.
func TestRateHeadersReplaceUpstreamValues(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(HeaderLimit, "999")
		w.Header().Set(HeaderRemaining, "998")
		_, _ = w.Write([]byte("ok"))
	}))
	defer up.Close()
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/r", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 2, Window: time.Minute}, nil),
	}}, Options{})
	rec := f.get("/r")
	if got := rec.Header().Values(HeaderLimit); len(got) != 1 || got[0] != "2" {
		t.Fatalf("%s = %v, want [2]", HeaderLimit, got)
	}
	if got := rec.Header().Values(HeaderRemaining); len(got) != 1 || got[0] != "1" {
		t.Fatalf("%s = %v, want [1]", HeaderRemaining, got)
	}
}

func TestIPKeyIPv6Slash64(t *testing.T) {
	cases := map[string]string{
		"10.0.0.1:80":                "ip:10.0.0.1",
		"[::ffff:10.0.0.1]:80":       "ip:10.0.0.1",
		"[2001:db8:1:2:aaaa::1]:80":  "ip6:2001:db8:1:2::/64",
		"[2001:db8:1:2:bbbb::9]:443": "ip6:2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:80":       "ip6:2001:db8:1:3::/64",
		"[fe80::1%eth0]:80":          "ip6:fe80::/64",
		"not-an-address":             "ip:not-an-address",
	}
	for in, want := range cases {
		if got := ipKey(in); got != want {
			t.Errorf("ipKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// R1: a probe settles when its status is written, so long-lived streams do
// not hold the half-open slots: the breaker closes while they are still open.
func TestBreakerSettlesProbesAtHeaderTime(t *testing.T) {
	release := make(chan struct{})
	var fail atomic.Bool
	fail.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush() //nolint:errcheck // test upstream
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	for i := 0; i < 2; i++ {
		f.get("/b")
	}
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.Open {
		t.Fatalf("state %v, want open", st)
	}
	fail.Store(false)
	f.clock.Advance(10 * time.Second)

	srv := httptest.NewServer(f.proxy)
	defer srv.Close()
	defer close(release)
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	for i := 0; i < breaker.DefaultProbes; i++ {
		resp, err := client.Get(srv.URL + "/b")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }() // the stream stays open until the end
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream probe %d: %d", i, resp.StatusCode)
		}
	}
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.Closed {
		t.Fatalf("state %v with the probe streams still open, want closed", st)
	}
}

// R2: probes the client abandoned (499) neither close nor reopen the breaker
// and free their slots.
func TestBreakerAbandonedProbesAreIgnored(t *testing.T) {
	release := make(chan struct{})
	var hang atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hang.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	f.get("/b")
	f.get("/b")
	br := stateOf(t, f.proxy, "/b").Breaker()
	if br.State() != breaker.Open {
		t.Fatal("breaker did not open")
	}
	hang.Store(true)
	f.clock.Advance(10 * time.Second)
	for i := 0; i < 2*breaker.DefaultProbes; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		rec := httptest.NewRecorder()
		f.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/b", nil).WithContext(ctx))
		cancel()
		if rec.Code == http.StatusServiceUnavailable {
			t.Fatalf("abandoned probe %d kept its slot: 503", i)
		}
	}
	if br.State() != breaker.HalfOpen {
		t.Fatalf("state %v after abandoned probes, want half_open (not closed)", br.State())
	}
}

// R2: in closed state abandoned requests do not dilute the error rate.
func TestBreakerAbandonedRequestsDoNotDilute(t *testing.T) {
	release := make(chan struct{})
	var hang atomic.Bool
	hang.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hang.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 4, OpenFor: 10 * time.Second}),
	}}, Options{})
	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		f.proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/b", nil).WithContext(ctx))
		cancel()
	}
	hang.Store(false)
	for i := 0; i < 4; i++ {
		f.get("/b")
	}
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.Open {
		t.Fatalf("state %v: 4 failures of 4 counted requests must open; abandoned ones diluted the rate", st)
	}
}

// R10: a 5xx whose body the client abandons is still a failure: the status
// came from the upstream.
func TestBreaker5xxThenClientHangsUpIsFailure(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("partial"))
		http.NewResponseController(w).Flush() //nolint:errcheck // test upstream
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 1, OpenFor: 10 * time.Second}),
	}}, Options{})
	srv := httptest.NewServer(f.proxy)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/b", nil)
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cancel() // hang up mid-body
	_ = resp.Body.Close()
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.Open {
		t.Fatalf("state %v, want open: the upstream answered 500", st)
	}
}

// R10: a panicking handler frees its half-open slot (the deferred settle).
func TestBreakerPanicFreesProbeSlot(t *testing.T) {
	up := newUpstream(t)
	up.status.Store(http.StatusInternalServerError)
	var panicNow atomic.Bool
	faults := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if panicNow.Load() {
				panic(http.ErrAbortHandler)
			}
			next.ServeHTTP(w, r)
		})
	}
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 1, OpenFor: 10 * time.Second}),
	}}, Options{}, faults)
	f.get("/b")
	f.clock.Advance(10 * time.Second)
	panicNow.Store(true)
	for i := 0; i < 2*breaker.DefaultProbes; i++ {
		func() {
			defer func() { _ = recover() }()
			f.get("/b")
			t.Fatalf("probe %d did not reach the panicking stage", i)
		}()
	}
	panicNow.Store(false)
	up.status.Store(http.StatusOK)
	if rec := f.get("/b"); rec.Code != 200 {
		t.Fatalf("after panicking probes: %d, want 200 (slots freed)", rec.Code)
	}
}

// R11: the proxy's own refusals (here: a 101 that cannot be hijacked, 500)
// are not upstream failures.
func TestBreakerIgnoresLocalRefusal(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = brw.Flush()
	}))
	defer up.Close()
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	for i := 0; i < 5; i++ {
		// httptest.ResponseRecorder cannot be hijacked: the proxy answers 500.
		rec := f.get("/b", "Connection", "Upgrade", "Upgrade", "echo")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("request %d: %d, want the proxy's own 500", i, rec.Code)
		}
	}
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.Closed {
		t.Fatalf("state %v: local refusals counted as upstream failures", st)
	}
}

// R17: a removed route stops reporting its breaker state.
func TestBreakerGaugeDropsRemovedRoutes(t *testing.T) {
	up := newUpstream(t)
	br := &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: time.Minute}
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/a", up.URL, nil, br), route("/b", up.URL, nil, br),
	}}, Options{})
	if _, ok := f.metricValue(t, telemetry.BreakerStateMetric, "/b"); !ok {
		t.Fatal("no gauge for /b")
	}
	f.proxy.SetConfig(&config.Config{Routes: []config.Route{route("/a", up.URL, nil, br)}})
	if _, ok := f.metricValue(t, telemetry.BreakerStateMetric, "/b"); ok {
		t.Fatal("removed route /b still reported")
	}
	if _, ok := f.metricValue(t, telemetry.BreakerStateMetric, "/a"); !ok {
		t.Fatal("kept route /a no longer reported")
	}
	// Dropping only the breaker of a route also drops its gauge.
	f.proxy.SetConfig(&config.Config{Routes: []config.Route{route("/a", up.URL, nil, nil)}})
	if _, ok := f.metricValue(t, telemetry.BreakerStateMetric, "/a"); ok {
		t.Fatal("route without breaker still reported")
	}
}

// wsUpstream answers 500 while fail is set; otherwise upgrade requests get a
// 101 and an echo tunnel, plain requests a 200.
func wsUpstream(t *testing.T, fail *atomic.Bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Upgrade") == "" {
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = brw.Flush()
		_, _ = io.Copy(conn, brw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// rawRequest sends req on a new connection to addr and returns the
// connection (left open) and the response status.
func rawRequest(t *testing.T, addr, req string) (net.Conn, int) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, req)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read response: %v", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	return conn, resp.StatusCode
}

const upgradeReq = "GET /b HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n"

// R1/R19: WebSocket-style probes settle at the 101 (hijack), so open tunnels
// do not hold the half-open slots and the breaker closes.
func TestBreakerWebSocketProbesSettleAtUpgrade(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	up := wsUpstream(t, &fail)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	f.get("/b")
	f.get("/b")
	br := stateOf(t, f.proxy, "/b").Breaker()
	if br.State() != breaker.Open {
		t.Fatal("breaker did not open")
	}
	fail.Store(false)
	f.clock.Advance(10 * time.Second)
	front := httptest.NewServer(f.proxy)
	defer front.Close()
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < breaker.DefaultProbes; i++ {
		conn, code := rawRequest(t, front.Listener.Addr().String(), upgradeReq)
		conns = append(conns, conn)
		if code != http.StatusSwitchingProtocols {
			t.Fatalf("probe %d: %d, want 101", i, code)
		}
	}
	// The tunnels are still open.
	if br.State() != breaker.Closed {
		t.Fatalf("state %v with the probe tunnels open, want closed", br.State())
	}
	if rec := f.get("/b"); rec.Code != http.StatusOK {
		t.Fatalf("after upgraded probes: %d, want 200", rec.Code)
	}
}

// R11/R19: the 503 a draining proxy answers to upgrade requests is its own
// refusal: in half-open it frees the slot and neither closes nor reopens.
func TestBreakerIgnoresShuttingDown(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	up := wsUpstream(t, &fail)
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	f.get("/b")
	f.get("/b")
	fail.Store(false)
	f.clock.Advance(10 * time.Second)
	if err := f.proxy.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(f.proxy)
	defer front.Close()
	for i := 0; i < 2*breaker.DefaultProbes; i++ {
		conn, code := rawRequest(t, front.Listener.Addr().String(), upgradeReq)
		_ = conn.Close()
		if code != http.StatusServiceUnavailable {
			t.Fatalf("request %d: %d, want 503", i, code)
		}
	}
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.HalfOpen {
		t.Fatalf("state %v after the proxy's own 503s, want half_open", st)
	}
}

// R21: the proxy's 408 (stalled request body) and 400 (malformed body) are
// the client's fault: half-open probes ending that way do not close the
// breaker.
func TestBreakerIgnoresClientBodyErrors(t *testing.T) {
	up := newUpstream(t)
	up.status.Store(http.StatusInternalServerError)
	rt := route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 1, OpenFor: 10 * time.Second})
	rt.BodyTimeout = 100 * time.Millisecond
	f := newFixture(t, &config.Config{Routes: []config.Route{rt}}, Options{})
	f.get("/b")
	br := stateOf(t, f.proxy, "/b").Breaker()
	if br.State() != breaker.Open {
		t.Fatal("breaker did not open")
	}
	up.status.Store(http.StatusOK)
	f.clock.Advance(10 * time.Second)
	front := httptest.NewServer(f.proxy)
	defer front.Close()
	addr := front.Listener.Addr().String()
	for i := 0; i < breaker.DefaultProbes; i++ {
		// Promise 10 bytes, send 3, then stall: 408.
		conn, code := rawRequest(t, addr, "POST /b HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
		_ = conn.Close()
		if code != http.StatusRequestTimeout {
			t.Fatalf("stalled probe %d: %d, want 408", i, code)
		}
		// A chunked body (here a broken one) is never a half-open probe:
		// its length is unknown, so it is refused like an open breaker would.
		conn, code = rawRequest(t, addr, "POST /b HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n")
		_ = conn.Close()
		if code != http.StatusServiceUnavailable {
			t.Fatalf("chunked request while half-open %d: %d, want 503", i, code)
		}
	}
	if br.State() != breaker.HalfOpen {
		t.Fatalf("state %v after client body errors, want half_open", br.State())
	}
}

// cutUpstream answers every request with a 200 whose body breaks off: the
// connection closes after five of the announced hundred bytes.
func cutUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhello")
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return "http://" + ln.Addr().String()
}

// A response that breaks off after its status was relayed is an upstream
// failure, although the breaker counted it a success at header time.
func TestBreakerCountsCutResponses(t *testing.T) {
	f := newFixture(t, &config.Config{Routes: []config.Route{
		route("/b", cutUpstream(t), nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second}),
	}}, Options{})
	srv := httptest.NewServer(f.proxy)
	defer srv.Close()
	client := srv.Client()
	for i := 0; i < 2; i++ {
		resp, err := client.Get(srv.URL + "/b")
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err == nil {
			t.Fatalf("request %d: %d, %v; want 200 then a read error", i, resp.StatusCode, err)
		}
	}
	resp, err := client.Get(srv.URL + "/b")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("after two cut responses: %d, want 503", resp.StatusCode)
	}
}

// A response cut because the client's own upload stalled is not the
// upstream's fault: the breaker keeps the success it counted at header time.
func TestBreakerIgnoresCutByStalledUpload(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		_, _ = io.WriteString(w, "hello")
		_ = rc.Flush()
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	rt := route("/b", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: 10 * time.Second})
	rt.BodyTimeout = 100 * time.Millisecond
	f := newFixture(t, &config.Config{Routes: []config.Route{rt}}, Options{})
	srv := httptest.NewServer(f.proxy)
	defer srv.Close()
	for i := 0; i < 2; i++ {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "POST /b HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		if err == nil {
			t.Fatalf("request %d: the stalled upload's response ended cleanly", i)
		}
	}
	if st := stateOf(t, f.proxy, "/b").Breaker().State(); st != breaker.Closed {
		t.Fatalf("state %v after two client-side cuts, want closed", st)
	}
}
