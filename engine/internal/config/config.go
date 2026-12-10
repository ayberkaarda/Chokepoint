// Package config loads and validates the versioned rule set that drives the proxy.
package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Rate limiting algorithms.
const (
	AlgoTokenBucket   = "token_bucket"
	AlgoSlidingWindow = "sliding_window"
)

// Fault types.
const (
	FaultDelay  = "delay"
	FaultStatus = "status"
	FaultDrop   = "drop"
)

// Fault limits.
const (
	MaxFaultDelayMs = 60_000 // longest delay (ms plus jitter_ms)
	MaxFaultBody    = 4096   // bytes of a status fault's body
)

// Config is a complete, versioned rule set.
type Config struct {
	Version int `yaml:"version" json:"version"`
	// Upstreams maps an upstream name to its target. Routes refer to upstreams by name.
	Upstreams map[string]Upstream `yaml:"upstreams,omitempty" json:"upstreams,omitempty"`
	Routes    []Route             `yaml:"routes" json:"routes"`
}

// Upstream is a named forwarding target with one or more endpoints that are
// used in round-robin order. In YAML it is written as `{ url: http://host:port }`,
// `{ endpoints: [http://a:1, http://b:1] }`, a plain URL string or a list of URLs.
type Upstream struct {
	URL       string   `yaml:"url,omitempty" json:"url,omitempty"`
	Endpoints []string `yaml:"endpoints,omitempty" json:"endpoints,omitempty"`
}

// UnmarshalYAML accepts the mapping, the scalar and the sequence form. The
// mapping form allows only the url and endpoints keys.
func (u *Upstream) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Decode(&u.URL)
	case yaml.SequenceNode:
		return n.Decode(&u.Endpoints)
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			if k := n.Content[i].Value; k != "url" && k != "endpoints" {
				return fmt.Errorf("line %d: field %s not found in type config.Upstream", n.Content[i].Line, k)
			}
		}
	}
	type plain Upstream
	return n.Decode((*plain)(u))
}

// All returns every endpoint URL: URL first (when set), then Endpoints.
func (u Upstream) All() []string {
	out := make([]string, 0, len(u.Endpoints)+1)
	if u.URL != "" {
		out = append(out, u.URL)
	}
	return append(out, u.Endpoints...)
}

// Route binds a request matcher to an upstream and the policies applied on the way.
type Route struct {
	Match     Match      `yaml:"match" json:"match"`
	Upstream  string     `yaml:"upstream" json:"upstream"`
	RateLimit *RateLimit `yaml:"rate_limit,omitempty" json:"rate_limit,omitempty"`
	Breaker   *Breaker   `yaml:"breaker,omitempty" json:"breaker,omitempty"`
	Faults    []Fault    `yaml:"faults,omitempty" json:"faults,omitempty"`
	// Retry re-sends a failed request to the upstream within a budget; see
	// Retry. Nil disables retries.
	Retry *Retry `yaml:"retry,omitempty" json:"retry,omitempty"`
	// Hedge sends an extra copy of a slow request; see Hedge. Nil disables
	// hedging.
	Hedge *Hedge `yaml:"hedge,omitempty" json:"hedge,omitempty"`
	// Timeout bounds upstream inactivity before the response headers: it runs
	// while the request body is being sent (restarted by each body read) and
	// then bounds the wait for the headers once the body is done. Zero uses the
	// proxy default. Streaming response bodies are not cut by it.
	Timeout time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// BodyTimeout is an idle timeout for the client's request body: the
	// longest gap allowed between two reads that make progress. Zero uses the
	// proxy default.
	BodyTimeout time.Duration `yaml:"body_timeout,omitempty" json:"body_timeout,omitempty"`
}

// Match selects requests by path prefix and, optionally, method.
type Match struct {
	PathPrefix string   `yaml:"path_prefix" json:"path_prefix"`
	Method     []string `yaml:"method,omitempty" json:"method,omitempty"`
}

// RateLimit configures admission control for a route.
type RateLimit struct {
	Algo   string        `yaml:"algo" json:"algo"`
	Limit  int           `yaml:"limit" json:"limit"`
	Window time.Duration `yaml:"window" json:"window"`
	// Key selects the limiter bucket: "" (global), "ip" or "header:<Name>".
	Key string `yaml:"key,omitempty" json:"key,omitempty"`
}

// Breaker configures the circuit breaker for a route.
type Breaker struct {
	ErrorRate   float64       `yaml:"error_rate" json:"error_rate"`
	MinRequests int           `yaml:"min_requests" json:"min_requests"`
	OpenFor     time.Duration `yaml:"open_for" json:"open_for"`
}

// Fault is an injected failure applied with a probability. A delay holds
// the request for Ms milliseconds, spread uniformly over Ms ± JitterMs, then
// forwards it. A status answers with Code (and Body, when set) without
// contacting the upstream. A drop closes the client connection without an
// answer.
type Fault struct {
	Type     string `yaml:"type" json:"type"`
	Ms       int    `yaml:"ms,omitempty" json:"ms,omitempty"`
	JitterMs int    `yaml:"jitter_ms,omitempty" json:"jitter_ms,omitempty"`
	Code     int    `yaml:"code,omitempty" json:"code,omitempty"`
	Body     string `yaml:"body,omitempty" json:"body,omitempty"`
	// Probability is the chance in [0, 1] that the fault applies to a
	// request, drawn independently for each fault.
	Probability float64 `yaml:"probability" json:"probability"`
}

// Load reads and validates a rule file.
func Load(path string) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // path comes from operator configuration
	if err != nil {
		return nil, fmt.Errorf("open rules: %w", err)
	}
	defer func() { _ = f.Close() }()
	return Parse(f)
}

// Parse decodes a rule set from YAML (JSON is valid YAML) and validates it.
// Decoding is strict (see Decode): unknown fields, anchors and aliases are
// refused.
func Parse(r io.Reader) (*Config, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read rules: %w", err)
	}
	cfg, _, err := Decode(data)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

var validMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true,
	"DELETE": true, "OPTIONS": true, "CONNECT": true, "TRACE": true,
}

// Validate checks the rule set and returns the problems found, joined: all
// of them up to MaxProblems, then one entry counting the rest. A rule set
// over the size limits (MaxRoutes, MaxUpstreams) is refused without looking
// further.
func (c *Config) Validate() error {
	var errs []error
	if len(c.Routes) > MaxRoutes {
		errs = append(errs, fmt.Errorf("routes: %d routes, at most %d allowed", len(c.Routes), MaxRoutes))
	}
	if len(c.Upstreams) > MaxUpstreams {
		errs = append(errs, fmt.Errorf("upstreams: %d upstreams, at most %d allowed", len(c.Upstreams), MaxUpstreams))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if c.Version < 0 {
		errs = append(errs, errors.New("version must not be negative"))
	}
	for _, name := range sortedKeys(c.Upstreams) {
		up := c.Upstreams[name]
		if name == "" {
			errs = append(errs, errors.New("upstreams: empty name"))
		}
		all := up.All()
		if len(all) == 0 {
			errs = append(errs, fmt.Errorf("upstreams.%s: needs url or endpoints", name))
		}
		if len(all) > MaxEndpoints {
			errs = append(errs, fmt.Errorf("upstreams.%s: %d endpoints, at most %d allowed", name, len(all), MaxEndpoints))
			continue
		}
		for _, raw := range all {
			if err := validateURL(raw); err != nil {
				errs = append(errs, fmt.Errorf("upstreams.%s: %w", name, err))
			}
		}
	}
	seen := make(map[string]int, len(c.Routes))
	for i := range c.Routes {
		for _, err := range c.Routes[i].validate(c.Upstreams) {
			errs = append(errs, fmt.Errorf("routes[%d]: %w", i, err))
		}
		// Two routes with the same prefix and method set would shadow each
		// other and share policy state; refuse them.
		k := c.Routes[i].Match.key()
		if j, dup := seen[k]; dup {
			errs = append(errs, fmt.Errorf("routes[%d]: same path_prefix and methods as routes[%d]", i, j))
		} else {
			seen[k] = i
		}
	}
	if n := len(errs) - MaxProblems; n > 0 {
		errs = append(errs[:MaxProblems], fmt.Errorf("…and %d more problems", n))
	}
	return errors.Join(errs...)
}

func sortedKeys(m map[string]Upstream) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (r *Route) validate(upstreams map[string]Upstream) []error {
	var errs []error
	if !strings.HasPrefix(r.Match.PathPrefix, "/") {
		errs = append(errs, errors.New("match.path_prefix must start with /"))
	}
	if len(r.Match.Method) > MaxMethods {
		errs = append(errs, fmt.Errorf("match.method: at most %d methods", MaxMethods))
	}
	if len(r.Faults) > MaxFaults {
		errs = append(errs, fmt.Errorf("faults: %d faults, at most %d allowed", len(r.Faults), MaxFaults))
	}
	for _, m := range r.Match.Method {
		if !validMethods[m] {
			errs = append(errs, fmt.Errorf("match.method: unknown method %q", m))
		}
	}
	switch {
	case r.Upstream == "":
		errs = append(errs, errors.New("upstream is required"))
	case len(upstreams[r.Upstream].All()) == 0 && hasUserinfo(r.Upstream):
		errs = append(errs, fmt.Errorf("upstream: %w", errUpstreamCredentials))
	case len(upstreams) > 0 && len(upstreams[r.Upstream].All()) == 0 && validateURL(r.Upstream) != nil:
		errs = append(errs, fmt.Errorf("upstream %q is not defined in upstreams", r.Upstream))
	}
	if r.Timeout < 0 {
		errs = append(errs, errors.New("timeout must not be negative"))
	}
	if r.BodyTimeout < 0 {
		errs = append(errs, errors.New("body_timeout must not be negative"))
	}
	if rl := r.RateLimit; rl != nil {
		if rl.Algo != AlgoTokenBucket && rl.Algo != AlgoSlidingWindow {
			errs = append(errs, fmt.Errorf("rate_limit.algo: want %s or %s, got %q", AlgoTokenBucket, AlgoSlidingWindow, rl.Algo))
		}
		if rl.Limit <= 0 {
			errs = append(errs, errors.New("rate_limit.limit must be positive"))
		}
		if rl.Window <= 0 {
			errs = append(errs, errors.New("rate_limit.window must be positive"))
		}
		if !validKey(rl.Key) {
			errs = append(errs, fmt.Errorf("rate_limit.key: want empty, ip or header:<Name>, got %q", rl.Key))
		}
	}
	if b := r.Breaker; b != nil {
		if b.ErrorRate <= 0 || b.ErrorRate > 1 {
			errs = append(errs, errors.New("breaker.error_rate must be in (0, 1]"))
		}
		if b.MinRequests < 1 {
			errs = append(errs, errors.New("breaker.min_requests must be at least 1"))
		}
		if b.OpenFor <= 0 {
			errs = append(errs, errors.New("breaker.open_for must be positive"))
		}
	}
	for j, f := range r.Faults {
		errs = append(errs, f.validate(j)...)
	}
	if r.Retry != nil {
		errs = append(errs, r.Retry.validate()...)
	}
	if r.Hedge != nil {
		errs = append(errs, r.Hedge.validate()...)
	}
	return errs
}

func (f Fault) validate(j int) []error {
	var errs []error
	bad := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("faults[%d]."+format, append([]any{j}, a...)...))
	}
	// Written so that NaN fails too.
	if !(f.Probability >= 0 && f.Probability <= 1) {
		bad("probability must be in [0, 1]")
	}
	switch f.Type {
	case FaultDelay:
		switch {
		case f.Ms <= 0:
			bad("ms must be positive for delay")
		case f.Ms > MaxFaultDelayMs:
			// Checked before the sum below, which could otherwise overflow.
			bad("ms plus jitter_ms must be at most %d", MaxFaultDelayMs)
		case f.JitterMs < 0 || f.JitterMs > f.Ms:
			bad("jitter_ms must be in [0, ms]")
		case f.Ms+f.JitterMs > MaxFaultDelayMs:
			bad("ms plus jitter_ms must be at most %d", MaxFaultDelayMs)
		}
	case FaultStatus:
		// 1xx codes are informational and cannot end an exchange.
		if f.Code < 200 || f.Code > 599 {
			bad("code must be an HTTP status in [200, 599]")
		}
		if len(f.Body) > MaxFaultBody {
			bad("body: at most %d bytes", MaxFaultBody)
		}
	case FaultDrop:
	default:
		bad("type: want delay, status or drop, got %q", f.Type)
	}
	if f.Type != FaultDelay && (f.Ms != 0 || f.JitterMs != 0) {
		bad("ms and jitter_ms apply to delay faults only")
	}
	if f.Type != FaultStatus && (f.Code != 0 || f.Body != "") {
		bad("code and body apply to status faults only")
	}
	return errs
}

// key identifies a matcher independently of method order and repeats.
func (m Match) key() string {
	ms := slices.Clone(m.Method)
	slices.Sort(ms)
	return m.PathPrefix + " " + strings.Join(slices.Compact(ms), ",")
}

// validKey accepts "", "ip" and "header:<Name>".
func validKey(key string) bool {
	if key == "" || key == "ip" {
		return true
	}
	name, ok := strings.CutPrefix(key, "header:")
	return ok && name != ""
}

// PrefixMatches reports whether path falls under prefix at a segment
// boundary: "/orders" matches "/orders" and "/orders/7" but not "/ordersX".
// A prefix that ends in "/" (such as "/") matches everything below it.
func PrefixMatches(prefix, path string) bool {
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	return len(path) == len(prefix) || strings.HasSuffix(prefix, "/") || path[len(prefix)] == '/'
}

// Matches reports whether the route applies to the given method and path.
func (r *Route) Matches(method, path string) bool {
	if !PrefixMatches(r.Match.PathPrefix, path) {
		return false
	}
	if len(r.Match.Method) == 0 {
		return true
	}
	for _, m := range r.Match.Method {
		if m == method {
			return true
		}
	}
	return false
}

// UpstreamURL resolves a route's upstream to its first base URL; see
// UpstreamEndpoints. ok is false when the name does not resolve.
func (c *Config) UpstreamURL(name string) (string, bool) {
	eps, ok := c.UpstreamEndpoints(name)
	if !ok {
		return "", false
	}
	return eps[0], true
}

// UpstreamEndpoints resolves a route's upstream to its base URLs: a named entry
// in Upstreams first, then the name itself when it is an absolute URL.
func (c *Config) UpstreamEndpoints(name string) ([]string, bool) {
	if u, ok := c.Upstreams[name]; ok {
		if all := u.All(); len(all) > 0 {
			return all, true
		}
	}
	if validateURL(name) == nil {
		return []string{name}, true
	}
	return nil, false
}

// errUpstreamCredentials refuses user information in an upstream URL. The
// proxy builds each outbound URL from scheme, host and path and never sends
// it, so accepting it would suggest an authentication that does not happen.
// The message leaves the URL out so the secret is not echoed or logged.
var errUpstreamCredentials = errors.New("credentials in upstream URLs are not supported (the proxy would not send them): remove the user:password@ part")

// CheckUpstreamURL reports whether raw is acceptable as an upstream base URL:
// an absolute http(s) URL with a host and without user information. Errors
// for a URL with user information never quote it.
func CheckUpstreamURL(raw string) error { return validateURL(raw) }

func validateURL(raw string) error {
	if hasUserinfo(raw) {
		return errUpstreamCredentials
	}
	u, err := url.Parse(raw)
	if err == nil && (u.Scheme != "http" && u.Scheme != "https" || u.Host == "") {
		err = fmt.Errorf("want an absolute http(s) URL, got %q", raw)
	}
	if err != nil && strings.Contains(raw, "@") {
		// It may carry credentials in a form no parser reads as such
		// ("user:pass@host" without a scheme): do not quote it.
		return errors.New(`want an absolute http(s) URL without user information (the value, which contains "@", is not shown)`)
	}
	return err
}

// hasUserinfo reports whether raw is a URL with user information. A URL that
// does not parse (a bad escape, a space in the password) is checked by hand:
// an "@" in the authority, the part after "//" up to the first "/", "?" or
// "#", counts.
func hasUserinfo(raw string) bool {
	if !strings.Contains(raw, "@") {
		return false
	}
	if u, err := url.Parse(raw); err == nil {
		return u.User != nil
	}
	_, rest, ok := strings.Cut(raw, "//")
	if !ok {
		return false
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return strings.Contains(rest, "@")
}
