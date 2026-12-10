package proxy

import (
	"net/url"
	"slices"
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
	// Policy is the per-route policy state (rate limiter, breaker) built by
	// Options.Policies when the table was compiled; nil when there is none.
	Policy any

	// res holds the retry and hedge settings and budgets; nil when the rule
	// has neither.
	res *resilience

	prefix  string
	methods []string // empty: any method
	id      string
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

// ID identifies the route across rule versions and replicas: its path prefix
// plus its methods, sorted and de-duplicated so that their order in the rule
// file does not matter. Two routes may share a prefix when their methods
// differ. The ID also namespaces shared limiter state in Redis.
func (r *Route) ID() string { return r.id }

func routeID(prefix string, methods []string) string {
	if len(methods) == 0 {
		return prefix
	}
	ms := slices.Clone(methods)
	slices.Sort(ms)
	return prefix + " " + strings.Join(slices.Compact(ms), ",")
}

// Policies builds per-route policy state while a table is compiled, so that
// the state is swapped atomically together with the routes it belongs to.
type Policies interface {
	// Build returns the state for rt, stored in rt.Policy. prev is the route
	// with the same ID in the table being replaced (nil if none); an
	// implementation may carry its state over when the rule's policy
	// settings did not change.
	Build(rt, prev *Route) any
	// Retire is called, after the new table is built, for every route of the
	// replaced table whose ID is no longer present.
	Retire(rt *Route)
}

// Table is a compiled rule set: routes ordered by descending path prefix
// length (ties keep their order in the rule file) plus an optional fallback.
// A Table is never modified after Compile; hot reload swaps the whole table.
type Table struct {
	cfg      *config.Config
	routes   []*Route
	ids      map[string]bool // IDs of routes, for hasID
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
	return compile(cfg, fallback, d, nil, nil)
}

// compile is Compile with policy state: pol (optional) builds each route's
// Policy, reusing state from the matching route of prev (optional).
func compile(cfg *config.Config, fallback *url.URL, d Defaults, pol Policies, prev *Table) *Table {
	if cfg == nil {
		cfg = &config.Config{}
	}
	t := &Table{cfg: cfg, routes: make([]*Route, 0, len(cfg.Routes)), ids: make(map[string]bool, len(cfg.Routes))}
	for i := range cfg.Routes {
		rule := &cfg.Routes[i]
		rt := &Route{
			Name:        rule.Match.PathPrefix,
			Rule:        rule,
			Timeout:     pick(rule.Timeout, d.Timeout),
			BodyTimeout: pick(rule.BodyTimeout, d.BodyTimeout),
			prefix:      rule.Match.PathPrefix,
			methods:     rule.Match.Method,
			id:          routeID(rule.Match.PathPrefix, rule.Match.Method),
		}
		if raw, ok := cfg.UpstreamEndpoints(rule.Upstream); ok {
			rt.Pool = newPoolFromStrings(rule.Upstream, raw)
		}
		t.routes = append(t.routes, rt)
		t.ids[rt.id] = true
	}
	var old map[string]*Route
	if prev != nil {
		old = make(map[string]*Route, len(prev.routes))
		for _, rt := range prev.routes {
			old[rt.ID()] = rt
		}
	}
	for _, rt := range t.routes {
		var before *resilience
		if o := old[rt.ID()]; o != nil {
			before = o.res
		}
		rt.res = newResilience(rt.Rule, before)
	}
	if pol != nil {
		for _, rt := range t.routes {
			rt.Policy = pol.Build(rt, old[rt.ID()])
			delete(old, rt.ID())
		}
		for _, rt := range old {
			pol.Retire(rt)
		}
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

// hasID reports whether the table has a route with the given ID.
func (t *Table) hasID(id string) bool { return t.ids[id] }

// Routes returns the compiled routes in match order. The slice must not be
// modified.
func (t *Table) Routes() []*Route { return t.routes }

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

// maxUnescapeDepth bounds how many layers of percent-encoding invalidPath
// peels off a segment ("%25252e" is three layers over ".").
const maxUnescapeDepth = 4

// invalidPath reports whether the escaped path has a "." or ".." segment as
// any upstream might read it, or bytes upstreams disagree on. Such paths are
// refused rather than cleaned: an upstream may resolve "/public/../admin" to
// "/admin" while the proxy applied the /public route's policies.
//
// The path is split on literal slashes, and each segment is checked as is and
// after each of up to maxUnescapeDepth rounds of percent-decoding (so "%2e%2e",
// "%252e%252e" and deeper forms count).
//   - In the form the upstream sees (as sent and decoded once), a control
//     byte (0x00-0x1F, 0x7F, such as an encoded NUL, tab or CR) or an
//     overlong UTF-8 sequence (such as "%c0%ae" for ".") refuses the path:
//     servers cut at NUL, trim white space or decode overlong sequences to
//     ASCII differently. Deeper forms are not checked for these bytes: they
//     are the literal text the client meant ("/q/%2500" is the text "%00").
//     Other bytes that are not UTF-8 (a legacy encoding such as "/caf%E9")
//     are allowed: they cannot form a dot or a separator.
//   - In every form the segment is split again on "/" and "\" (decoded "%2F", "%5C", or a
//     literal backslash), each part is cut at its first ";" (a path
//     parameter, as in "..;x") and trailing spaces are trimmed; a part equal
//     to "." or ".." refuses the path.
//
// An encoded slash inside a segment that forms no dot segment ("/files/a%2Fb")
// is allowed and passed on unchanged. A segment that carries an encoded
// relative path or URL with a dot segment ("/files/.%2Fsrc", "a%2F..%2Fb") is
// refused on purpose, although a strict upstream would read it as one
// segment.
func invalidPath(escapedPath string) bool {
	for _, seg := range strings.Split(escapedPath, "/") {
		for depth := 0; ; depth++ {
			if (depth <= 1 && badBytes(seg)) || hasDotPart(seg) {
				return true
			}
			if depth == maxUnescapeDepth {
				break
			}
			dec, changed := unescapeLenient(seg)
			if !changed {
				break
			}
			seg = dec
		}
	}
	return false
}

// hasDotPart reports whether one segment, split on "/" and "\" and with path
// parameters cut off, has a "." or ".." part.
func hasDotPart(seg string) bool {
	for _, part := range strings.FieldsFunc(seg, func(r rune) bool { return r == '/' || r == '\\' }) {
		part, _, _ = strings.Cut(part, ";")
		part = strings.TrimRight(part, " ")
		if part == "." || part == ".." {
			return true
		}
	}
	return false
}

// badBytes reports whether s has a control byte or an overlong UTF-8 sequence.
func badBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			return true
		}
		if i+1 < len(s) && overlongStart(c, s[i+1]) {
			return true
		}
	}
	return false
}

// overlongStart reports whether c followed by next starts an overlong UTF-8
// sequence: a two-byte form of an ASCII character (lead 0xC0 or 0xC1), or a
// three- or four-byte form of a shorter one (0xE0 then below 0xA0, 0xF0 then
// below 0x90), the forms a lenient decoder can turn into "." or "/".
func overlongStart(c, next byte) bool {
	cont := next >= 0x80 && next <= 0xBF
	switch c {
	case 0xC0, 0xC1:
		return cont
	case 0xE0:
		return cont && next < 0xA0
	case 0xF0:
		return cont && next < 0x90
	}
	return false
}

// unescapeLenient decodes every valid %XX sequence in s and leaves invalid
// ones as they are, the way a lenient upstream would. It reports whether
// anything was decoded.
func unescapeLenient(s string) (string, bool) {
	if !strings.Contains(s, "%") {
		return s, false
	}
	var b strings.Builder
	changed := false
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
			changed = true
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String(), changed
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c <= 'F':
		return c - 'A' + 10
	default:
		return c - 'a' + 10
	}
}
