package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// traced returns a tracer provider that records every span in memory.
func traced(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

// waitSpans waits until rec holds at least n ended spans and returns them.
func waitSpans(t *testing.T, rec *tracetest.SpanRecorder, n int) []sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		spans := rec.Ended()
		if len(spans) >= n {
			return spans
		}
		if time.Now().After(deadline) {
			names := make([]string, 0, len(spans))
			for _, s := range spans {
				names = append(names, s.Name())
			}
			t.Fatalf("want %d ended spans, got %d: %v", n, len(spans), names)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func attr(s sdktrace.ReadOnlySpan, key attribute.Key) attribute.Value {
	for _, kv := range s.Attributes() {
		if kv.Key == key {
			return kv.Value
		}
	}
	return attribute.Value{}
}

func byKind(spans []sdktrace.ReadOnlySpan, k trace.SpanKind) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.SpanKind() == k {
			out = append(out, s)
		}
	}
	return out
}

func hasEvent(s sdktrace.ReadOnlySpan, name string) bool {
	for _, e := range s.Events() {
		if e.Name == name {
			return true
		}
	}
	return false
}

func TestTraceServerAndClientSpans(t *testing.T) {
	tp, rec := traced(t)
	gotParent := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotParent <- r.Header.Get("Traceparent")
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(up.Close)
	sink := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{
		Tracing: true, TracerProvider: tp,
		Stages: Stages{Capture: Capture(sink, 1024)},
	})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)

	// The client's own trace is continued.
	const clientTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	req, _ := http.NewRequest(http.MethodGet, front.URL+"/orders/7?token=secret", nil)
	req.Header.Set("Traceparent", "00-"+clientTrace+"-00f067aa0ba902b7-01")
	resp, _ := do(t, front.Client(), req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	spans := waitSpans(t, rec, 2)
	servers, clients := byKind(spans, trace.SpanKindServer), byKind(spans, trace.SpanKindClient)
	if len(servers) != 1 || len(clients) != 1 {
		t.Fatalf("want one server and one client span, got %d and %d", len(servers), len(clients))
	}
	srv, cli := servers[0], clients[0]
	if srv.Name() != "GET /" {
		t.Errorf("server span name %q, want the route", srv.Name())
	}
	if got := srv.SpanContext().TraceID().String(); got != clientTrace {
		t.Errorf("server span trace %s, want the client's %s", got, clientTrace)
	}
	for key, want := range map[attribute.Key]string{AttrRoute: "/", AttrOutcome: OutcomeForwarded, "http.route": "/"} {
		if v := attr(srv, key); v.AsString() != want {
			t.Errorf("server %s = %q, want %q", key, v.AsString(), want)
		}
	}
	if v := attr(srv, AttrAttempts); v.AsInt64() != 1 {
		t.Errorf("attempts %d, want 1", v.AsInt64())
	}
	if cli.Parent().SpanID() != srv.SpanContext().SpanID() {
		t.Error("client span is not a child of the server span")
	}
	if v := attr(cli, "http.response.status_code"); v.AsInt64() != 200 {
		t.Errorf("client status %d", v.AsInt64())
	}
	if v := attr(cli, "url.full"); strings.Contains(v.AsString(), "token") {
		t.Errorf("url.full leaks the query: %s", v.AsString())
	}
	// The upstream sees the client span as its parent.
	want := "00-" + clientTrace + "-" + cli.SpanContext().SpanID().String() + "-01"
	if got := <-gotParent; got != want {
		t.Errorf("upstream traceparent %q, want %q", got, want)
	}
	if e := sink.first(t); e.TraceID != clientTrace {
		t.Errorf("capture trace_id %q, want %q", e.TraceID, clientTrace)
	}
}

func TestTraceOffSendsNoTraceparent(t *testing.T) {
	tp, rec := traced(t)
	gotParent := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotParent <- r.Header.Get("Traceparent")
	}))
	t.Cleanup(up.Close)
	sink := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{TracerProvider: tp, Stages: Stages{Capture: Capture(sink, 1024)}})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	get(t, front, "/x")
	if got := <-gotParent; got != "" {
		t.Errorf("traceparent %q sent with tracing off", got)
	}
	if e := sink.first(t); e.TraceID != "" {
		t.Errorf("trace_id %q recorded with tracing off", e.TraceID)
	}
	if n := len(rec.Ended()); n != 0 {
		t.Errorf("%d spans recorded with tracing off", n)
	}
}

func TestTraceOutcomeFromStages(t *testing.T) {
	tp, rec := traced(t)
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(up.Close)
	limiter := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/limited" {
				SetOutcome(r.Context(), OutcomeRateLimited)
				SpanEvent(r.Context(), "rate_limit.rejected")
				http.Error(w, "slow down", http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	faulty := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/fault" {
				NoteFault(r.Context(), "delay")
				NoteFault(r.Context(), "status")
				http.Error(w, "injected", http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, TracerProvider: tp, Stages: Stages{Limiter: limiter, Faults: faulty}})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	get(t, front, "/limited")
	get(t, front, "/fault")
	get(t, front, "/a/../b")

	spans := waitSpans(t, rec, 2)
	servers := byKind(spans, trace.SpanKindServer)
	if len(byKind(spans, trace.SpanKindClient)) != 0 {
		t.Error("a request answered by a stage has a client span")
	}
	got := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range servers {
		v := attr(s, AttrOutcome)
		got[v.AsString()] = s
	}
	lim, ok := got[OutcomeRateLimited]
	if !ok || !hasEvent(lim, "rate_limit.rejected") {
		t.Errorf("rate limited span missing or without event: %v", got)
	}
	f, ok := got[OutcomeFaultStatus]
	if !ok || !hasEvent(f, "fault.injected") {
		t.Fatalf("fault span missing or without event: %v", got)
	}
	if v := attr(f, AttrFaults); strings.Join(v.AsStringSlice(), ",") != "delay,status" {
		t.Errorf("faults %v", v.AsStringSlice())
	}
	if _, ok := got[OutcomeInvalidPath]; !ok {
		// Go's client cleans the path; the server then sees /b. Either way
		// the request is accounted for.
		if _, ok := got[OutcomeForwarded]; !ok {
			t.Errorf("third request has no span: %v", got)
		}
	}
}

func TestTraceRetryAndHedgeAttempts(t *testing.T) {
	tp, rec := traced(t)
	failing := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ok := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	p, _ := resProxy(t, []string{failing.URL, ok.URL}, config.Route{Retry: retry503}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	resp, _ := get(t, front, "/r")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	spans := waitSpans(t, rec, 3)
	srv := byKind(spans, trace.SpanKindServer)[0]
	if v := attr(srv, AttrAttempts); v.AsInt64() != 2 {
		t.Errorf("attempts %d, want 2", v.AsInt64())
	}
	if !hasEvent(srv, "retry") {
		t.Error("no retry event on the server span")
	}
	states := map[int64]string{}
	for _, c := range byKind(spans, trace.SpanKindClient) {
		n := attr(c, AttrAttempt)
		st := attr(c, AttrAttemptState)
		states[n.AsInt64()] = st.AsString()
		if c.Parent().SpanID() != srv.SpanContext().SpanID() {
			t.Error("attempt span is not a child of the server span")
		}
	}
	if states[1] != AttemptRetried || states[2] != AttemptWon {
		t.Errorf("attempt outcomes %v, want 1 retried and 2 won", states)
	}
}

func TestTraceHedgeLoserCancelled(t *testing.T) {
	tp, rec := traced(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := countedUpstream(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	fast := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("fast"))
	})
	hedge := &config.Hedge{After: "20ms", BudgetRatio: 1}
	p, _ := resProxy(t, []string{slow.URL, fast.URL}, config.Route{Hedge: hedge}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	if resp, body := get(t, front, "/h"); resp.StatusCode != http.StatusOK || body != "fast" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	spans := waitSpans(t, rec, 3)
	srv := byKind(spans, trace.SpanKindServer)[0]
	if !hasEvent(srv, "hedge") {
		t.Error("no hedge event on the server span")
	}
	var won, cancelled int
	for _, c := range byKind(spans, trace.SpanKindClient) {
		st := attr(c, AttrAttemptState)
		h := attr(c, AttrHedge)
		switch {
		case st.AsString() == AttemptWon && h.AsBool():
			won++
		case st.AsString() == AttemptCancelled && !h.AsBool():
			cancelled++
		}
	}
	if won != 1 || cancelled != 1 {
		t.Errorf("want the hedge won and the first attempt cancelled, got won=%d cancelled=%d", won, cancelled)
	}
}

// The capture entry's trace ID is the server span's.
func TestTraceIDInCaptureMatchesSpan(t *testing.T) {
	tp, rec := traced(t)
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(up.Close)
	sink := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, TracerProvider: tp, Stages: Stages{Capture: Capture(sink, 64)}})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	get(t, front, "/c")
	spans := waitSpans(t, rec, 2)
	e := sink.first(t)
	if want := byKind(spans, trace.SpanKindServer)[0].SpanContext().TraceID().String(); e.TraceID != want {
		t.Errorf("capture trace_id %q, want %q", e.TraceID, want)
	}
}

// Retries and hedges are counted in the route's statistics.
func TestRetriesAndHedgesCountedInStats(t *testing.T) {
	st := stats.New()
	failing := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ok := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {})
	p, _ := resProxy(t, []string{failing.URL, ok.URL}, config.Route{Retry: retry503}, Options{Stats: st})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	get(t, front, "/r")

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := countedUpstream(t, func(_ int64, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	hp, _ := resProxy(t, []string{slow.URL, ok.URL}, config.Route{Hedge: &config.Hedge{After: "20ms", BudgetRatio: 1}}, Options{Stats: st})
	hfront := httptest.NewServer(hp.Handler())
	t.Cleanup(hfront.Close)
	get(t, hfront, "/h")

	deadline := time.Now().Add(3 * time.Second)
	for {
		s := st.Snapshot("/", 2*time.Second).Stages
		if s.Retries == 1 && s.Hedges == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stages %+v, want one retry and one hedge", s)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The capture entry lists the faults injected into the exchange.
func TestCaptureRecordsFaults(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(up.Close)
	faulty := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			NoteFault(r.Context(), "delay")
			next.ServeHTTP(w, r)
		})
	}
	sink := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(sink, 64), Faults: faulty}})
	front := httptest.NewServer(p.Handler())
	t.Cleanup(front.Close)
	get(t, front, "/f")
	if e := sink.first(t); e.Fault != "delay" {
		t.Errorf("capture fault %q, want delay", e.Fault)
	}
}

func TestTraceCutResponse(t *testing.T) {
	for name, rule := range map[string]config.Route{"plain": {}, "retry": {Retry: retry503}} {
		t.Run(name, func(t *testing.T) {
			tp, rec := traced(t)
			p := routeProxy(t, cutUpstream(t, cutChunked), rule, Options{Tracing: true, TracerProvider: tp})
			watch := &abortWatch{h: p.Handler()}
			front := httptest.NewServer(watch)
			defer front.Close()
			resp, err := front.Client().Get(front.URL + "/x")
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err == nil {
				t.Error("the cut response ended cleanly")
			}
			spans := waitSpans(t, rec, 2)
			servers, clients := byKind(spans, trace.SpanKindServer), byKind(spans, trace.SpanKindClient)
			if len(servers) != 1 || len(clients) != 1 {
				t.Fatalf("want one server and one client span, got %d and %d", len(servers), len(clients))
			}
			srv, cli := servers[0], clients[0]
			if v := attr(srv, AttrOutcome); v.AsString() != OutcomeCut {
				t.Errorf("server outcome %q, want %q", v.AsString(), OutcomeCut)
			}
			if v := attr(srv, "http.response.status_code"); v.AsInt64() != http.StatusBadGateway {
				t.Errorf("server status %d, want the recorded 502", v.AsInt64())
			}
			if srv.Status().Code != codes.Error || cli.Status().Code != codes.Error {
				t.Errorf("span status server %v client %v, want both errors", srv.Status(), cli.Status())
			}
			// The tracing wrapper keeps Hijack: the connection is taken over.
			if h, n := watch.hijacks.Load(), watch.panics.Load(); h != 1 || n != 0 {
				t.Errorf("%d hijacks and %d panics, want one hijack and no panic", h, n)
			}
		})
	}
}

func TestTraceCutByClientIsError(t *testing.T) {
	traceCutByClient(t)
}

// The stalled read fails inside net/http, which cancels the request context
// before the error reaches the proxy's body reader. However long that takes,
// the cut is still the client's stalled body (408), not a client that left.
func TestTraceCutByClientSlowReadError(t *testing.T) {
	testHookBodyReadError = func() { time.Sleep(100 * time.Millisecond) }
	t.Cleanup(func() { testHookBodyReadError = nil })
	traceCutByClient(t)
}

func traceCutByClient(t *testing.T) {
	t.Helper()
	// A cut caused by the client's body is recorded as 408, not a 5xx: the
	// span is still marked failed.
	tp, rec := traced(t)
	p := routeProxy(t, earlyAnswer(t), config.Route{BodyTimeout: 100 * time.Millisecond}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	if _, _, err := stalledUpload(t, front.Listener.Addr().String()); err == nil {
		t.Error("the cut response ended cleanly")
	}
	servers := byKind(waitSpans(t, rec, 2), trace.SpanKindServer)
	if len(servers) != 1 {
		t.Fatalf("want one server span, got %d", len(servers))
	}
	srv := servers[0]
	if v := attr(srv, AttrOutcome); v.AsString() != OutcomeCut {
		t.Errorf("outcome %q, want %q", v.AsString(), OutcomeCut)
	}
	if v := attr(srv, "http.response.status_code"); v.AsInt64() != http.StatusRequestTimeout {
		t.Errorf("status %d, want the recorded 408", v.AsInt64())
	}
	if srv.Status().Code != codes.Error {
		t.Errorf("span status %v, want an error", srv.Status())
	}
}

// Client-chosen strings are cut before they become span attributes, so one
// request cannot make a span hold its whole head until export.
func TestSpanAttributesBounded(t *testing.T) {
	tp, rec := traced(t) // SDK defaults: no attribute length limit of its own
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, TracerProvider: tp})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	big := strings.Repeat("A", 100<<10)
	req, err := http.NewRequest(http.MethodGet, front.URL+"/"+big, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", big)
	req.Host = "h" + strings.Repeat("x", 100<<10)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	total := 0
	for _, s := range waitSpans(t, rec, 2) {
		n := 0
		for _, kv := range s.Attributes() {
			v := kv.Value.String()
			if len(v) > MaxSpanAttrLen {
				t.Errorf("%s span: %s is %d bytes, want at most %d", s.SpanKind(), kv.Key, len(v), MaxSpanAttrLen)
			}
			n += len(v)
		}
		total += n
	}
	t.Logf("one request with a %d-byte path, Host and User-Agent: %d bytes of span attributes", len(big), total)
	if total > 16<<10 {
		t.Errorf("spans of one request hold %d attribute bytes, want at most 16 KiB", total)
	}

	// An upstream error quoting the long URL is cut too (the exception
	// event and the status description).
	tp2, rec2 := traced(t)
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()
	p2 := routeProxy(t, downURL, config.Route{}, Options{Tracing: true, TracerProvider: tp2})
	front2 := httptest.NewServer(p2.Handler())
	defer front2.Close()
	resp, err = http.Get(front2.URL + "/" + big)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	events := 0
	for _, s := range waitSpans(t, rec2, 2) {
		if len(s.Status().Description) > MaxSpanAttrLen {
			t.Errorf("%s span: status description is %d bytes", s.SpanKind(), len(s.Status().Description))
		}
		for _, e := range s.Events() {
			events++
			for _, kv := range e.Attributes {
				if n := len(kv.Value.String()); n > MaxSpanAttrLen {
					t.Errorf("%s span: event %s attribute %s is %d bytes", s.SpanKind(), e.Name, kv.Key, n)
				}
			}
		}
	}
	if events == 0 {
		t.Error("no exception event recorded for the upstream error")
	}
}

func TestTruncateAttr(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"abc", 3, "abc"},
		{"abcd", 3, "abc"},
		{"aé", 2, "a"}, // never cut inside a character
		{"", 3, ""},
	} {
		if got := truncateAttr(c.in, c.max); got != c.want {
			t.Errorf("truncateAttr(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}
