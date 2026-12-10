// Package policy turns a route's rate_limit, breaker and faults rules into
// per-route state and the chain stages that enforce them.
//
// The state is built by Builder.Build while the proxy compiles a routing
// table (it implements proxy.Policies), so it lives in the compiled Route and
// is swapped atomically with the rule set. When a route keeps its ID and its
// policy settings across a reload, its limiter and breaker are carried over
// unchanged: counters, tokens and the breaker state survive the reload.
// Faults hold no state and are compiled afresh with every table, so a rule
// change switches them on or off for the next request.
package policy

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"

	"github.com/ayberkaarda/chokepoint/engine/internal/breaker"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/faults"
	"github.com/ayberkaarda/chokepoint/engine/internal/limiter"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// Response headers set by the rate limiter.
const (
	HeaderLimit      = "X-RateLimit-Limit"
	HeaderRemaining  = "X-RateLimit-Remaining"
	HeaderReset      = "X-RateLimit-Reset"
	HeaderRetryAfter = "Retry-After"
)

// errorLogEvery bounds how often backend failures are logged.
const errorLogEvery = 10 * time.Second

// Options configure a Builder.
type Options struct {
	// Redis backs sliding_window limits. When nil those routes fall back to a
	// local token bucket (per replica) and a warning is logged.
	Redis redis.Scripter
	// RedisTimeout bounds each Redis call (default limiter.DefaultBackendTimeout).
	RedisTimeout time.Duration
	Metrics      *telemetry.PolicyMetrics
	Log          *slog.Logger
	// Clock drives the local token buckets; nil uses the wall clock.
	Clock limiter.Clock
	// BreakerOptions are passed to every breaker.New (tests inject a clock).
	BreakerOptions []breaker.Option
	// Rand drives fault injection; nil uses faults.DefaultRand.
	Rand faults.Rand
}

// Builder builds per-route policy state and provides the chain stages.
type Builder struct {
	opts       Options
	lastErrLog atomic.Int64 // UnixNano of the last backend error log line
	suppressed atomic.Int64 // backend errors not logged since then
	live       sync.Map     // route ID -> liveBreaker, for the state gauge
}

type liveBreaker struct {
	name string
	br   *breaker.Breaker
}

// New returns a Builder.
func New(opts Options) *Builder {
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	if opts.Rand == nil {
		opts.Rand = faults.DefaultRand
	}
	b := &Builder{opts: opts}
	opts.Metrics.SetBreakerStates(func(yield func(string, int64)) {
		b.live.Range(func(_, v any) bool {
			lb := v.(liveBreaker)
			yield(lb.name, int64(lb.br.State()))
			return true
		})
	})
	return b
}

// Stages returns the limiter, breaker and fault chain stages.
func (b *Builder) Stages() proxy.Stages {
	return proxy.Stages{Limiter: b.limit, Breaker: b.guard, Faults: b.inject}
}

// Route is the policy state of one compiled route.
type Route struct {
	limiter    limiter.Limiter
	rateCfg    config.RateLimit
	key        func(*http.Request) string
	breaker    *breaker.Breaker
	breakerCfg config.Breaker
	bodyBudget *proxy.BodyBudget // read-ahead of probe bodies (see guard)
	faults     *faults.Set
}

// Limiter returns the route's limiter, or nil.
func (r *Route) Limiter() limiter.Limiter { return r.limiter }

// Breaker returns the route's breaker, or nil.
func (r *Route) Breaker() *breaker.Breaker { return r.breaker }

// Faults returns the route's compiled faults, or nil.
func (r *Route) Faults() *faults.Set { return r.faults }

// Build implements proxy.Policies.
func (b *Builder) Build(rt, prev *proxy.Route) any {
	rule := rt.Rule
	if rule == nil || (rule.RateLimit == nil && rule.Breaker == nil && len(rule.Faults) == 0) {
		b.live.Delete(rt.ID())
		return nil
	}
	var old *Route
	if prev != nil {
		old, _ = prev.Policy.(*Route)
	}
	st := &Route{faults: faults.Compile(rule.Faults)}
	if rl := rule.RateLimit; rl != nil {
		st.rateCfg = *rl
		st.key = keyFunc(rl.Key)
		if old != nil && old.limiter != nil && old.rateCfg == *rl {
			st.limiter = old.limiter
		} else {
			st.limiter = b.newLimiter(rt, *rl)
		}
	}
	if bc := rule.Breaker; bc != nil {
		st.breakerCfg = *bc
		if old != nil && old.breaker != nil && old.breakerCfg == *bc {
			st.breaker, st.bodyBudget = old.breaker, old.bodyBudget
		} else {
			st.breaker, st.bodyBudget = b.newBreaker(rt.Name, *bc), proxy.NewBodyBudget(0)
		}
		b.live.Store(rt.ID(), liveBreaker{name: rt.Name, br: st.breaker})
	} else {
		b.live.Delete(rt.ID())
	}
	return st
}

// BreakerState reports the circuit breaker of the route labelled name: its
// state (closed, open or half_open) and, while open, the time until it lets
// probes through (whole seconds, as in Retry-After). ok is false when the
// route has no breaker. Two routes that share a label (same prefix, other
// methods) report whichever is found first.
func (b *Builder) BreakerState(name string) (state string, retryIn time.Duration, ok bool) {
	b.live.Range(func(_, v any) bool {
		lb := v.(liveBreaker)
		if lb.name != name {
			return true
		}
		st := lb.br.State()
		state, ok = st.String(), true
		if st == breaker.Open {
			retryIn = lb.br.RetryAfter()
		}
		return false
	})
	return state, retryIn, ok
}

// Retire implements proxy.Policies: a removed route stops being reported.
func (b *Builder) Retire(rt *proxy.Route) { b.live.Delete(rt.ID()) }

func (b *Builder) newLimiter(rt *proxy.Route, rl config.RateLimit) limiter.Limiter {
	if rl.Algo == config.AlgoSlidingWindow {
		if b.opts.Redis != nil {
			return limiter.NewSlidingWindowCounter(b.opts.Redis, rt.ID(), rl.Limit, rl.Window,
				limiter.WithTimeout(b.opts.RedisTimeout))
		}
		b.opts.Log.Warn("no Redis configured: sliding_window limit enforced per replica with a local token bucket",
			"route", rt.Name)
	}
	if rl.Key == "" {
		return limiter.NewTokenBucket(rl.Limit, rl.Window, b.opts.Clock)
	}
	return limiter.NewKeyedTokenBucket(rl.Limit, rl.Window, 0, b.opts.Clock)
}

func (b *Builder) newBreaker(route string, cfg config.Breaker) *breaker.Breaker {
	opts := append([]breaker.Option{}, b.opts.BreakerOptions...)
	opts = append(opts, breaker.OnStateChange(func(from, to breaker.State) {
		b.opts.Log.Info("circuit breaker", "route", route, "from", from.String(), "to", to.String())
	}))
	return breaker.New(cfg, opts...)
}

// keyFunc returns the request-to-bucket-key function for a rate_limit key
// selector. Keys are prefixed with their kind so that changing the selector
// never mixes values of different kinds. "ip" uses the connection's peer
// address, not X-Forwarded-For, which a client can forge; IPv6 addresses are
// reduced to their /64, the block a single client usually controls. Requests
// without the selected header share one bucket.
func keyFunc(sel string) func(*http.Request) string {
	switch sel {
	case "":
		return func(*http.Request) string { return "" }
	case "ip":
		return func(r *http.Request) string { return ipKey(r.RemoteAddr) }
	}
	name := http.CanonicalHeaderKey(strings.TrimPrefix(sel, "header:"))
	return func(r *http.Request) string { return "h:" + r.Header.Get(name) }
}

func ipKey(remote string) string {
	ap, err := netip.ParseAddrPort(remote)
	if err != nil {
		host, _, err := net.SplitHostPort(remote)
		if err != nil {
			host = remote
		}
		return "ip:" + host
	}
	addr := ap.Addr().Unmap()
	if addr.Is6() {
		p, _ := addr.WithZone("").Prefix(64)
		return "ip6:" + p.String()
	}
	return "ip:" + addr.String()
}

func stateFrom(r *http.Request) *Route {
	rt := proxy.RouteFrom(r.Context())
	if rt == nil {
		return nil
	}
	st, _ := rt.Policy.(*Route)
	return st
}

// limit is the rate limiter stage: 429 with Retry-After when the route's
// limit is exhausted, X-RateLimit-* headers on every decided response (they
// replace any the upstream sent). When Redis cannot decide, the limiter's
// local fallback does; the failure is counted and logged.
func (b *Builder) limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stateFrom(r)
		if st == nil || st.limiter == nil {
			next.ServeHTTP(w, r)
			return
		}
		d, err := st.limiter.Allow(r.Context(), st.key(r))
		if err != nil {
			if r.Context().Err() != nil {
				return // the client is gone; observe records 499
			}
			b.backendError(r.Context(), proxy.RouteFrom(r.Context()).Name, err)
			proxy.SpanEvent(r.Context(), "rate_limit.backend_error")
		}
		if !d.Allowed {
			setRateHeaders(w.Header(), d)
			b.opts.Metrics.Rejected(r.Context(), proxy.RouteFrom(r.Context()).Name)
			proxy.SetOutcome(r.Context(), proxy.OutcomeRateLimited)
			proxy.SpanEvent(r.Context(), "rate_limit.rejected",
				attribute.Int("limit", d.Limit), attribute.Int64("retry_after_ms", d.RetryAfter.Milliseconds()))
			w.Header().Set(HeaderRetryAfter, strconv.FormatInt(max(ceilSeconds(d.RetryAfter), 1), 10))
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(&rateWriter{ResponseWriter: w, d: d}, r)
	})
}

func setRateHeaders(h http.Header, d limiter.Decision) {
	h.Set(HeaderLimit, strconv.Itoa(d.Limit))
	h.Set(HeaderRemaining, strconv.Itoa(d.Remaining))
	h.Set(HeaderReset, strconv.FormatInt(ceilSeconds(d.Reset), 10))
}

// rateWriter sets the X-RateLimit-* headers when the response header is
// written, after the upstream's headers were copied, so the proxy's values
// replace any the upstream sent instead of being duplicated.
type rateWriter struct {
	http.ResponseWriter
	d    limiter.Decision
	done bool
}

func (w *rateWriter) WriteHeader(code int) {
	if !w.done && code >= 200 {
		w.done = true
		setRateHeaders(w.Header(), w.d)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *rateWriter) Write(p []byte) (int, error) {
	if !w.done {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *rateWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (b *Builder) backendError(ctx context.Context, route string, err error) {
	b.opts.Metrics.BackendError(ctx)
	now := time.Now().UnixNano()
	last := b.lastErrLog.Load()
	if now-last < int64(errorLogEvery) || !b.lastErrLog.CompareAndSwap(last, now) {
		b.suppressed.Add(1)
		return
	}
	b.opts.Log.Warn("rate limit backend failed, limit enforced per replica until it recovers",
		"route", route, "err", err, "suppressed", b.suppressed.Swap(0))
}

// guard is the circuit breaker stage: 503 with Retry-After while the route's
// breaker is open (the upstream is not contacted), otherwise it forwards and
// reports the outcome as soon as the response status is known, so a long
// stream or tunnel never holds a half-open probe slot for its lifetime.
//
// A failure is a 5xx answer caused by the upstream, whether the upstream sent
// it or the proxy generated it (502, 504). 4xx answers and protocol switches
// are successes. Faults are injected after this stage, so an injected 5xx
// and a connection closed by a drop fault are failures too. Requests that
// end without a status (the client went away, 499, or the handler panicked)
// and answers the proxy produced for reasons of its own (503 shutting down,
// 500 connection cannot be upgraded, 408 stalled or 400 malformed request
// body) are ignored: they free their slot but are not counted. A response
// whose upstream body fails after the status was relayed (proxy.ResponseCut)
// turns its success into a failure once the handler returns; one cut by the
// client's own body (also a LocalRefusal) does not.
func (b *Builder) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stateFrom(r)
		if st == nil || st.breaker == nil {
			next.ServeHTTP(w, r)
			return
		}
		// A half-open probe should be a request whose outcome its client
		// cannot delay: one without a body, or whose body (of known length up
		// to proxy.MaxReplayBody, within the route's read-ahead budget) has
		// been read here first. A client that trickles its upload then waits
		// outside the probe slots instead of holding them. A request whose
		// body streams is a probe only as a last resort (no eligible probe
		// for open_for), one at a time and with a deadline (AllowStreamed),
		// so a route that only receives such uploads still recovers.
		var (
			done func(breaker.Outcome)
			ok   bool
		)
		if !st.breaker.WantsProbe() {
			// Closed: the body streams as usual. Open: refused below without
			// reading anything.
			done, ok = st.breaker.AllowProbe(r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0)
		} else {
			var release func()
			var bs proxy.BodyState
			r, release, bs = proxy.BufferBody(w, r, st.bodyBudget)
			defer release()
			switch bs {
			case proxy.BodyFailed:
				return
			case proxy.BodyStreamed:
				var hold time.Duration
				if rt := proxy.RouteFrom(r.Context()); rt != nil {
					hold = rt.Timeout
				}
				done, ok = st.breaker.AllowStreamed(hold)
			default:
				done, ok = st.breaker.AllowProbe(true)
			}
		}
		if !ok {
			proxy.SetOutcome(r.Context(), proxy.OutcomeBreakerOpen)
			proxy.SpanEvent(r.Context(), "breaker.rejected", attribute.String("state", st.breaker.State().String()))
			w.Header().Set(HeaderRetryAfter, strconv.FormatInt(max(ceilSeconds(st.breaker.RetryAfter()), 1), 10))
			http.Error(w, "circuit open", http.StatusServiceUnavailable)
			return
		}
		if proxy.Traced(r.Context()) {
			if state := st.breaker.State(); state != breaker.Closed {
				proxy.SpanEvent(r.Context(), "breaker.probe", attribute.String("state", state.String()))
			}
		}
		bw := &breakerWriter{ResponseWriter: w, ctx: r.Context(), done: done}
		// Deferred so that a panicking handler (http.ErrAbortHandler) still
		// frees a half-open probe slot. A drop fault ends without a status
		// and counts as a failure.
		defer func() {
			if proxy.Dropped(r.Context()) {
				bw.settle(breaker.Failure)
			}
			bw.settle(breaker.Ignore)
			if proxy.ResponseCut(r.Context()) && !proxy.LocalRefusal(r.Context()) {
				bw.done(breaker.LateFailure) // amends a success; ignored otherwise
			}
		}()
		next.ServeHTTP(bw, r)
	})
}

// inject is the fault stage. It runs inside the breaker and the capture tap:
// an injected 5xx or drop is a breaker failure like one from the upstream,
// and an injected answer is captured. Requests the breaker or the limiter
// refused never reach it.
func (b *Builder) inject(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stateFrom(r)
		if st == nil || st.faults == nil {
			next.ServeHTTP(w, r)
			return
		}
		name := proxy.RouteFrom(r.Context()).Name
		st.faults.Serve(w, r, next, b.opts.Rand, func(ctx context.Context, k faults.Kind) {
			b.opts.Metrics.FaultInjected(ctx, name, k.String())
			proxy.NoteFault(ctx, k.String())
		})
	})
}

func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Second - 1) / time.Second)
}

// breakerWriter reports the breaker outcome when the response status is
// written (or the connection is hijacked for a protocol switch).
type breakerWriter struct {
	http.ResponseWriter
	ctx     context.Context
	done    func(breaker.Outcome)
	settled bool
}

func (w *breakerWriter) settle(o breaker.Outcome) {
	if !w.settled {
		w.settled = true
		w.done(o)
	}
}

func (w *breakerWriter) status(code int) {
	switch {
	case proxy.LocalRefusal(w.ctx):
		w.settle(breaker.Ignore)
	case code < 500:
		w.settle(breaker.Success)
	default:
		w.settle(breaker.Failure)
	}
}

func (w *breakerWriter) WriteHeader(code int) {
	if code >= 200 {
		w.status(code)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *breakerWriter) Write(p []byte) (int, error) {
	w.status(http.StatusOK)
	return w.ResponseWriter.Write(p)
}

// Hijack takes over the connection for a protocol switch (101): the upstream
// answered, so the request counts as a success. A drop fault hijacks the
// connection to close it: that is a failure.
func (w *breakerWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	switch {
	case err != nil:
	case proxy.Dropped(w.ctx):
		w.settle(breaker.Failure)
	default:
		w.settle(breaker.Success)
	}
	return c, brw, err
}

func (w *breakerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
