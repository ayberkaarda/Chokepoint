// Package proxy is the data plane: a compiled routing table, an upstream pool
// per route and a forwarding loop, arranged as a middleware chain
//
//	observe → route match → limiter → breaker → capture tap → faults → forward
//
// The limiter, breaker, faults and capture stages are plugged in through
// Stages; per-route policy state is compiled with the table (Policies) so it
// is swapped together with the routes on reload.
package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// UnmatchedRoute labels requests that no route matched.
const UnmatchedRoute = "unmatched"

// StatusClientClosedRequest is recorded when the client goes away before the
// response is complete (the nginx convention); it is never sent on the wire.
const StatusClientClosedRequest = 499

// StatusDropped is recorded when a drop fault closed the client connection
// without an answer (the nginx convention for "no response"); it is never
// sent on the wire.
const StatusDropped = 444

// FaultHeader marks responses a fault stage acted on. Forwarding removes it
// from upstream responses, so only the proxy can set it.
const FaultHeader = "X-Chokepoint-Fault"

// AttemptsHeader is set on responses of routes with retry or hedge rules
// when more than one upstream attempt was sent for the request: its value is
// the number of attempts. Forwarding removes it from upstream responses.
const AttemptsHeader = "X-Chokepoint-Attempts"

// tracerName is the instrumentation scope of the proxy's spans.
const tracerName = "github.com/ayberkaarda/chokepoint/engine/internal/proxy"

// Default timeouts applied when neither the route nor Options set one.
const (
	DefaultUpstreamTimeout = 30 * time.Second
	DefaultBodyTimeout     = 30 * time.Second
)

// Proxy forwards requests according to the current rule set.
type Proxy struct {
	table     atomic.Pointer[Table]
	reload    sync.Mutex // serialises SetConfig so policy state carries over in order
	policies  Policies
	fallback  *url.URL
	defaults  Defaults
	transport http.RoundTripper
	idle      interface{ CloseIdleConnections() }
	metrics   *telemetry.RequestMetrics
	stats     Recorder
	notes     StageRecorder // nil when stats does not count stage decisions
	// upstreamLatency holds, per hedged route ID, the time to response
	// headers of upstream attempts: the source of percentile hedge delays.
	upstreamLatency *stats.Engine
	resMet          *telemetry.ResilienceMetrics
	log             *slog.Logger
	tracing         bool
	tracerProvider  trace.TracerProvider
	tracer          trace.Tracer // nil when tracing is off
	chain           http.Handler
	tunnels         tunnels
	// latencyMu orders hedge latency samples against the forgetting of
	// removed routes on reload (see recordLatency).
	latencyMu sync.RWMutex
	// replayBytes counts request bytes buffered for retries right now.
	replayBytes atomic.Int64
}

// Options configure a Proxy.
type Options struct {
	// Fallback receives requests that match no route; nil answers 404.
	Fallback *url.URL
	// Transport carries upstream requests; nil uses NewTransport().
	Transport http.RoundTripper
	Metrics   *telemetry.RequestMetrics
	// Stats, when set, receives every finished request (except upgraded
	// connections, whose lifetime is not a latency) under the same route
	// label as Metrics.
	Stats Recorder
	// Resilience records retries, hedges and budget refusals.
	Resilience *telemetry.ResilienceMetrics
	Log        *slog.Logger
	// UpstreamTimeout (upstream inactivity before response headers) and
	// BodyTimeout (idle gap while reading the request body) are the route
	// defaults; zero picks DefaultUpstreamTimeout and DefaultBodyTimeout,
	// negative disables (the transport's header ceiling still applies).
	UpstreamTimeout time.Duration
	BodyTimeout     time.Duration
	// Tracing records OpenTelemetry spans: a server span per request
	// (route, upstream, attempts and outcome as attributes, limiter, breaker,
	// fault, retry and hedge decisions as events) and a client span per
	// upstream attempt, whose W3C traceparent is sent to the upstream. Leave
	// it off when no exporter is configured: nothing is then traced and the
	// hot path pays nothing for it.
	Tracing bool
	// TracerProvider supplies the tracer when Tracing is set; nil uses the
	// global provider.
	TracerProvider trace.TracerProvider
	// Stages plugs policy middleware into the chain.
	Stages Stages
	// Policies, when set, builds per-route policy state (Route.Policy) each
	// time a table is compiled; the Stages read it with RouteFrom.
	Policies Policies
}

// Recorder receives one sample per finished request; the stats engine
// implements it.
type Recorder interface {
	Record(route string, status int, d time.Duration)
}

// StageRecorder counts the decisions of the chain stages per route (limiter
// and breaker refusals, injected faults, retries, hedges). When the Recorder
// in Options also implements it (stats.Engine does), the proxy reports them.
type StageRecorder interface {
	Note(route string, st stats.Stage)
}

// LatencySource reports a latency quantile of a route over a trailing
// window and the number of samples it is based on; stats.Engine implements
// it.
type LatencySource interface {
	Quantile(route string, window time.Duration, q float64) (time.Duration, int64)
}

// New builds a proxy serving cfg.
func New(cfg *config.Config, opts Options) *Proxy {
	if opts.Transport == nil {
		opts.Transport = NewTransport()
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	p := &Proxy{
		fallback: opts.Fallback,
		defaults: Defaults{
			Timeout:     timeoutOrDefault(opts.UpstreamTimeout, DefaultUpstreamTimeout),
			BodyTimeout: timeoutOrDefault(opts.BodyTimeout, DefaultBodyTimeout),
		},
		transport:       opts.Transport,
		metrics:         opts.Metrics,
		stats:           opts.Stats,
		notes:           stageRecorder(opts.Stats),
		upstreamLatency: stats.New(stats.WithHistory(hedgeWindow)),
		resMet:          opts.Resilience,
		log:             opts.Log,
		tracing:         opts.Tracing,
		policies:        opts.Policies,
	}
	if c, ok := opts.Transport.(interface{ CloseIdleConnections() }); ok {
		p.idle = c
	}
	if opts.Tracing {
		p.tracerProvider = opts.TracerProvider
		if p.tracerProvider == nil {
			p.tracerProvider = otel.GetTracerProvider()
		}
		p.tracer = p.tracerProvider.Tracer(tracerName)
	}
	p.table.Store(compile(cfg, p.fallback, p.defaults, p.policies, nil))
	p.chain = Chain(http.HandlerFunc(p.forward),
		p.observe,
		p.route,
		opts.Stages.Limiter,
		opts.Stages.Breaker,
		opts.Stages.Capture,
		opts.Stages.Faults,
	)
	return p
}

func stageRecorder(r Recorder) StageRecorder {
	if n, ok := r.(StageRecorder); ok {
		return n
	}
	return nil
}

// note counts a stage decision on route, when stats are recorded.
func (p *Proxy) note(route string, st stats.Stage) {
	if p.notes != nil {
		p.notes.Note(route, st)
	}
}

func timeoutOrDefault(v, def time.Duration) time.Duration {
	switch {
	case v < 0:
		return 0
	case v == 0:
		return def
	}
	return v
}

// Config returns the rule set in force.
func (p *Proxy) Config() *config.Config { return p.table.Load().Config() }

// Table returns the compiled routing table in force.
func (p *Proxy) Table() *Table { return p.table.Load() }

// SetConfig compiles cfg and swaps it in atomically; in-flight requests keep
// the route (and the policy state) they already matched. Policy state of a
// route whose ID and policy settings are unchanged carries over.
func (p *Proxy) SetConfig(cfg *config.Config) {
	p.reload.Lock()
	defer p.reload.Unlock()
	prev := p.table.Load()
	next := compile(cfg, p.fallback, p.defaults, p.policies, prev)
	p.table.Store(next)
	p.latencyMu.Lock()
	defer p.latencyMu.Unlock()
	// Forget the hedge latency of routes that are gone.
	live := make(map[string]bool, len(next.routes))
	for _, rt := range next.routes {
		live[rt.ID()] = true
	}
	for _, rt := range prev.routes {
		if !live[rt.ID()] {
			p.upstreamLatency.Forget(rt.ID())
		}
	}
}

// Handler returns the data-plane handler, traced when Options.Tracing is set.
// The handler also implements Drain (see server.Drainer) so that graceful
// shutdown covers upgraded connections, which http.Server does not track.
func (p *Proxy) Handler() http.Handler {
	var h http.Handler = p
	if p.tracing {
		h = p.traced(p)
	}
	return drainHandler{Handler: h, p: p}
}

// ServeHTTP runs one request through the middleware chain.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) { p.chain.ServeHTTP(w, r) }

// CloseIdleConnections releases pooled upstream connections.
func (p *Proxy) CloseIdleConnections() {
	if p.idle != nil {
		p.idle.CloseIdleConnections()
	}
}

// Drain waits for upgraded (tunnelled) connections to finish. When ctx ends
// first it closes the remaining ones, waits for their goroutines and returns
// ctx's error.
func (p *Proxy) Drain(ctx context.Context) error { return p.tunnels.drain(ctx) }

type drainHandler struct {
	http.Handler
	p *Proxy
}

func (d drainHandler) Drain(ctx context.Context) error { return d.p.Drain(ctx) }
