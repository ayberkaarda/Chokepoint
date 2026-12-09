// Package config loads and validates the versioned rule set that drives the proxy.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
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

// Config is a complete, versioned rule set.
type Config struct {
	Version int `yaml:"version" json:"version"`
	// Upstreams maps an upstream name to its target. Routes refer to upstreams by name.
	Upstreams map[string]Upstream `yaml:"upstreams,omitempty" json:"upstreams,omitempty"`
	Routes    []Route             `yaml:"routes" json:"routes"`
}

// Upstream is a named forwarding target. In YAML it is written either as
// `{ url: http://host:port }` or as a plain URL string.
type Upstream struct {
	URL string `yaml:"url" json:"url"`
}

// UnmarshalYAML accepts both the mapping and the scalar form.
func (u *Upstream) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&u.URL)
	}
	type plain Upstream
	return n.Decode((*plain)(u))
}

// Route binds a request matcher to an upstream and the policies applied on the way.
type Route struct {
	Match     Match      `yaml:"match" json:"match"`
	Upstream  string     `yaml:"upstream" json:"upstream"`
	RateLimit *RateLimit `yaml:"rate_limit,omitempty" json:"rate_limit,omitempty"`
	Breaker   *Breaker   `yaml:"breaker,omitempty" json:"breaker,omitempty"`
	Faults    []Fault    `yaml:"faults,omitempty" json:"faults,omitempty"`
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

// Fault is an injected failure applied with a probability.
type Fault struct {
	Type        string  `yaml:"type" json:"type"`
	Ms          int     `yaml:"ms,omitempty" json:"ms,omitempty"`
	Code        int     `yaml:"code,omitempty" json:"code,omitempty"`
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
func Parse(r io.Reader) (*Config, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read rules: %w", err)
	}
	var cfg Config
	if len(bytes.TrimSpace(data)) > 0 {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("decode rules: %w", err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var validMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true,
	"DELETE": true, "OPTIONS": true, "CONNECT": true, "TRACE": true,
}

// Validate checks the rule set and returns every problem found, joined.
func (c *Config) Validate() error {
	var errs []error
	if c.Version < 0 {
		errs = append(errs, errors.New("version must not be negative"))
	}
	for name, up := range c.Upstreams {
		if name == "" {
			errs = append(errs, errors.New("upstreams: empty name"))
		}
		if err := validateURL(up.URL); err != nil {
			errs = append(errs, fmt.Errorf("upstreams.%s: %w", name, err))
		}
	}
	for i := range c.Routes {
		for _, err := range c.Routes[i].validate(c.Upstreams) {
			errs = append(errs, fmt.Errorf("routes[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Route) validate(upstreams map[string]Upstream) []error {
	var errs []error
	if !strings.HasPrefix(r.Match.PathPrefix, "/") {
		errs = append(errs, errors.New("match.path_prefix must start with /"))
	}
	for _, m := range r.Match.Method {
		if !validMethods[m] {
			errs = append(errs, fmt.Errorf("match.method: unknown method %q", m))
		}
	}
	switch {
	case r.Upstream == "":
		errs = append(errs, errors.New("upstream is required"))
	case len(upstreams) > 0 && upstreams[r.Upstream].URL == "" && validateURL(r.Upstream) != nil:
		errs = append(errs, fmt.Errorf("upstream %q is not defined in upstreams", r.Upstream))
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
		if f.Probability < 0 || f.Probability > 1 {
			errs = append(errs, fmt.Errorf("faults[%d].probability must be in [0, 1]", j))
		}
		switch f.Type {
		case FaultDelay:
			if f.Ms <= 0 {
				errs = append(errs, fmt.Errorf("faults[%d].ms must be positive for delay", j))
			}
		case FaultStatus:
			if f.Code < 100 || f.Code > 599 {
				errs = append(errs, fmt.Errorf("faults[%d].code must be a valid HTTP status", j))
			}
		case FaultDrop:
		default:
			errs = append(errs, fmt.Errorf("faults[%d].type: want delay, status or drop, got %q", j, f.Type))
		}
	}
	return errs
}

// validKey accepts "", "ip" and "header:<Name>".
func validKey(key string) bool {
	if key == "" || key == "ip" {
		return true
	}
	name, ok := strings.CutPrefix(key, "header:")
	return ok && name != ""
}

// Matches reports whether the route applies to the given method and path.
func (r *Route) Matches(method, path string) bool {
	if !strings.HasPrefix(path, r.Match.PathPrefix) {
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

// UpstreamURL resolves a route's upstream to a base URL: a named entry in Upstreams
// first, then the name itself when it is an absolute URL. ok is false otherwise.
func (c *Config) UpstreamURL(name string) (string, bool) {
	if u, ok := c.Upstreams[name]; ok && u.URL != "" {
		return u.URL, true
	}
	if validateURL(name) == nil {
		return name, true
	}
	return "", false
}

func validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("want an absolute http(s) URL, got %q", raw)
	}
	return nil
}
