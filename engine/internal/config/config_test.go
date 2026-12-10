package config

import (
	"errors"
	"fmt"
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

// TestLoadDeployRules keeps the strict loader and every shipped rules file
// (the default rules and the benchmark rules) in step.
func TestLoadDeployRules(t *testing.T) {
	deploy := filepath.Join("..", "..", "..", "deploy")
	if _, err := os.Stat(filepath.Join(deploy, "chokepoint", "rules.yaml")); err != nil {
		t.Skipf("deploy rules not present: %v", err)
	}
	var paths []string
	for _, pattern := range []string{"chokepoint/*.yaml", "bench/*rules*.yaml", "bench/reload-rules/*.yaml"} {
		m, err := filepath.Glob(filepath.Join(deploy, pattern))
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, m...)
	}
	if len(paths) < 5 {
		t.Fatalf("found only %v", paths)
	}
	for _, path := range paths {
		cfg, err := Load(path)
		if err != nil {
			t.Errorf("Load(%s): %v", path, err)
			continue
		}
		for i, r := range cfg.Routes {
			if _, ok := cfg.UpstreamURL(r.Upstream); !ok {
				t.Errorf("%s: routes[%d]: upstream %q does not resolve", path, i, r.Upstream)
			}
		}
	}
}

func TestParseStrict(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown route field":    "routes: [{match: {path_prefix: /a}, upstream: 'http://a:1', rate_limt: {}}]",
		"unknown upstream field": "upstreams: {a: {url: 'http://a:1', endpoint: x}}",
		"alias":                  "upstreams: {a: &u {url: 'http://a:1'}, b: *u}\nroutes: []",
		"two documents":          "routes: []\n---\nroutes: []",
		"unknown JSON field":     `{"routes": [], "extra": 1}`,
	} {
		var de *DecodeError
		if _, err := Parse(strings.NewReader(doc)); !errors.As(err, &de) {
			t.Errorf("%s: %v, want a DecodeError", name, err)
		}
	}
	if cfg, err := Parse(strings.NewReader("# only a comment\n")); err != nil || len(cfg.Routes) != 0 {
		t.Errorf("comment-only document: %v %v", cfg, err)
	}
	cfg, extras, err := Decode([]byte("base_version: 3\nroutes: []"), "base_version")
	if err != nil || len(cfg.Routes) != 0 || extras["base_version"] == nil || extras["base_version"].Value != "3" {
		t.Errorf("extra key: %v %v", extras, err)
	}
}

func TestValidateLimits(t *testing.T) {
	many := func(n int, f func(i int) string) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(f(i))
		}
		return b.String()
	}
	for name, c := range map[string]struct {
		doc, want string
	}{
		"routes": {"routes:\n" + many(MaxRoutes+1, func(i int) string {
			return fmt.Sprintf("  - {match: {path_prefix: /r%d}, upstream: 'http://a:1'}\n", i)
		}), "at most 1000 allowed"},
		"upstreams": {"upstreams:\n" + many(MaxUpstreams+1, func(i int) string {
			return fmt.Sprintf("  u%d: 'http://a:1'\n", i)
		}), "at most 1000 allowed"},
		"endpoints": {"upstreams: {u: [" + strings.TrimSuffix(many(MaxEndpoints+1, func(int) string { return "'http://a:1'," }), ",") + "]}", "at most 64 allowed"},
		"faults": {"routes: [{match: {path_prefix: /a}, upstream: 'http://a:1', faults: [" +
			strings.TrimSuffix(many(MaxFaults+1, func(int) string { return "{type: drop, probability: 0.1}," }), ",") + "]}]", "at most 16 allowed"},
		"methods": {"routes: [{match: {path_prefix: /a, method: [" +
			strings.TrimSuffix(many(MaxMethods+1, func(int) string { return "GET," }), ",") + "]}, upstream: 'http://a:1'}]", "at most 16 methods"},
	} {
		_, err := Parse(strings.NewReader(c.doc))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// Problems beyond MaxProblems are counted in one last entry.
	_, err := Parse(strings.NewReader("routes:\n" + many(80, func(i int) string {
		return fmt.Sprintf("  - {match: {path_prefix: p%d}, upstream: 'http://a:1'}\n", i)
	})))
	var j interface{ Unwrap() []error }
	if !errors.As(err, &j) || len(j.Unwrap()) != MaxProblems+1 || j.Unwrap()[MaxProblems].Error() != "…and 30 more problems" {
		t.Errorf("capped problems: %v", err)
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
		{"fault status 1xx", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: status, code: 101, probability: 0.1 }] }]", "faults[0].code"},
		{"fault nan probability", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: drop, probability: .nan }] }]", "faults[0].probability"},
		{"fault delay cap", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: delay, ms: 60000, jitter_ms: 1, probability: 0.1 }] }]", "at most 60000"},
		{"fault delay overflowing the cap", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: delay, ms: 4611686018430987904, jitter_ms: 4611686018427387904, probability: 0.1 }] }]", "at most 60000"},
		{"fault jitter above ms", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: delay, ms: 10, jitter_ms: 11, probability: 0.1 }] }]", "faults[0].jitter_ms"},
		{"fault body size", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: status, code: 503, body: '" + strings.Repeat("x", MaxFaultBody+1) + "', probability: 0.1 }] }]", "faults[0].body"},
		{"fault ms on status", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: status, code: 503, ms: 5, probability: 0.1 }] }]", "apply to delay faults only"},
		{"fault code on drop", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [{ type: drop, code: 503, probability: 0.1 }] }]", "apply to status faults only"},
		{"empty upstream", "upstreams: { a: {} }", "needs url or endpoints"},
		{"bad endpoint", "upstreams: { a: { endpoints: [http://ok:1, 'nope'] } }", "upstreams.a"},
		{"negative timeout", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, timeout: -1s }]", "timeout must not be negative"},
		{"negative body timeout", "routes: [{ match: { path_prefix: / }, upstream: http://a:1, body_timeout: -1s }]", "body_timeout must not be negative"},
		{"credentials in upstream url", "upstreams: { a: { url: 'http://svc:hunter2@a:1' } }", "upstreams.a: credentials in upstream URLs are not supported"},
		{"user in endpoint", "upstreams: { a: { endpoints: [http://ok:1, 'http://token@b:1'] } }", "upstreams.a: credentials in upstream URLs are not supported"},
		{"credentials in route upstream", "routes: [{ match: { path_prefix: / }, upstream: 'http://u:p@a:1' }]", "routes[0]: upstream: credentials in upstream URLs are not supported"},
		{"credentials in route upstream with named upstreams", "upstreams: { a: http://a:1 }\nroutes: [{ match: { path_prefix: / }, upstream: 'http://u:p@a:1' }]", "credentials in upstream URLs are not supported"},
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

func TestFaultFields(t *testing.T) {
	cfg, err := Parse(strings.NewReader("routes: [{ match: { path_prefix: / }, upstream: http://a:1, faults: [" +
		"{ type: delay, ms: 100, jitter_ms: 100, probability: 1 }, { type: status, code: 599, body: nope, probability: 0 }, { type: drop, probability: 0.5 }] }]"))
	if err != nil {
		t.Fatal(err)
	}
	fs := cfg.Routes[0].Faults
	if len(fs) != 3 || fs[0].JitterMs != 100 || fs[1].Body != "nope" || fs[2].Probability != 0.5 {
		t.Errorf("faults = %+v", fs)
	}
}

// User information is refused even in a URL that does not parse, and the
// refusal never quotes the URL (it would carry the secret into the answer
// and the log).
func TestUnparseableUpstreamWithCredentialsNotEchoed(t *testing.T) {
	for _, doc := range []string{
		"upstreams: { a: { url: 'http://svc:s3cret@h:1/%zz' } }",
		"upstreams: { a: { endpoints: ['http://svc:s3 cret@h:1'] } }",
		"routes: [{ match: { path_prefix: / }, upstream: 'http://svc:s3cret@h:1/%zz' }]",
		"routes: [{ match: { path_prefix: / }, upstream: 'http://svc:s3 cret@h:1' }]",
	} {
		_, err := Parse(strings.NewReader(doc))
		if err == nil {
			t.Errorf("%s: accepted", doc)
			continue
		}
		if !strings.Contains(err.Error(), "credentials in upstream URLs are not supported") || strings.Contains(err.Error(), "s3") {
			t.Errorf("%s: error %q", doc, err)
		}
	}
}

func TestCheckUpstreamURL(t *testing.T) {
	for _, raw := range []string{"svc:s3cret@h:1", "//svc:s3cret@h:1", "ftp://svc:s3cret@h:1"} {
		if err := CheckUpstreamURL(raw); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v, want a refusal without the secret", raw, err)
		}
	}
	if err := CheckUpstreamURL("http://svc:s3cret@h:1"); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("credentials: %v", err)
	}
	if err := CheckUpstreamURL("http://h:1/base"); err != nil {
		t.Errorf("plain URL: %v", err)
	}
}
