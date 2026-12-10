package loadgen

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TracedPerSecond caps the requests of a run that get a client span: at
// most this many per wall-clock second, the first ones of each second. A run
// at thousands of requests per second would otherwise flood the trace
// backend, and the sampled requests are enough to follow one through the
// proxy to the upstream.
const TracedPerSecond = 10

const tracerName = "github.com/ayberkaarda/chokepoint/engine/internal/loadgen"

// runTracer traces one run: a span for the whole run and a client span for
// a sample of its requests. Each sampled request is the root of its own
// trace (the proxy and the upstream continue it through traceparent) and
// links to the run span. A nil *runTracer traces nothing.
type runTracer struct {
	tracer trace.Tracer
	span   trace.Span
	link   trace.Link
	window atomic.Int64 // Unix second the count belongs to
	count  atomic.Int64
}

var propagator propagation.TextMapPropagator = propagation.TraceContext{}

func newRunTracer(tp trace.TracerProvider, id string, c *compiled) *runTracer {
	if tp == nil {
		return nil
	}
	t := &runTracer{tracer: tp.Tracer(tracerName)}
	kv := []attribute.KeyValue{
		attribute.String("chokepoint.run.id", id),
		attribute.String("http.request.method", c.method),
		attribute.String("url.path", c.sc.Path),
		attribute.Int("chokepoint.run.stages", len(c.sc.Stages)),
	}
	if c.sc.Name != "" {
		kv = append(kv, attribute.String("chokepoint.run.name", c.sc.Name))
	}
	if !c.self {
		kv = append(kv, attribute.String("chokepoint.run.target", c.sc.Target))
	}
	var ctx context.Context
	ctx, t.span = t.tracer.Start(context.Background(), "loadgen run", trace.WithAttributes(kv...))
	t.link = trace.LinkFromContext(ctx)
	return t
}

// phase records the start of phase i on the run span.
func (t *runTracer) phase(i int, model string) {
	if t != nil {
		t.span.AddEvent("phase", trace.WithAttributes(attribute.Int("index", i), attribute.String("model", model)))
	}
}

// end closes the run span with the run's totals.
func (t *runTracer) end(rep *Report) {
	if t == nil {
		return
	}
	if rep != nil {
		t.span.SetAttributes(
			attribute.String("chokepoint.run.status", rep.Status),
			attribute.Int64("chokepoint.run.sent", rep.Summary.Sent),
			attribute.Int64("chokepoint.run.responses", rep.Summary.Responses),
			attribute.Float64("chokepoint.run.achieved_rps", rep.Summary.AchievedRPS),
			attribute.Float64("chokepoint.run.error_rate", rep.Summary.ErrorRate),
		)
	}
	t.span.End()
}

// sample reports whether the next request gets a span.
func (t *runTracer) sample() bool {
	if t == nil {
		return false
	}
	now := time.Now().Unix()
	if w := t.window.Load(); w != now && t.window.CompareAndSwap(w, now) {
		t.count.Store(0)
	}
	return t.count.Add(1) <= TracedPerSecond
}

// start begins the client span of a sampled request and injects its
// traceparent into req's header; nil when the request is not sampled.
func (t *runTracer) start(req *http.Request, intended time.Time) trace.Span {
	if !t.sample() {
		return nil
	}
	ctx, span := t.tracer.Start(req.Context(), req.Method+" loadgen",
		trace.WithNewRoot(), trace.WithLinks(t.link), trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.request.method", req.Method),
			attribute.String("server.address", req.URL.Hostname()),
			attribute.String("url.path", req.URL.Path),
			attribute.Float64("chokepoint.loadgen.lag_ms", float64(time.Since(intended))/float64(time.Millisecond)),
		))
	propagator.Inject(ctx, propagation.HeaderCarrier(req.Header))
	return span
}

// finish ends a request's span (nil when it was not sampled).
func finishSpan(span trace.Span, status int, kind string) {
	if span == nil {
		return
	}
	if status > 0 {
		span.SetAttributes(attribute.Int("http.response.status_code", status))
	}
	switch {
	case kind != "":
		span.SetStatus(codes.Error, kind)
	case status >= 500:
		span.SetStatus(codes.Error, "")
	}
	span.End()
}
