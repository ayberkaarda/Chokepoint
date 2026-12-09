package proxy

import (
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// Route is one compiled, immutable route. Later middleware stages read it
// from the request context with RouteFrom.
type Route struct {
	// Name labels the route in metrics: its path prefix, or UnmatchedRoute
	// for the fallback.
	Name string
	// Rule is the rule the route was compiled from; nil for the fallback.
	Rule *config.Route
	// Pool holds the upstream endpoints; nil when the upstream did not resolve.
	Pool *Pool
	// Timeout bounds upstream inactivity before the response headers; request
	// body progress restarts it (0: none).
	Timeout time.Duration
	// BodyTimeout is the idle limit between request body reads (0: none).
	BodyTimeout time.Duration

	prefix  string
	methods []string // empty: any method
}

func (r *Route) allows(method string) bool {
	if len(r.methods) == 0 {
		return true
	}
	for _, m := range r.methods {
		if m == method {
			return true
		}
	}
	return false
}

// Table is a compiled rule set: routes ordered by descending path prefix
// length (ties keep their order in the rule file) plus an optional fallback.
// A Table is never modified after Compile; hot reload swaps the whole table.
type Table struct {
	cfg      *config.Config
	routes   []*Route
	fallback *Route
}

// Defaults are the timeouts used when a route does not set its own.
type Defaults struct {
	Timeout     time.Duration
	BodyTimeout time.Duration
}

// Compile builds the routing table for cfg. fallback, when non-nil, receives
// requests no route matches. Routes whose upstream does not resolve are kept
// with a nil Pool so that they answer 502 instead of falling through.
func Compile(cfg *config.Config, fallback *url.URL, d Defaults) *Table {
	if cfg == nil {
		cfg = &config.Config{}
	}
	t := &Table{cfg: cfg, routes: make([]*Route, 0, len(cfg.Routes))}
	for i := range cfg.Routes {
		rule := &cfg.Routes[i]
		rt := &Route{
			Name:        rule.Match.PathPrefix,
			Rule:        rule,
			Timeout:     pick(rule.Timeout, d.Timeout),
			BodyTimeout: pick(rule.BodyTimeout, d.BodyTimeout),
			prefix:      rule.Match.PathPrefix,
			methods:     rule.Match.Method,
		}
		if raw, ok := cfg.UpstreamEndpoints(rule.Upstream); ok {
			rt.Pool = newPoolFromStrings(rule.Upstream, raw)
		}
		t.routes = append(t.routes, rt)
	}
	sort.SliceStable(t.routes, func(a, b int) bool { return len(t.routes[a].prefix) > len(t.routes[b].prefix) })
	if fallback != nil {
		t.fallback = &Route{
			Name:        UnmatchedRoute,
			Pool:        NewPool(UnmatchedRoute, []*url.URL{fallback}),
			Timeout:     d.Timeout,
			BodyTimeout: d.BodyTimeout,
		}
	}
	return t
}

func pick(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

// Config returns the rule set the table was compiled from.
func (t *Table) Config() *config.Config { return t.cfg }

// Match returns the route with the longest path prefix (matched at a segment
// boundary, see config.PrefixMatches) that also accepts the method, the fallback when none does, or nil when there is no fallback.
func (t *Table) Match(method, path string) *Route {
	for _, rt := range t.routes {
		if config.PrefixMatches(rt.prefix, path) && rt.allows(method) {
			return rt
		}
	}
	return t.fallback
}

// hasDotSegment reports whether the escaped path contains a "." or ".."
// segment, including percent-encoded ones such as "%2e%2e". Such paths are
// refused rather than cleaned: an upstream may resolve "/public/../admin" to
// "/admin" while the proxy applied the /public route's policies. Segments are
// split on literal slashes only, so an encoded slash (%2F) never creates one.
func hasDotSegment(escapedPath string) bool {
	for rest := escapedPath; rest != ""; {
		var seg string
		seg, rest, _ = strings.Cut(rest, "/")
		if strings.Contains(seg, "%") {
			if u, err := url.PathUnescape(seg); err == nil {
				seg = u
			}
		}
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}
