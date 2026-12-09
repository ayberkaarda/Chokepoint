package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Middleware wraps a handler; the request path is a chain of them.
type Middleware func(http.Handler) http.Handler

// Stages are the policy slots between route match and forwarding, applied in
// field order. A nil stage passes requests through unchanged.
type Stages struct {
	Limiter Middleware
	Breaker Middleware
	Faults  Middleware
	// Capture wraps the forwarding step and so sees the upstream response.
	Capture Middleware
}

// Chain returns h wrapped so that mws run in the given order (mws[0] first).
// Nil entries are skipped.
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			h = mws[i](h)
		}
	}
	return h
}

// exchange is the per-request state shared by the chain stages.
type exchange struct {
	route      *Route
	upgraded   bool // the connection was hijacked for a protocol switch (101)
	clientGone bool // forwarding failed because the client went away
}

type exchangeKey struct{}

func exchangeFrom(ctx context.Context) *exchange {
	ex, _ := ctx.Value(exchangeKey{}).(*exchange)
	return ex
}

// RouteFrom returns the route matched for the request carrying ctx, or nil
// before route match has run or when nothing matched.
func RouteFrom(ctx context.Context) *Route {
	if ex := exchangeFrom(ctx); ex != nil {
		return ex.route
	}
	return nil
}

// observe is the outermost stage: it records the status, duration and route of
// every request once the rest of the chain is done.
func (p *Proxy) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ex := &exchange{}
		sw := &statusWriter{ResponseWriter: w}
		r = r.WithContext(context.WithValue(r.Context(), exchangeKey{}, ex))
		next.ServeHTTP(sw, r)

		code := sw.status()
		switch {
		case ex.upgraded:
			code = http.StatusSwitchingProtocols
		case ex.clientGone, sw.code == 0 && errors.Is(r.Context().Err(), context.Canceled):
			// Forwarding broke off because the client left, or nothing was
			// written before it did. A response that was delivered in full keeps
			// its status even if the client closed right after it.
			code = StatusClientClosedRequest
		}
		name := UnmatchedRoute
		if ex.route != nil {
			name = ex.route.Name
		}
		elapsed := time.Since(start)
		switch {
		case p.metrics == nil:
		case ex.upgraded:
			// A tunnel's lifetime is not a request latency: count it only.
			p.metrics.Count(r.Context(), name, code)
		default:
			p.metrics.Record(r.Context(), name, code, elapsed)
		}
		if p.log.Enabled(r.Context(), slog.LevelDebug) {
			p.log.DebugContext(r.Context(), "request", "method", r.Method, "path", r.URL.Path,
				"route", name, "code", code, "duration_ms", elapsed.Milliseconds())
		}
	})
}

// route matches the request against the table in force. It answers 400 for
// paths with dot segments and 404 when nothing (not even a fallback) applies.
func (p *Proxy) route(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasDotSegment(r.URL.EscapedPath()) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		rt := p.table.Load().Match(r.Method, r.URL.Path)
		if rt == nil {
			http.Error(w, "no route", http.StatusNotFound)
			return
		}
		if ex := exchangeFrom(r.Context()); ex != nil {
			ex.route = rt
		} else {
			// Entered without observe (a custom chain); carry the route anyway.
			r = r.WithContext(context.WithValue(r.Context(), exchangeKey{}, &exchange{route: rt}))
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) status() int {
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// markClientGone records that forwarding broke off because the client left.
func (ex *exchange) markClientGone() {
	if ex != nil {
		ex.clientGone = true
	}
}
