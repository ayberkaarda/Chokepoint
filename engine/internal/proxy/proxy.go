// Package proxy is the data plane. In this skeleton it matches a route and
// forwards the request to the route's upstream; limiting, breaking and fault
// injection arrive with the full middleware chain.
package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// UnmatchedRoute labels requests that no route matched.
const UnmatchedRoute = "unmatched"

// StatusClientClosedRequest is recorded when the client goes away before the
// response is complete (the nginx convention); it is never sent on the wire.
const StatusClientClosedRequest = 499

// hopHeaders are connection-specific and never forwarded (RFC 9110 section 7.6.1).
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// Proxy forwards requests according to the current rule set.
type Proxy struct {
	cfg      atomic.Pointer[config.Config]
	fallback *url.URL
	client   *http.Client
	metrics  *telemetry.RequestMetrics
	log      *slog.Logger
}

// Options configure a Proxy.
type Options struct {
	// Fallback receives requests that match no route; nil answers 502.
	Fallback  *url.URL
	Transport http.RoundTripper
	Metrics   *telemetry.RequestMetrics
	Log       *slog.Logger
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
		client: &http.Client{
			Transport:     otelhttp.NewTransport(opts.Transport),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		metrics: opts.Metrics,
		log:     opts.Log,
	}
	p.cfg.Store(cfg)
	return p
}

// NewTransport returns the pooled upstream transport.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// Config returns the rule set in force.
func (p *Proxy) Config() *config.Config { return p.cfg.Load() }

// SetConfig swaps the rule set atomically; in-flight requests keep the old one.
func (p *Proxy) SetConfig(cfg *config.Config) { p.cfg.Store(cfg) }

// Handler returns the data-plane handler with tracing and metrics.
func (p *Proxy) Handler() http.Handler {
	return otelhttp.NewHandler(p, "proxy",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " proxy" }))
}

// CloseIdleConnections releases pooled upstream connections.
func (p *Proxy) CloseIdleConnections() { p.client.CloseIdleConnections() }

// ServeHTTP routes one request, forwards it and records its metrics.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	route, target := p.resolve(r)
	sw := &statusWriter{ResponseWriter: w}

	if target == nil {
		http.Error(sw, "no route", http.StatusBadGateway)
	} else {
		p.forward(sw, r, target)
	}

	code := sw.status()
	if errors.Is(r.Context().Err(), context.Canceled) {
		code = StatusClientClosedRequest
	}
	if p.metrics != nil {
		p.metrics.Record(r.Context(), route, code, time.Since(start))
	}
	p.log.DebugContext(r.Context(), "request", "method", r.Method, "path", r.URL.Path,
		"route", route, "code", code, "duration_ms", time.Since(start).Milliseconds())
}

func (p *Proxy) resolve(r *http.Request) (string, *url.URL) {
	cfg := p.cfg.Load()
	if cfg != nil {
		for i := range cfg.Routes {
			rt := &cfg.Routes[i]
			if !rt.Matches(r.Method, r.URL.Path) {
				continue
			}
			raw, ok := cfg.UpstreamURL(rt.Upstream)
			if !ok {
				return rt.Match.PathPrefix, nil
			}
			u, err := url.Parse(raw)
			if err != nil {
				return rt.Match.PathPrefix, nil
			}
			return rt.Match.PathPrefix, u
		}
	}
	return UnmatchedRoute, p.fallback
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, target *url.URL) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Scheme = target.Scheme
	out.URL.Host = target.Host
	out.URL.Path, out.URL.RawPath = joinURLPath(target, r.URL)
	out.Host = target.Host
	if r.ContentLength == 0 {
		out.Body = nil
	}
	out.Header = r.Header.Clone()
	removeHopHeaders(out.Header)
	// "TE: trailers" is the one hop-by-hop value that must reach the upstream.
	if headerHasToken(r.Header, "Te", "trailers") {
		out.Header.Set("Te", "trailers")
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if prior := out.Header.Values("X-Forwarded-For"); len(prior) > 0 {
			ip = strings.Join(prior, ", ") + ", " + ip
		}
		out.Header.Set("X-Forwarded-For", ip)
	}
	out.Header.Set("X-Forwarded-Host", r.Host)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	out.Header.Set("X-Forwarded-Proto", proto)

	resp, err := p.client.Do(out)
	if err != nil {
		if r.Context().Err() != nil {
			return // client went away; nothing to answer, ServeHTTP records 499
		}
		status := http.StatusBadGateway
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			status = http.StatusGatewayTimeout
		}
		p.log.WarnContext(r.Context(), "upstream error", "upstream", target.Host, "err", err)
		http.Error(w, http.StatusText(status), status)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	removeHopHeaders(resp.Header)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	// Announce trailers so the client knows to expect them after the body.
	for k := range resp.Trailer {
		w.Header().Add("Trailer", k)
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(flushWriter{w}, resp.Body); err != nil && r.Context().Err() == nil {
		p.log.WarnContext(r.Context(), "copy response", "err", err)
	}
	// resp.Trailer is filled once the body has been read to EOF; values set
	// now under the announced keys are sent as trailers.
	for k, vs := range resp.Trailer {
		w.Header()[k] = vs
	}
}

func removeHopHeaders(h http.Header) {
	for _, f := range h.Values("Connection") {
		for _, name := range strings.Split(f, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopHeaders {
		h.Del(name)
	}
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// joinURLPath joins the target and request paths in both decoded and escaped
// form, so encoded separators such as %2F survive forwarding.
func joinURLPath(target, req *url.URL) (path, rawPath string) {
	if target.RawPath == "" && req.RawPath == "" {
		return joinPath(target.Path, req.Path), ""
	}
	return joinPath(target.Path, req.Path), joinPath(target.EscapedPath(), req.EscapedPath())
}

func joinPath(base, path string) string {
	switch {
	case base == "" || base == "/":
		return path
	case strings.HasSuffix(base, "/") && strings.HasPrefix(path, "/"):
		return base + path[1:]
	case !strings.HasSuffix(base, "/") && !strings.HasPrefix(path, "/"):
		return base + "/" + path
	default:
		return base + path
	}
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 {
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

// flushWriter flushes after every write so streamed bodies reach the client promptly.
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(b []byte) (int, error) {
	n, err := f.w.Write(b)
	if err == nil {
		_ = http.NewResponseController(f.w).Flush()
	}
	return n, err
}
