package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestLoadFixture(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "rules.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Version != 42 {
		t.Errorf("version = %d, want 42", cfg.Version)
	}
	if len(cfg.Routes) != 3 {
		t.Fatalf("routes = %d, want 3", len(cfg.Routes))
	}
	r := cfg.Routes[0]
	if r.Match.PathPrefix != "/orders" || len(r.Match.Method) != 2 {
		t.Errorf("match = %+v", r.Match)
	}
	if r.RateLimit == nil || r.RateLimit.Window != time.Second || r.RateLimit.Limit != 100 || r.RateLimit.Key != "header:X-Api-Key" {
		t.Errorf("rate_limit = %+v", r.RateLimit)
	}
	if r.Breaker == nil || r.Breaker.OpenFor != 10*time.Second || r.Breaker.MinRequests != 20 {
		t.Errorf("breaker = %+v", r.Breaker)
	}
	if len(r.Faults) != 2 || r.Faults[0].Ms != 300 || r.Faults[1].Code != 503 {
		t.Errorf("faults = %+v", r.Faults)
	}
	if u, ok := cfg.UpstreamURL("orders"); !ok || u != "http://upstream-healthy:9001" {
		t.Errorf("UpstreamURL(orders) = %q, %v (mapping form)", u, ok)
	}
	if u, ok := cfg.UpstreamURL("slow"); !ok || u != "http://upstream-slow:9002" {
		t.Errorf("UpstreamURL(slow) = %q, %v (scalar form)", u, ok)
	}
	if _, ok := cfg.UpstreamURL("missing"); ok {
		t.Error("UpstreamURL(missing) resolved")
	}
}

// TestLoadDeployRules keeps the engine loader and the shipped default rules in step.
func TestLoadDeployRules(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "chokepoint", "rules.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("default rules not present: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%s): %v", path, err)
	}
	for i, r := range cfg.Routes {
		if _, ok := cfg.UpstreamURL(r.Upstream); !ok {
			t.Errorf("routes[%d]: upstream %q does not resolve", i, r.Upstream)
		}
	}
}

func TestParseEmpty(t *testing.T) {
	cfg, err := Parse(strings.NewReader(""))
	if err != nil {
		t.Fatalf("Parse empty: %v", err)
	}
	if len(cfg.Routes) != 0 {
		t.Errorf("routes = %d, want 0", len(cfg.Routes))
	}
}

func TestParseJSON(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{"version":1,"routes":[{"match":{"path_prefix":"/"},"upstream":"http://a:1"}]}`))
	if err != nil {
		t.Fatalf("Parse JSON: %v", err)
	}
	if u, ok := cfg.UpstreamURL(cfg.Routes[0].Upstream); !ok || u != "http://a:1" {
		t.Errorf("UpstreamURL = %q, %v", u, ok)
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{"negative version", "version: -1", "version must not be negative"},
		{"bad upstream url", "upstreams: { a: { url: ftp://x } }", "upstreams.a"},
		{"path without slash", "routes: [{ match: { path_prefix: orders }, upstream: http://a:1 }]", "path_prefix must start with /"},
		{"bad method", "routes: [{ match: { path_prefix: /, method: [FETCH] }, upstream: http://a:1 }]", `unknown method "FETCH"`},
		{"missing upstream", "routes: [{ match: { path_prefix: / } }]", "upstream is required"},
		{"undefined upstream", "upstreams: { a: http://a:1 }\nroutes: [{ match: { path_prefix: / }, upstream: b }]", `upstream "b" is not defined`},
		{"duplicate route", "routes: [{ match: { path_prefix: /a, method: [GET, POST] }, upstream: http://a:1 }, { match: { path_prefix: /a, method: [POST, GET, GET] }, upstream: http://a:1 }]", "same path_prefix and methods as routes[0]"},
		{"bad algo", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, rate_limit: { algo: leaky, limit: 1, window: 1s } }]", "rate_limit.algo"},
		{"zero limit", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, rate_limit: { algo: token_bucket, limit: 0, window: 1s } }]", "rate_limit.limit"},
		{"zero window", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, rate_limit: { algo: token_bucket, limit: 1 } }]", "rate_limit.window"},
		{"bad key", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, rate_limit: { algo: token_bucket, limit: 1, window: 1s, key: 'header:' } }]", "rate_limit.key"},
		{"breaker rate", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, breaker: { error_rate: 1.5, min_requests: 1, open_for: 1s } }]", "breaker.error_rate"},
		{"breaker min", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, breaker: { error_rate: 0.5, min_requests: 0, open_for: 1s } }]", "breaker.min_requests"},
		{"breaker open", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, breaker: { error_rate: 0.5, min_requests: 1 } }]", "breaker.open_for"},
		{"fault type", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: boom, probability: 0.1 }] }]", "faults[0].type"},
		{"fault probability", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: drop, probability: 2 }] }]", "faults[0].probability"},
		{"fault delay", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: delay, probability: 0.1 }] }]", "faults[0].ms"},
		{"fault status", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: status, code: 42, probability: 0.1 }] }]", "faults[0].code"},
		{"empty upstream", "upstreams: { a: {} }", "needs url or endpoints"},
		{"bad endpoint", "upstreams: { a: { endpoints: [http://ok:1, 'nope'] } }", "upstreams.a"},
		{"negative timeout", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, timeout: -1s }]", "timeout must not be negative"},
		{"negative body timeout", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, body_timeout: -1s }]", "body_timeout must not be negative"},
		{"bad duration", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, breaker: { error_rate: 0.5, min_requests: 1, open_for: soon } }]", "decode rules"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tt.yaml))
			if err == nil {
				t.Fatalf("Parse succeeded, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestValidateReportsAllErrors(t *testing.T) {
	_, err := Parse(strings.NewReader("version: -1\nroutes: [{ match: { path_prefix: x } }]"))
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"version", "path_prefix", "upstream is required"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
}

func TestRouteMatches(t *testing.T) {
	r := Route{Match: Match{PathPrefix: "/orders", Method: []string{"GET"}}}
	cases := []struct {
		method, path string
		want         bool
	}{
		{"GET", "/orders", true},
		{"GET", "/orders/7", true},
		{"POST", "/orders", false},
		{"GET", "/order", false},
		{"GET", "/ordersX", false},
		{"GET", "/orders/", true},
	}
	for _, c := range cases {
		if got := r.Matches(c.method, c.path); got != c.want {
			t.Errorf("Matches(%s %s) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
	slash := Route{Match: Match{PathPrefix: "/api/"}}
	if !slash.Matches("GET", "/api/x") || slash.Matches("GET", "/api") {
		t.Error("prefix with trailing slash: want /api/x in and /api out")
	}
	all := Route{Match: Match{PathPrefix: "/"}}
	if !all.Matches("DELETE", "/x") {
		t.Error("route without methods should match any method")
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("want error for missing file")
	}
}

func TestUpstreamEndpointsAndTimeouts(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`
upstreams:
  pool: { url: "http://a:1", endpoints: ["http://b:1", "http://c:1"] }
  list: ["http://d:1", "http://e:1"]
routes:
  - match: { path_prefix: /p }
    upstream: pool
    timeout: 250ms
    body_timeout: 2s
  - match: { path_prefix: /l }
    upstream: list
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	eps, ok := cfg.UpstreamEndpoints("pool")
	if !ok || strings.Join(eps, ",") != "http://a:1,http://b:1,http://c:1" {
		t.Errorf("UpstreamEndpoints(pool) = %v, %v", eps, ok)
	}
	eps, ok = cfg.UpstreamEndpoints("list")
	if !ok || strings.Join(eps, ",") != "http://d:1,http://e:1" {
		t.Errorf("UpstreamEndpoints(list) = %v, %v", eps, ok)
	}
	if u, ok := cfg.UpstreamURL("list"); !ok || u != "http://d:1" {
		t.Errorf("UpstreamURL(list) = %q, %v", u, ok)
	}
	if r := cfg.Routes[0]; r.Timeout != 250*time.Millisecond || r.BodyTimeout != 2*time.Second {
		t.Errorf("timeouts = %v, %v", r.Timeout, r.BodyTimeout)
	}
	if r := cfg.Routes[1]; r.Timeout != 0 || r.BodyTimeout != 0 {
		t.Errorf("default timeouts = %v, %v", r.Timeout, r.BodyTimeout)
	}
}
