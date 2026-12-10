package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// Outcomes of a request, recorded on its server span as chokepoint.outcome.
const (
	OutcomeForwarded     = "forwarded"      // the upstream's answer was relayed
	OutcomeUpgraded      = "upgraded"       // a protocol switch was relayed
	OutcomeRateLimited   = "rate_limited"   // 429 from the rate limiter
	OutcomeBreakerOpen   = "breaker_open"   // 503 from an open circuit breaker
	OutcomeFaultStatus   = "fault_status"   // a status fault answered
	OutcomeFaultDrop     = "fault_drop"     // a drop fault closed the connection
	OutcomeNoRoute       = "no_route"       // 404, nothing matched
	OutcomeInvalidPath   = "invalid_path"   // 400, dot segments in the path
	OutcomeUpstreamError = "upstream_error" // 502 or 504, forwarding failed
	OutcomeClientGone    = "client_gone"    // the client left first (499)
	OutcomeRefused       = "refused"        // the proxy refused for a reason of its own
	OutcomeCut           = "cut"            // the answer broke off after its status was relayed
)

// Span attribute keys set by the proxy. Standard keys (http.route,
// http.request.method, server.address, http.response.status_code, url.full)
// follow the OpenTelemetry semantic conventions.
const (
	AttrRoute        = attribute.Key("chokepoint.route")
	AttrUpstream     = attribute.Key("chokepoint.upstream")
	AttrAttempts     = attribute.Key("chokepoint.attempts")
	AttrOutcome      = attribute.Key("chokepoint.outcome")
	AttrStatus       = attribute.Key("chokepoint.status") // the recorded status (499 and 444 are never sent)
	AttrFaults       = attribute.Key("chokepoint.faults")
	AttrAttempt      = attribute.Key("chokepoint.attempt")         // client span: 1 for the first attempt
	AttrHedge        = attribute.Key("chokepoint.hedge")           // client span: a hedged copy
	AttrAttemptState = attribute.Key("chokepoint.attempt.outcome") // client span: see attempt outcomes
)

// Attempt outcomes on a client span (chokepoint.attempt.outcome).
const (
	AttemptWon       = "won"       // its answer went to the client
	AttemptRetried   = "retried"   // its answer was retryable and a retry followed
	AttemptLost      = "lost"      // it finished, but another attempt's answer was used
	AttemptCancelled = "cancelled" // still in flight when another attempt won
)

// standardMethods are the methods used verbatim in span names; any other
// token becomes OTHER, so a client cannot mint a span name per request.
var standardMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true, "DELETE": true,
	"CONNECT": true, "OPTIONS": true, "TRACE": true, "PATCH": true,
}

// spanMethod is the method as used in a span name.
func spanMethod(m string) string {
	if standardMethods[m] {
		return m
	}
	return "OTHER"
}

// methodAttrs are the method attributes of a span (OpenTelemetry semantic
// conventions: _OTHER plus the original for a non-standard method).
func methodAttrs(m string) []attribute.KeyValue {
	if standardMethods[m] {
		return []attribute.KeyValue{attribute.String("http.request.method", m)}
	}
	return []attribute.KeyValue{
		attribute.String("http.request.method", "_OTHER"),
		attribute.String("http.request.method_original", m),
	}
}

func cancelReason(ctx context.Context) string {
	if errors.Is(context.Cause(ctx), errDiscarded) {
		return "discarded"
	}
	return "client_gone"
}

// propagator injects the W3C traceparent of each upstream attempt.
var propagator propagation.TextMapPropagator = propagation.TraceContext{}

// SpanEvent adds an event to the server span of the request carrying ctx,
// when that span is recording. It costs one context lookup otherwise.
func SpanEvent(ctx context.Context, name string, kv ...attribute.KeyValue) {
	if s := trace.SpanFromContext(ctx); s.IsRecording() {
		s.AddEvent(name, trace.WithAttributes(kv...))
	}
}

// Traced reports whether the request carrying ctx has a recording span, so
// that callers can skip work done only for the trace.
func Traced(ctx context.Context) bool { return trace.SpanFromContext(ctx).IsRecording() }

// SetOutcome records why the proxy answered the request carrying ctx itself
// (OutcomeRateLimited, OutcomeBreakerOpen, OutcomeFaultStatus,
// OutcomeFaultDrop); the server span reports it as chokepoint.outcome.
// It also counts the limiter and breaker refusals in the route's
// statistics (stages.limited, stages.shed).
func SetOutcome(ctx context.Context, outcome string) {
	ex := exchangeFrom(ctx)
	if ex == nil {
		return
	}
	ex.outcome = outcome
	switch outcome {
	case OutcomeRateLimited:
		ex.note(stats.StageLimited)
	case OutcomeBreakerOpen:
		ex.note(stats.StageShed)
	}
}

func (ex *exchange) note(st stats.Stage) {
	if ex.notes != nil && ex.route != nil {
		ex.notes.Note(ex.route.Name, st)
	}
}

// NoteFault records a fault of kind injected into the request carrying ctx;
// the server span lists them in chokepoint.faults and gets one event each.
func NoteFault(ctx context.Context, kind string) {
	ex := exchangeFrom(ctx)
	if ex == nil {
		return
	}
	ex.faults = append(ex.faults, kind)
	switch kind {
	case "delay":
		ex.note(stats.StageFaultDelay)
	case "status":
		ex.outcome = OutcomeFaultStatus
		ex.note(stats.StageFaultStatus)
	case "drop":
		ex.outcome = OutcomeFaultDrop
		ex.note(stats.StageFaultDrop)
	}
	SpanEvent(ctx, "fault.injected", attribute.String("type", kind))
}

// traced starts the server span of every request, continuing the caller's
// W3C trace when the request carries a traceparent. The span is named and
// completed by observe (finishServerSpan), which knows the route and how
// the request ended. It is a lighter replacement for the generic HTTP
// instrumentation: no wrapped body or writer and no metrics of its own (the
// proxy records its own request metrics).
func (p *Proxy) traced(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		kv := append(make([]attribute.KeyValue, 0, 8), methodAttrs(r.Method)...)
		kv = append(kv,
			attribute.String("url.path", truncateAttr(r.URL.EscapedPath(), MaxSpanAttrLen)),
			attribute.String("server.address", truncateAttr(r.Host, MaxSpanAttrLen)),
			attribute.String("network.protocol.version", protoVersion(r)),
		)
		if r.TLS != nil {
			kv = append(kv, attribute.String("url.scheme", "https"))
		} else {
			kv = append(kv, attribute.String("url.scheme", "http"))
		}
		if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			kv = append(kv, attribute.String("client.address", ip))
		}
		if ua := r.UserAgent(); ua != "" {
			kv = append(kv, attribute.String("user_agent.original", truncateAttr(ua, MaxSpanAttrLen)))
		}
		ctx, span := p.tracer.Start(ctx, spanMethod(r.Method)+" proxy", trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(kv...))
		defer span.End()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// MaxSpanAttrLen is the most bytes of a client-chosen string (path, Host,
// User-Agent) the proxy puts in a span attribute. It matches the limit the
// telemetry package sets on its tracer provider, and also holds for a
// provider passed in Options.TracerProvider.
const MaxSpanAttrLen = 1024

// truncateAttr cuts s to at most n bytes, never inside a UTF-8 character.
func truncateAttr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// recordError adds the exception event span.RecordError would, with the
// message cut to MaxSpanAttrLen bytes (an error can quote the request URL, and
// the SDK limits do not shorten event attributes), and returns that message.
func recordError(span trace.Span, err error) string {
	msg := truncateAttr(err.Error(), MaxSpanAttrLen)
	span.AddEvent("exception", trace.WithAttributes(
		attribute.String("exception.type", errorType(err)),
		attribute.String("exception.message", msg),
	))
	return msg
}

// errorType names the type of err as span.RecordError does.
func errorType(err error) string {
	t := reflect.TypeOf(err)
	if t.PkgPath() == "" && t.Name() == "" {
		return t.String()
	}
	return t.PkgPath() + "." + t.Name()
}

func protoVersion(r *http.Request) string {
	switch {
	case r.ProtoMajor == 1 && r.ProtoMinor == 1:
		return "1.1"
	case r.ProtoMajor == 2:
		return "2"
	case r.ProtoMajor == 1 && r.ProtoMinor == 0:
		return "1.0"
	}
	return strconv.Itoa(r.ProtoMajor) + "." + strconv.Itoa(r.ProtoMinor)
}

// finishServerSpan names the server span after the matched route and
// records how the request ended. Called by observe; a no-op when the span
// is not recording (tracing off or not sampled).
func finishServerSpan(r *http.Request, ex *exchange, route string, code int) {
	s := trace.SpanFromContext(r.Context())
	if !s.IsRecording() {
		return
	}
	s.SetName(spanMethod(r.Method) + " " + route)
	kv := []attribute.KeyValue{
		attribute.String("http.route", route),
		AttrRoute.String(route),
		AttrOutcome.String(outcomeOf(ex, code)),
		AttrStatus.Int(code),
	}
	if up := upstreamLabel(ex); up != "" {
		kv = append(kv, AttrUpstream.String(up))
	}
	switch {
	case ex.attempts > 0:
		kv = append(kv, AttrAttempts.Int(ex.attempts))
	case ex.target != nil:
		kv = append(kv, AttrAttempts.Int(1))
	}
	if len(ex.faults) > 0 {
		kv = append(kv, AttrFaults.StringSlice(ex.faults))
	}
	if code != StatusClientClosedRequest && code != StatusDropped {
		// 499 and 444 are recorded, never sent.
		kv = append(kv, attribute.Int("http.response.status_code", code))
	}
	s.SetAttributes(kv...)
	if ex.err != nil && !ex.clientGone {
		recordError(s, ex.err)
	}
	switch {
	case ex.cut != 0:
		// The status was relayed, then the body broke off: an error whatever
		// its cause; the recorded status (502, or 408 or 400 for the client's
		// body) is the span's http.response.status_code.
		s.SetStatus(codes.Error, "response cut")
	case code >= 500 && code < 600:
		s.SetStatus(codes.Error, "")
	}
}

func outcomeOf(ex *exchange, code int) string {
	switch {
	case ex.outcome != "":
		return ex.outcome
	case ex.upgraded:
		return OutcomeUpgraded
	case ex.clientGone || code == StatusClientClosedRequest:
		return OutcomeClientGone
	case ex.cut != 0:
		return OutcomeCut
	case ex.local:
		return OutcomeRefused
	case ex.err != nil:
		return OutcomeUpstreamError
	case ex.route == nil && code == http.StatusBadRequest:
		return OutcomeInvalidPath
	case ex.route == nil:
		return OutcomeNoRoute
	}
	return OutcomeForwarded
}

// startClientSpan starts the client span of one upstream attempt and
// injects its traceparent into out's header, which must be the attempt's
// own. n numbers the attempt (1 for the first). It returns nil when tracing
// is off.
func (p *Proxy) startClientSpan(ctx context.Context, rt *Route, out *http.Request, n int, hedge bool) trace.Span {
	if p.tracer == nil {
		return nil
	}
	name := spanMethod(out.Method)
	// The upstream's name from the rules, or for an inline URL its scheme
	// and host: never the raw URL, which may carry credentials.
	if up := upstreamLabel(&exchange{route: rt, target: out.URL}); up != "" {
		name += " " + up
	}
	kv := append(make([]attribute.KeyValue, 0, 8), methodAttrs(out.Method)...)
	kv = append(kv,
		attribute.String("server.address", truncateAttr(out.URL.Hostname(), MaxSpanAttrLen)),
		// The query is left out: it may carry credentials.
		attribute.String("url.full", truncateAttr((&url.URL{Scheme: out.URL.Scheme, Host: out.URL.Host, Path: out.URL.Path, RawPath: out.URL.RawPath}).String(), MaxSpanAttrLen)),
		AttrAttempt.Int(n),
	)
	if _, port, err := net.SplitHostPort(out.URL.Host); err == nil {
		if v, err := strconv.Atoi(port); err == nil {
			kv = append(kv, attribute.Int("server.port", v))
		}
	}
	if hedge {
		kv = append(kv, AttrHedge.Bool(true))
	}
	sctx, span := p.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(kv...))
	// The client's tracestate goes upstream only as part of a trace context
	// the proxy accepted: Inject writes it back from the span context, which
	// holds it only when the inbound traceparent was valid.
	out.Header.Del("Tracestate")
	propagator.Inject(sctx, propagation.HeaderCarrier(out.Header))
	return span
}

// endClientSpan records an attempt's result on its span (nil when tracing
// is off) and ends it. ctx is the attempt's context, whose cause tells a
// route timeout from a cancellation; state is an attempt outcome or "".
func endClientSpan(span trace.Span, ctx context.Context, resp *http.Response, err error, state string) {
	if span == nil {
		return
	}
	if state != "" {
		span.SetAttributes(AttrAttemptState.String(state))
	}
	if err != nil && errors.Is(context.Cause(ctx), errUpstreamTimeout) {
		err = errUpstreamTimeout
	}
	switch {
	case state == AttemptCancelled:
		// Cancelled on purpose: not an error of the upstream.
	case errors.Is(err, context.Canceled):
		// The client left (or the attempt was discarded): not an error of
		// the upstream either; the span says so with an event.
		span.AddEvent("cancelled", trace.WithAttributes(attribute.String("reason", cancelReason(ctx))))
	case err != nil:
		span.SetStatus(codes.Error, recordError(span, err))
	case resp != nil:
		span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
		if resp.StatusCode >= 500 {
			span.SetStatus(codes.Error, "")
		}
	}
	span.End()
}
