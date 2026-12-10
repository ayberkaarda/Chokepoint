package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// allEnded waits until every started span has ended and returns the
// attempt outcomes of the ended client spans.
func allEnded(t *testing.T, rec *tracetest.SpanRecorder) map[string]int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.Ended()) < len(rec.Started()) {
		if time.Now().After(deadline) {
			t.Fatalf("%d spans started, %d ended", len(rec.Started()), len(rec.Ended()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	out := map[string]int{}
	for _, s := range rec.Ended() {
		out[attr(s, AttrAttemptState).AsString()]++
	}
	return out
}

func okResp(req *http.Request, code int) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: http.NoBody, Request: req}
}

// Two retryable answers arrive while a third attempt is still in flight:
// the first is replaced as the fallback, the second is discarded when the
// third wins. Both end as lost.
func TestTraceFallbackAttemptsEndAsLost(t *testing.T) {
	tp, rec := traced(t)
	var calls atomic.Int64
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Warm") != "" {
			return okResp(req, http.StatusOK), nil
		}
		wait, code := 30*time.Millisecond, http.StatusServiceUnavailable
		if calls.Add(1) == 3 {
			wait, code = 80*time.Millisecond, http.StatusOK
		}
		select {
		case <-time.After(wait):
			return okResp(req, code), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	rule := config.Route{Match: config.Match{PathPrefix: "/"}, Upstream: "pool",
		Retry: &config.Retry{Attempts: 2, BudgetRatio: 1, MinPerSecond: 100, On: []string{"503"}},
		Hedge: &config.Hedge{After: "10ms", MaxExtra: 2, BudgetRatio: 1}}
	cfg := &config.Config{Upstreams: map[string]config.Upstream{"pool": {Endpoints: []string{"http://a.invalid", "http://b.invalid", "http://c.invalid"}}},
		Routes: []config.Route{rule}}
	p := New(cfg, Options{Transport: tr, Tracing: true, TracerProvider: tp})
	// Fast requests first fill the hedge budget (one token each), so the
	// request below may send both of its hedges.
	for range 3 {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Warm", "1")
		p.ServeHTTP(httptest.NewRecorder(), req)
	}
	rec.Reset()
	r := httptest.NewRecorder()
	p.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/", nil))
	if r.Code != http.StatusOK {
		t.Fatalf("status %d", r.Code)
	}
	if got := allEnded(t, rec); got[AttemptLost] != 2 || got[AttemptWon] != 1 {
		t.Errorf("attempt outcomes %v, want 2 lost and 1 won", got)
	}
}

// A result that is already buffered when another wins is drained and ends
// as lost.
func TestTraceDrainedAttemptEndsAsLost(t *testing.T) {
	tp, rec := traced(t)
	var calls atomic.Int64
	second := make(chan struct{})
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			<-second
		} else {
			close(second)
		}
		return okResp(req, http.StatusOK), nil
	})
	testHookRaceResult = func(buffered func() int) {
		deadline := time.Now().Add(2 * time.Second)
		for buffered() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	t.Cleanup(func() { testHookRaceResult = nil })
	rule := config.Route{Match: config.Match{PathPrefix: "/"}, Upstream: "http://a.invalid",
		Hedge: &config.Hedge{After: "5ms", BudgetRatio: 1}}
	p := New(&config.Config{Routes: []config.Route{rule}}, Options{Transport: tr, Tracing: true, TracerProvider: tp})
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got := allEnded(t, rec); got[AttemptLost] != 1 || got[AttemptWon] != 1 {
		t.Errorf("attempt outcomes %v, want 1 lost and 1 won", got)
	}
}

// A loser still in flight is ended as cancelled when the winner is chosen,
// even if its transport takes its time to return.
func TestTraceInFlightLoserEndsAtCancel(t *testing.T) {
	tp, rec := traced(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Host, "slow") {
			<-release // ignores cancellation until the test ends
			return nil, req.Context().Err()
		}
		return okResp(req, http.StatusOK), nil
	})
	rule := config.Route{Match: config.Match{PathPrefix: "/"}, Upstream: "pool",
		Hedge: &config.Hedge{After: "5ms", BudgetRatio: 1}}
	cfg := &config.Config{Upstreams: map[string]config.Upstream{"pool": {Endpoints: []string{"http://slow.invalid", "http://fast.invalid"}}},
		Routes: []config.Route{rule}}
	p := New(cfg, Options{Transport: tr, Tracing: true, TracerProvider: tp})
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got := allEnded(t, rec); got[AttemptCancelled] != 1 || got[AttemptWon] != 1 {
		t.Errorf("attempt outcomes %v, want 1 cancelled and 1 won", got)
	}
}

// An inline upstream URL with credentials never names a span.
func TestClientSpanNameHasNoCredentials(t *testing.T) {
	tp, rec := traced(t)
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(up.Close)
	target := strings.Replace(up.URL, "http://", "http://svc:s3cr3t@", 1)
	p := routeProxy(t, target, config.Route{}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	get(t, front, "/x")
	for _, s := range waitSpans(t, rec, 2) {
		if strings.Contains(s.Name(), "s3cr3t") || strings.Contains(s.Name(), "svc:") {
			t.Errorf("span name %q carries credentials", s.Name())
		}
		for _, kv := range s.Attributes() {
			if strings.Contains(kv.Value.String(), "s3cr3t") {
				t.Errorf("attribute %s carries credentials", kv.Key)
			}
		}
	}
	if c := byKind(rec.Ended(), trace.SpanKindClient); len(c) != 1 || c[0].Name() != "GET "+up.URL {
		t.Errorf("client span %v", c)
	}
}

// Inbound trace context: tracestate goes upstream only with a traceparent
// the proxy accepted; an unsampled trace leaves no trace_id in captures.
func TestInboundTraceContextPolicy(t *testing.T) {
	tp, _ := traced(t)
	type seen struct{ parent, state string }
	got := make(chan seen, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- seen{r.Header.Get("Traceparent"), r.Header.Get("Tracestate")}
	}))
	t.Cleanup(up.Close)
	sink := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, TracerProvider: tp, Stages: Stages{Capture: Capture(sink, 64)}})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	send := func(parent, state string) (seen, string) {
		req, _ := http.NewRequest(http.MethodGet, front.URL+"/x", nil)
		if parent != "" {
			req.Header.Set("Traceparent", parent)
		}
		req.Header.Set("Tracestate", state)
		before := sink.count()
		do(t, front.Client(), req)
		s := <-got
		deadline := time.Now().Add(2 * time.Second)
		for sink.count() == before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return s, sink.entries[len(sink.entries)-1].TraceID
	}
	// A restarted trace (invalid traceparent) drops the client's tracestate.
	s, _ := send("garbage", "evil=@@@")
	if s.state != "" || !strings.HasSuffix(s.parent, "-01") {
		t.Errorf("restarted trace: upstream got %+v", s)
	}
	// An accepted trace keeps it.
	s, id := send("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "vendor=abc")
	if s.state != "vendor=abc" || id != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("accepted trace: upstream got %+v, capture %q", s, id)
	}
	// An unsampled trace is not recorded, so the capture names none.
	s, id = send("00-deadbeefdeadbeefdeadbeefdeadbeef-00f067aa0ba902b7-00", "")
	if id != "" || !strings.HasSuffix(s.parent, "-00") {
		t.Errorf("unsampled trace: capture %q, upstream %+v", id, s)
	}
}

// A client that leaves does not make the upstream attempt an error.
func TestClientCancelIsNotAnUpstreamError(t *testing.T) {
	tp, rec := traced(t)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(up.Close)
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	client := &http.Client{Timeout: 100 * time.Millisecond}
	if _, err := client.Get(front.URL + "/x"); err == nil {
		t.Fatal("want a client timeout")
	}
	spans := waitSpans(t, rec, 2)
	c := byKind(spans, trace.SpanKindClient)[0]
	if c.Status().Code == otelcodes.Error || !hasEvent(c, "cancelled") {
		t.Errorf("client span status %v, events %v", c.Status(), c.Events())
	}
}

// Methods outside the standard set do not mint span names.
func TestUnknownMethodSpanName(t *testing.T) {
	tp, rec := traced(t)
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(up.Close)
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	req, _ := http.NewRequest("AAAA1", front.URL+"/x", nil)
	do(t, front.Client(), req)
	for _, s := range waitSpans(t, rec, 2) {
		if !strings.HasPrefix(s.Name(), "OTHER ") || attr(s, "http.request.method").AsString() != "_OTHER" ||
			attr(s, "http.request.method_original").AsString() != "AAAA1" {
			t.Errorf("span %q attributes %v", s.Name(), s.Attributes())
		}
	}
}
