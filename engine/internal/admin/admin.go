// Package admin serves the control-plane API: the versioned rule set (read,
// replace, validate, history, rollback), per-route statistics, a WebSocket
// stream of one statistics frame per second, the capture explorer
// (list, inspect, replay with edits, diff) and load runs (start, follow,
// stop, reports). See docs/api.md.
package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
	"github.com/ayberkaarda/chokepoint/engine/internal/rules"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// Defaults for Options.
const (
	DefaultMaxBody      = 256 << 10 // bytes of a rules document
	DefaultMaxClients   = 32        // concurrent WebSocket clients
	DefaultInterval     = time.Second
	DefaultStatsHistory = 5 * time.Minute
	DefaultWindow       = time.Minute
)

// DefaultHosts are the Host names accepted when Options.Hosts is empty:
// loopback and the Compose service name of the proxy.
var DefaultHosts = []string{"localhost", "127.0.0.1", "::1", "proxy"}

// Options configure the API.
type Options struct {
	// Token, when set, is required as "Authorization: Bearer <token>" on
	// every endpoint except GET /healthz, reads included.
	Token string
	// Hosts lists the host names (without port; path.Match patterns allowed)
	// the API answers to; requests naming any other Host get 403, which
	// defeats DNS rebinding. GET /healthz is exempt. Empty means DefaultHosts.
	Hosts []string
	// MaxBody caps a rules document (DefaultMaxBody when zero).
	MaxBody int64
	// MaxClients caps concurrent WebSocket clients (DefaultMaxClients when zero).
	MaxClients int
	// Interval is the WebSocket frame period (DefaultInterval when zero).
	Interval time.Duration
	// OriginPatterns lists extra browser origins that may open /ws or send
	// state-changing requests, as path.Match patterns of the origin's host:
	// "dashboard.example.com" or "*.example.com" match the host name on any
	// port, "dashboard.example.com:3000" only that port. Same-host origins
	// and requests without an Origin header are always allowed.
	OriginPatterns []string
	// StatsHistory is the longest window the stats engine keeps
	// (DefaultStatsHistory when zero); longer windows are refused.
	StatsHistory time.Duration
	// Unmatched is the stats label of requests no route matched; it is listed
	// next to the routes in force when it has data.
	Unmatched string
	// Captures is the capture store behind /captures; nil answers 404 there.
	Captures *capture.Store
	// Replay is the data-plane handler replays are sent through: the proxy's
	// own, so a replay can only reach an upstream of the routing table.
	Replay http.Handler
	// ReplayBodyLimit caps the response body a replay keeps when an early
	// stage answers before the capture stage (DefaultMaxEditBody when zero).
	ReplayBodyLimit int
	// MaxEditBody caps a replay request's edits (DefaultMaxEditBody when zero).
	MaxEditBody int64
	// MaxReplays caps concurrent replays; more get 429 (DefaultMaxReplays
	// when zero).
	MaxReplays int
	// ReplayTimeout bounds one replay (DefaultReplayTimeout when zero).
	ReplayTimeout time.Duration
	// ListBudget bounds the time one GET /captures may spend matching its
	// filter (DefaultListBudget when zero); past it the page is partial.
	ListBudget time.Duration
	// Breakers, when set, reports a route's circuit breaker for the
	// snapshots of /stats and /ws (ok false: the route has none).
	Breakers func(route string) (state string, retryIn time.Duration, ok bool)
	// Loadgen runs load scenarios behind /loadgen; nil answers 404 there.
	Loadgen *loadgen.Manager
	Log     *slog.Logger
}

// API is the admin HTTP handler. It implements Drain (see server.Drainer) so
// that graceful shutdown closes the WebSocket clients, whose hijacked
// connections http.Server does not track.
type API struct {
	store *rules.Store
	stats *stats.Engine
	opts  Options
	token [sha256.Size]byte
	mux   *http.ServeMux
	hub   *hub
	// replays holds one token per running replay.
	replays chan struct{}
	// parseMu lets one rules document be decoded at a time.
	parseMu sync.Mutex
}

// New returns the admin API over the rule store and the stats engine.
func New(store *rules.Store, st *stats.Engine, opts Options) *API {
	if opts.MaxBody <= 0 {
		opts.MaxBody = DefaultMaxBody
	}
	if opts.MaxClients <= 0 {
		opts.MaxClients = DefaultMaxClients
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.StatsHistory <= 0 {
		opts.StatsHistory = DefaultStatsHistory
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	if len(opts.Hosts) == 0 {
		opts.Hosts = DefaultHosts
	}
	if opts.ReplayBodyLimit <= 0 {
		opts.ReplayBodyLimit = DefaultMaxEditBody
	}
	if opts.MaxEditBody <= 0 {
		opts.MaxEditBody = DefaultMaxEditBody
	}
	if opts.MaxReplays <= 0 {
		opts.MaxReplays = DefaultMaxReplays
	}
	if opts.ReplayTimeout <= 0 {
		opts.ReplayTimeout = DefaultReplayTimeout
	}
	if opts.ListBudget <= 0 {
		opts.ListBudget = DefaultListBudget
	}
	a := &API{store: store, stats: st, opts: opts, mux: http.NewServeMux(), replays: make(chan struct{}, opts.MaxReplays)}
	if opts.Token != "" {
		a.token = sha256.Sum256([]byte(opts.Token))
	}
	a.hub = newHub(opts.MaxClients, opts.Interval, a.frame, opts.Log)

	open, guarded := a.mux.HandleFunc, func(pattern string, h http.HandlerFunc) { a.mux.Handle(pattern, a.guard(h)) }
	open("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// Every endpoint but /healthz is checked for Host and token in ServeHTTP.
	open("GET /rules", a.getRules)
	guarded("PUT /rules", a.putRules)
	guarded("POST /rules/validate", a.validateRules)
	open("GET /rules/schema", a.rulesSchema)
	open("GET /rules/versions", a.listVersions)
	open("GET /rules/versions/{n}", a.getVersion)
	guarded("POST /rules/rollback/{n}", a.rollback)
	open("GET /stats", a.allStats)
	open("GET /stats/routes/{route}", a.routeStats)
	open("GET /stats/routes/{route}/series", a.routeSeries)
	guarded("GET /ws", a.serveWS)
	a.captureRoutes()
	a.loadgenRoutes()
	a.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	return a
}

// ServeHTTP implements http.Handler. Every request except GET /healthz must
// name an allowed Host and, when a token is configured, carry it.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path != "/healthz" {
		if !hostAllowed(r.Host, a.opts.Hosts) {
			writeError(w, http.StatusForbidden, "host not allowed", "set CHOKEPOINT_ADMIN_HOSTS to accept this host name")
			return
		}
		if a.opts.Token != "" && !a.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="chokepoint-admin"`)
			writeError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
	}
	a.mux.ServeHTTP(w, r)
}

// hostAllowed reports whether the request's Host header names one of the
// allowed host names (the port is ignored).
func hostAllowed(hostport string, allowed []string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if host == "" {
		return false
	}
	for _, p := range allowed {
		if ok, _ := path.Match(strings.ToLower(p), host); ok {
			return true
		}
	}
	return false
}

// Drain closes every WebSocket client (status 1001, going away) and waits
// for their handlers until ctx ends; new clients are refused from then on.
func (a *API) Drain(ctx context.Context) error { return a.hub.shutdown(ctx) }

// guard refuses browser requests from foreign origins on state-changing
// endpoints and /ws, so that a web page cannot drive the API through the
// user's browser.
func (a *API) guard(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !originAllowed(r, a.opts.OriginPatterns) {
			writeError(w, http.StatusForbidden, "origin not allowed")
			return
		}
		h(w, r)
	})
}

func (a *API) authorized(r *http.Request) bool {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	// Hashing first makes the comparison constant-time in the token length too.
	got := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	return subtle.ConstantTimeCompare(got[:], a.token[:]) == 1
}

// originAllowed: no Origin header (non-browser clients), the request's own
// host, or a configured pattern. A pattern without a port matches the
// origin's host name on any port; one with a port matches host:port.
func originAllowed(r *http.Request, patterns []string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, p := range patterns {
		target := u.Host
		if !strings.Contains(strings.TrimPrefix(p, "["), ":") || strings.HasSuffix(p, "]") {
			target = u.Hostname()
		}
		if ok, _ := path.Match(strings.ToLower(p), strings.ToLower(target)); ok {
			return true
		}
	}
	return false
}

// errorBody is the JSON shape of every error response.
type errorBody struct {
	Error   string   `json:"error"`
	Details []string `json:"details,omitempty"`
	// Problems repeats the details that concern a known field of a rules
	// document with its path (routes[0].rate_limit.window).
	Problems []fieldProblem `json:"problems,omitempty"`
}

type fieldProblem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, code int, msg string, details ...string) {
	writeJSON(w, code, errorBody{Error: msg, Details: details})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
