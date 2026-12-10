package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/goleak"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// counted is an upstream that numbers its requests (from 1) and hands each
// to fn with that number.
type counted struct {
	*httptest.Server
	hits atomic.Int64
}

func countedUpstream(t *testing.T, fn func(n int64, w http.ResponseWriter, r *http.Request)) *counted {
	t.Helper()
	c := &counted{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fn(c.hits.Add(1), w, r)
	}))
	t.Cleanup(c.Close)
	return c
}

// resProxy serves / from the given endpoints (one upstream pool) with the
// rule's retry and hedge settings; reader collects the resilience metrics.
func resProxy(t *testing.T, endpoints []string, rule config.Route, opts Options) (*Proxy, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := telemetry.NewResilienceMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	opts.Resilience = m
	rule.Match = config.Match{PathPrefix: "/"}
	rule.Upstream = "pool"
	cfg := &config.Config{
		Upstreams: map[string]config.Upstream{"pool": {Endpoints: endpoints}},
		Routes:    []config.Route{rule},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	p := New(cfg, opts)
	t.Cleanup(p.CloseIdleConnections)
	return p, reader
}

// counter sums the data points of a resilience counter whose attribute key
// has value ("" sums them all).
func counter(t *testing.T, reader *sdkmetric.ManualReader, name, key, value string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if sum, ok := md.Data.(metricdata.Sum[int64]); ok && md.Name == name {
				for _, dp := range sum.DataPoints {
					if v, _ := dp.Attributes.Value(attribute.Key(key)); value == "" || v.AsString() == value {
						n += dp.Value
					}
				}
			}
		}
	}
	return n
}

func do(t *testing.T, client *http.Client, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func get(t *testing.T, front *httptest.Server, path string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, front.URL+path, nil)
	return do(t, front.Client(), req)
}

var retry503 = &config.Retry{Attempts: 3, BudgetRatio: 0.2, MinPerSecond: 100, On: []string{"connect_error", "503"}, Backoff: time.Millisecond}

func TestRetryReachesAnotherEndpoint(t *testing.T) {
	bad := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "down")
	})
	good := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(AttemptsHeader, "99") // an upstream cannot forge the marker
		_, _ = io.WriteString(w, "ok")
	})
	p, reader := resProxy(t, []string{bad.URL, good.URL}, config.Route{Retry: retry503}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for range 6 {
		resp, body := get(t, front, "/x")
		if resp.StatusCode != http.StatusOK || body != "ok" {
			t.Fatalf("got %d %q", resp.StatusCode, body)
		}
		// Values, not Get: a forged upstream copy would sit behind the proxy's.
		if v := resp.Header.Values(AttemptsHeader); len(v) > 1 || (len(v) == 1 && v[0] != "2") {
			t.Errorf("%s = %q", AttemptsHeader, v)
		}
	}
	// Every request that met the failing endpoint was retried on the other.
	if good.hits.Load() != 6 || bad.hits.Load() == 0 || bad.hits.Load() > 6 {
		t.Errorf("hits: good %d, bad %d", good.hits.Load(), bad.hits.Load())
	}
	if n := counter(t, reader, telemetry.RetriesMetric, "reason", "503"); n != bad.hits.Load() {
		t.Errorf("retries{reason=503} = %d, want %d", n, bad.hits.Load())
	}
}

func TestRetrySafetyRules(t *testing.T) {
	small := strings.Repeat("b", 1000)
	for _, c := range []struct {
		name     string
		req      func(base string) *http.Request
		wantHits int64
	}{
		{"GET", func(b string) *http.Request { r, _ := http.NewRequest(http.MethodGet, b, nil); return r }, 3},
		{"PUT with a small body", func(b string) *http.Request {
			r, _ := http.NewRequest(http.MethodPut, b, strings.NewReader(small))
			return r
		}, 3},
		{"POST", func(b string) *http.Request {
			r, _ := http.NewRequest(http.MethodPost, b, strings.NewReader(small))
			return r
		}, 1},
		{"POST with Idempotency-Key", func(b string) *http.Request {
			r, _ := http.NewRequest(http.MethodPost, b, strings.NewReader(small))
			r.Header.Set("Idempotency-Key", "k1")
			return r
		}, 3},
		{"PUT with a chunked body", func(b string) *http.Request {
			r, _ := http.NewRequest(http.MethodPut, b, io.MultiReader(strings.NewReader(small))) // unknown length
			return r
		}, 1},
		{"PUT above the replay cap", func(b string) *http.Request {
			r, _ := http.NewRequest(http.MethodPut, b, bytes.NewReader(make([]byte, MaxReplayBody+1)))
			return r
		}, 1},
		{"upgrade", func(b string) *http.Request {
			r, _ := http.NewRequest(http.MethodGet, b, nil)
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			return r
		}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var bodies sync.Map
			up := countedUpstream(t, func(n int64, w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				bodies.Store(n, len(b))
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			p, _ := resProxy(t, []string{up.URL}, config.Route{Retry: retry503}, Options{})
			front := httptest.NewServer(p.Handler())
			defer front.Close()
			req := c.req(front.URL + "/r")
			resp, _ := do(t, front.Client(), req)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("status %d", resp.StatusCode)
			}
			if got := up.hits.Load(); got != c.wantHits {
				t.Errorf("upstream saw %d attempts, want %d", got, c.wantHits)
			}
			if req.ContentLength > 0 && req.ContentLength <= MaxReplayBody {
				bodies.Range(func(k, v any) bool {
					if v.(int) != int(req.ContentLength) {
						t.Errorf("attempt %v carried %d body bytes, want %d", k, v, req.ContentLength)
					}
					return true
				})
			}
		})
	}
}

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestRetryConnectErrorEvenForPOST(t *testing.T) {
	var got sync.Map
	good := countedUpstream(t, func(n int64, w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(n, string(b))
		w.WriteHeader(http.StatusCreated)
	})
	p, reader := resProxy(t, []string{"http://" + freeAddr(t), good.URL}, config.Route{Retry: retry503}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for i := range 4 {
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/orders", strings.NewReader("order-"+string(rune('a'+i))))
		if resp, _ := do(t, front.Client(), req); resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST %d: status %d", i, resp.StatusCode)
		}
	}
	if good.hits.Load() != 4 {
		t.Errorf("good endpoint saw %d requests, want 4", good.hits.Load())
	}
	got.Range(func(_, v any) bool {
		if !strings.HasPrefix(v.(string), "order-") {
			t.Errorf("body %q", v)
		}
		return true
	})
	if n := counter(t, reader, telemetry.RetriesMetric, "reason", "connect_error"); n == 0 {
		t.Error("no connect_error retry counted")
	}
}

func TestNoRetryAfterResponseBytes(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // the body breaks off
	})
	rule := config.Route{Retry: &config.Retry{Attempts: 3, BudgetRatio: 1, MinPerSecond: 100, Backoff: time.Millisecond}}
	p, _ := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	resp, err := front.Client().Get(front.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || rerr == nil {
		t.Errorf("status %d, read error %v: want 200 and a broken body", resp.StatusCode, rerr)
	}
	if up.hits.Load() != 1 {
		t.Errorf("upstream saw %d attempts after response bytes were sent, want 1", up.hits.Load())
	}
}

func TestRetryAfterRouteTimeout(t *testing.T) {
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, "second")
	})
	rule := config.Route{Timeout: 50 * time.Millisecond,
		Retry: &config.Retry{Attempts: 2, BudgetRatio: 0.1, MinPerSecond: 10, On: []string{"504"}, Backoff: time.Millisecond}}
	p, reader := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	resp, body := get(t, front, "/")
	if resp.StatusCode != http.StatusOK || body != "second" || resp.Header.Get(AttemptsHeader) != "2" {
		t.Errorf("got %d %q attempts %q", resp.StatusCode, body, resp.Header.Get(AttemptsHeader))
	}
	if n := counter(t, reader, telemetry.RetriesMetric, "reason", "504"); n != 1 {
		t.Errorf("retries{reason=504} = %d", n)
	}
}

// TestRetryBudgetCapsFailingUpstream: the budget is fed by successful
// requests only, so once the upstream fails, retries stop at ratio × the
// earlier successes and the refusals are counted.
func TestRetryBudgetCapsFailingUpstream(t *testing.T) {
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n <= 4 {
			return // 200
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	rule := config.Route{Retry: &config.Retry{Attempts: 3, BudgetRatio: 0.5, On: []string{"503"}, Backoff: time.Millisecond}}
	p, reader := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for range 4 {
		if resp, _ := get(t, front, "/"); resp.StatusCode != http.StatusOK {
			t.Fatalf("warm-up status %d", resp.StatusCode)
		}
	}
	for range 5 {
		if resp, _ := get(t, front, "/"); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	// 4 successes × 0.5 = 2 retries for 5 failing requests.
	if got := up.hits.Load() - 4; got != 5+2 {
		t.Errorf("failing phase: %d attempts, want 7", got)
	}
	if n := counter(t, reader, telemetry.RetriesMetric, "", ""); n != 2 {
		t.Errorf("retries = %d, want 2", n)
	}
	if n := counter(t, reader, telemetry.BudgetExhaustedMetric, "kind", telemetry.BudgetRetry); n != 4 {
		t.Errorf("budget exhausted = %d, want 4", n)
	}
}

func TestHedgeWinsAndLoserIsCancelled(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	loserGone := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Slow") == "" {
			return
		}
		select {
		case <-r.Context().Done():
			close(loserGone)
		case <-time.After(5 * time.Second):
		}
	}))
	var hits atomic.Int64
	// The first attempt of the request is slow; the hedge is fast.
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if hits.Add(1) == 1 {
			req.Header = req.Header.Clone()
			req.Header.Set("X-Test-Slow", "1")
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	rule := config.Route{Hedge: &config.Hedge{After: "20ms", BudgetRatio: 1}}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m, _ := telemetry.NewResilienceMetrics(mp)
	rule.Match, rule.Upstream = config.Match{PathPrefix: "/"}, up.URL
	p := New(&config.Config{Routes: []config.Route{rule}}, Options{Transport: tr, Resilience: m})
	front := httptest.NewServer(p.Handler())

	start := time.Now()
	resp, _ := get(t, front, "/")
	if resp.StatusCode != http.StatusOK || resp.Header.Get(AttemptsHeader) != "2" {
		t.Errorf("status %d attempts %q", resp.StatusCode, resp.Header.Get(AttemptsHeader))
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v: the hedge should have answered after about 20ms", d)
	}
	select {
	case <-loserGone:
	case <-time.After(2 * time.Second):
		t.Error("the losing attempt was not cancelled")
	}
	if n := counter(t, reader, telemetry.HedgesMetric, "outcome", telemetry.HedgeWon); n != 1 {
		t.Errorf("hedges{won} = %d", n)
	}
	front.Close()
	up.Close()
	p.CloseIdleConnections()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	_ = mp.Shutdown(context.Background())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHedgeNotSentWhenPrimaryIsFast(t *testing.T) {
	up := countedUpstream(t, func(int64, http.ResponseWriter, *http.Request) {})
	p, reader := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "300ms", BudgetRatio: 1}}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for range 5 {
		if resp, _ := get(t, front, "/"); resp.StatusCode != http.StatusOK || resp.Header.Get(AttemptsHeader) != "" {
			t.Fatalf("status %d attempts %q", resp.StatusCode, resp.Header.Get(AttemptsHeader))
		}
	}
	if up.hits.Load() != 5 || counter(t, reader, telemetry.HedgesMetric, "", "") != 0 {
		t.Errorf("hits %d, hedges %d", up.hits.Load(), counter(t, reader, telemetry.HedgesMetric, "", ""))
	}
}

func TestHedgeLosesAndIsCounted(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	// The primary answers at 60ms; the hedge (sent at 10ms) would take 2s.
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, r *http.Request) {
		d := 60 * time.Millisecond
		if n == 2 {
			d = 2 * time.Second
		}
		select {
		case <-time.After(d):
			_, _ = io.WriteString(w, "answer")
		case <-r.Context().Done():
		}
	})
	p, reader := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "10ms", BudgetRatio: 1}}, Options{})
	front := httptest.NewServer(p.Handler())
	if resp, body := get(t, front, "/"); resp.StatusCode != http.StatusOK || body != "answer" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
	if n := counter(t, reader, telemetry.HedgesMetric, "outcome", telemetry.HedgeCancelled); n != 1 {
		t.Errorf("hedges{cancelled} = %d", n)
	}
	front.Close()
	up.Close()
	p.CloseIdleConnections()
}

// TestHedgeWaitsForInFlightAfterFailure: a retryable answer from one attempt
// does not end the race while a hedge may still answer.
func TestHedgeWaitsForInFlightAfterFailure(t *testing.T) {
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, "hedge")
	})
	rule := config.Route{
		Hedge: &config.Hedge{After: "10ms", BudgetRatio: 1},
		Retry: &config.Retry{Attempts: 2, BudgetRatio: 0.1, On: []string{"503"}}, // no reserve: no retry possible
	}
	p, reader := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	resp, body := get(t, front, "/")
	if resp.StatusCode != http.StatusOK || body != "hedge" || up.hits.Load() != 2 {
		t.Errorf("got %d %q after %d attempts", resp.StatusCode, body, up.hits.Load())
	}
	if n := counter(t, reader, telemetry.HedgesMetric, "outcome", telemetry.HedgeWon); n != 1 {
		t.Errorf("hedges{won} = %d", n)
	}
}

func TestHedgeBudgetRefuses(t *testing.T) {
	up := countedUpstream(t, func(int64, http.ResponseWriter, *http.Request) { time.Sleep(30 * time.Millisecond) })
	// 0.3 of a token per request: the first hedge needs four requests.
	p, reader := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "5ms", BudgetRatio: 0.3}}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for range 4 {
		get(t, front, "/")
	}
	if n := counter(t, reader, telemetry.BudgetExhaustedMetric, "kind", telemetry.BudgetHedge); n != 3 {
		t.Errorf("hedge budget refusals = %d, want 3", n)
	}
	if n := counter(t, reader, telemetry.HedgesMetric, "", ""); n != 1 {
		t.Errorf("hedges = %d, want 1", n)
	}
}

func TestHedgeOnlyForIdempotentWithoutBody(t *testing.T) {
	up := countedUpstream(t, func(_ int64, _ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(40 * time.Millisecond)
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "5ms", BudgetRatio: 1}}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for _, m := range []string{http.MethodPost, http.MethodPut} {
		req, _ := http.NewRequest(m, front.URL+"/", strings.NewReader("x"))
		do(t, front.Client(), req)
	}
	if up.hits.Load() != 2 {
		t.Errorf("upstream saw %d requests for two requests with bodies", up.hits.Load())
	}
}

type countingStage struct{ n atomic.Int64 }

func (c *countingStage) mw(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.n.Add(1)
		next.ServeHTTP(w, r)
	})
}

// TestNoDoubleCounting: a retried and hedged request passes each stage once,
// is recorded once with the client's status and captured once with its
// attempts.
func TestNoDoubleCounting(t *testing.T) {
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	var lim, brk, flt countingStage
	s := newSink()
	rec := &fakeRecorder{}
	reqReader, reqMetrics := recordingProxyMetrics(t)
	p, _ := resProxy(t, []string{up.URL}, config.Route{Retry: retry503, Hedge: &config.Hedge{After: "1s"}}, Options{
		Stats: rec, Metrics: reqMetrics,
		Stages: Stages{Limiter: lim.mw, Breaker: brk.mw, Faults: flt.mw, Capture: Capture(s, 1024)},
	})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	resp, body := get(t, front, "/")
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	e := s.first(t)
	if lim.n.Load() != 1 || brk.n.Load() != 1 || flt.n.Load() != 1 || s.count() != 1 {
		t.Errorf("stage passes: limiter %d breaker %d faults %d captures %d", lim.n.Load(), brk.n.Load(), flt.n.Load(), s.count())
	}
	if e.Status != http.StatusOK || e.Attempts != 2 {
		t.Errorf("capture: status %d attempts %d", e.Status, e.Attempts)
	}
	rec.mu.Lock()
	if len(rec.got) != 1 || rec.got[0].code != http.StatusOK {
		t.Errorf("stats recorded %v", rec.got)
	}
	rec.mu.Unlock()
	if codes := recordedCodes(t, reqReader); len(codes) != 1 || codes["200"] != 1 {
		t.Errorf("request metrics %v", codes)
	}
}

func TestReloadCarriesBudgets(t *testing.T) {
	rule := func(r *config.Retry, h *config.Hedge) *config.Config {
		return &config.Config{Routes: []config.Route{
			{Match: config.Match{PathPrefix: "/a"}, Upstream: "http://a:1", Retry: r, Hedge: h},
		}}
	}
	retry := func() *config.Retry {
		return &config.Retry{Attempts: 2, BudgetRatio: 0.1, On: []string{"503"}}
	}
	p := New(rule(retry(), &config.Hedge{After: "p95"}), Options{})
	first := p.Table().Routes()[0].res
	first.retryBudget.Deposit()

	p.SetConfig(rule(retry(), &config.Hedge{After: "p95"}))
	if got := p.Table().Routes()[0].res; got != first {
		t.Error("unchanged rules: retry and hedge state not carried over")
	}
	p.SetConfig(rule(retry(), &config.Hedge{After: "p99"}))
	got := p.Table().Routes()[0].res
	if got.retryBudget != first.retryBudget || got.hedgeBudget == first.hedgeBudget {
		t.Error("hedge changed: want the retry budget kept and a new hedge budget")
	}
	if d, _ := got.retryBudget.Balance(); d != 1 {
		t.Errorf("carried budget lost its deposits: %d", d)
	}
	changed := retry()
	changed.Attempts = 3
	p.SetConfig(rule(changed, nil))
	got = p.Table().Routes()[0].res
	if got.retryBudget == first.retryBudget || got.hedgeBudget != nil {
		t.Error("retry changed and hedge removed: want a new retry budget and no hedge budget")
	}
	p.SetConfig(rule(nil, nil))
	if p.Table().Routes()[0].res != nil {
		t.Error("rules removed: state kept")
	}
}

type fakeLatency struct {
	q time.Duration
	n int64
}

func (f *fakeLatency) Quantile(string, time.Duration, float64) (time.Duration, int64) {
	return f.q, f.n
}

func TestHedgeDelayFollowsPercentile(t *testing.T) {
	mk := func() *resilience {
		return newResilience(&config.Route{Hedge: &config.Hedge{After: "p95", MinDelay: 5 * time.Millisecond, MaxDelay: 500 * time.Millisecond}}, nil)
	}
	for _, c := range []struct {
		src  LatencySource
		want time.Duration
	}{
		{nil, 500 * time.Millisecond},
		{&fakeLatency{40 * time.Millisecond, hedgeMinSamples - 1}, 500 * time.Millisecond}, // too few samples
		{&fakeLatency{40 * time.Millisecond, hedgeMinSamples}, 40 * time.Millisecond},
		{&fakeLatency{time.Millisecond, 1000}, 5 * time.Millisecond},  // floor
		{&fakeLatency{3 * time.Second, 1000}, 500 * time.Millisecond}, // ceiling
	} {
		if got := mk().hedgeDelay(c.src, "/"); got != c.want {
			t.Errorf("source %+v: delay %v, want %v", c.src, got, c.want)
		}
	}
	rs := mk()
	src := &fakeLatency{40 * time.Millisecond, 1000}
	rs.hedgeDelay(src, "/")
	src.q = 80 * time.Millisecond
	if got := rs.hedgeDelay(src, "/"); got != 40*time.Millisecond {
		t.Errorf("delay re-read within %v: %v", hedgeRefresh, got)
	}
	fixed := newResilience(&config.Route{Hedge: &config.Hedge{After: "25ms"}}, nil)
	if got := fixed.hedgeDelay(src, "/"); got != 25*time.Millisecond {
		t.Errorf("fixed delay %v", got)
	}
}

func TestBackoffBounds(t *testing.T) {
	rs := newResilience(&config.Route{Retry: &config.Retry{Attempts: 5, BudgetRatio: 0.1, Backoff: 100 * time.Millisecond}}, nil)
	for n, max := range map[int]time.Duration{1: 100 * time.Millisecond, 2: 200 * time.Millisecond, 4: 800 * time.Millisecond, 9: time.Second} {
		for range 50 {
			if d := rs.backoffFor(n); d < max/2 || d > max {
				t.Fatalf("retry %d: backoff %v outside [%v, %v]", n, d, max/2, max)
			}
		}
	}
}

// TestBufferedBodyTimeouts: a retryable body is read before the first
// attempt under the body idle timeout (a stalled body is 408), and once read
// it leaves no deadline behind to cut a slow streaming answer.
func TestBufferedBodyTimeouts(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		for range 3 {
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond) // longer gaps than the body timeout
			_, _ = io.WriteString(w, "x")
		}
	})
	rule := config.Route{BodyTimeout: 60 * time.Millisecond, Retry: retry503}
	p, _ := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPut, front.URL+"/", strings.NewReader("payload"))
	if resp, body := do(t, front.Client(), req); resp.StatusCode != http.StatusOK || body != "xxx" {
		t.Errorf("slow answer after a buffered body: %d %q", resp.StatusCode, body)
	}

	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "PUT / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	if !strings.HasPrefix(string(buf[:n]), "HTTP/1.1 408") {
		t.Errorf("stalled body: got %q, want 408", buf[:n])
	}
	if up.hits.Load() != 1 {
		t.Errorf("upstream saw %d requests; the stalled one must not be forwarded", up.hits.Load())
	}
}
