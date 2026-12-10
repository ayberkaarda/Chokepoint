package proxy

import (
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

func TestTableMatchTable(t *testing.T) {
	cfg := &config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/"}, Upstream: "http://root:1"},
		{Match: config.Match{PathPrefix: "/api"}, Upstream: "http://api:1"},
		{Match: config.Match{PathPrefix: "/api/orders", Method: []string{"POST"}}, Upstream: "http://orders-w:1"},
		{Match: config.Match{PathPrefix: "/api/orders"}, Upstream: "http://orders-r:1"},
		{Match: config.Match{PathPrefix: "/static", Method: []string{"GET", "HEAD"}}, Upstream: "http://static:1"},
	}}
	tbl := Compile(cfg, nil, Defaults{})
	cases := []struct{ method, path, want string }{
		{"GET", "/", "/"},
		{"GET", "/x", "/"},
		{"GET", "/api", "/api"},
		{"GET", "/api/users", "/api"},
		{"POST", "/api/orders/1", "/api/orders"}, // POST-only route wins (rule-file order breaks the tie)
		{"GET", "/api/orders/1", "/api/orders"},  // falls to the any-method route of the same prefix
		{"GET", "/static/a.css", "/static"},
		{"POST", "/static/a.css", "/"}, // method filter: falls back to the shorter prefix
		{"GET", "/apiary", "/"},        // prefixes match at segment boundaries only
		{"GET", "/api/ordersX", "/api"},
	}
	for _, c := range cases {
		rt := tbl.Match(c.method, c.path)
		if rt == nil || rt.Name != c.want {
			t.Errorf("Match(%s %s) = %v, want %s", c.method, c.path, rt, c.want)
		}
	}
	if rt := tbl.Match("POST", "/api/orders"); rt.Pool.Next().Host != "orders-w:1" {
		t.Errorf("POST /api/orders went to %s", rt.Pool.Next().Host)
	}
	if rt := tbl.Match("GET", "/api/orders"); rt.Pool.Next().Host != "orders-r:1" {
		t.Errorf("GET /api/orders went to %s", rt.Pool.Next().Host)
	}
}

func TestTableNoMatchAndFallback(t *testing.T) {
	cfg := &config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/a", Method: []string{"GET"}}, Upstream: "http://a:1"},
	}}
	if rt := Compile(cfg, nil, Defaults{}).Match("GET", "/b"); rt != nil {
		t.Errorf("no route and no fallback: got %v", rt.Name)
	}
	if rt := Compile(cfg, nil, Defaults{}).Match("PUT", "/a"); rt != nil {
		t.Errorf("method mismatch and no fallback: got %v", rt.Name)
	}
	fb, _ := url.Parse("http://fallback:1")
	rt := Compile(cfg, fb, Defaults{}).Match("GET", "/b")
	if rt == nil || rt.Name != UnmatchedRoute || rt.Pool.Next().Host != "fallback:1" {
		t.Errorf("fallback route = %+v", rt)
	}
}

// TestTableMatchProperty checks Match against a brute-force oracle on random
// rule sets: the chosen route accepts the method, has the request path as a
// prefix, and no accepting route has a longer prefix or the same prefix earlier
// in the rule file.
func TestTableMatchProperty(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	segs := []string{"a", "b", "ab", "c"}
	methods := []string{"GET", "POST", "PUT", "DELETE"}
	randPath := func() string {
		var sb strings.Builder
		for n := rng.IntN(4); n >= 0; n-- {
			sb.WriteString("/")
			sb.WriteString(segs[rng.IntN(len(segs))])
		}
		return sb.String()
	}
	for iter := 0; iter < 2000; iter++ {
		var cfg config.Config
		for n := rng.IntN(8); n >= 0; n-- {
			r := config.Route{Match: config.Match{PathPrefix: randPath()}, Upstream: "http://u:1"}
			if rng.IntN(4) == 0 {
				r.Match.PathPrefix = "/"
			}
			for _, m := range methods {
				if rng.IntN(3) == 0 {
					r.Match.Method = append(r.Match.Method, m)
				}
			}
			cfg.Routes = append(cfg.Routes, r)
		}
		tbl := Compile(&cfg, nil, Defaults{})
		method, path := methods[rng.IntN(len(methods))], randPath()

		best := -1
		for i := range cfg.Routes {
			r := &cfg.Routes[i]
			if !r.Matches(method, path) {
				continue
			}
			if best < 0 || len(r.Match.PathPrefix) > len(cfg.Routes[best].Match.PathPrefix) {
				best = i
			}
		}
		got := tbl.Match(method, path)
		switch {
		case best < 0 && got != nil:
			t.Fatalf("iter %d: %s %s matched %q, oracle says none (rules %+v)", iter, method, path, got.Name, cfg.Routes)
		case best >= 0 && (got == nil || got.Rule != &cfg.Routes[best]):
			t.Fatalf("iter %d: %s %s matched %v, oracle picks rule %d %+v", iter, method, path, got, best, cfg.Routes[best])
		}
	}
}

func TestCompileTimeouts(t *testing.T) {
	cfg := &config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/a"}, Upstream: "http://a:1", Timeout: 5, BodyTimeout: 7},
		{Match: config.Match{PathPrefix: "/b"}, Upstream: "missing"},
	}}
	tbl := Compile(cfg, nil, Defaults{Timeout: 100, BodyTimeout: 200})
	a, b := tbl.Match("GET", "/a"), tbl.Match("GET", "/b")
	if a.Timeout != 5 || a.BodyTimeout != 7 {
		t.Errorf("route override: %v %v", a.Timeout, a.BodyTimeout)
	}
	if b.Timeout != 100 || b.BodyTimeout != 200 {
		t.Errorf("defaults: %v %v", b.Timeout, b.BodyTimeout)
	}
	if b.Pool != nil {
		t.Error("unresolved upstream should compile to a nil pool")
	}
}

func TestRouteIDIgnoresMethodOrder(t *testing.T) {
	cfg := &config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/a", Method: []string{"POST", "GET", "GET"}}, Upstream: "http://x:1"},
		{Match: config.Match{PathPrefix: "/b"}, Upstream: "http://x:1"},
	}}
	other := &config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/a", Method: []string{"GET", "POST"}}, Upstream: "http://x:1"},
	}}
	a := Compile(cfg, nil, Defaults{}).Match("GET", "/a")
	b := Compile(other, nil, Defaults{}).Match("GET", "/a")
	if a.ID() != b.ID() || a.ID() != "/a GET,POST" {
		t.Fatalf("IDs %q and %q, want both %q", a.ID(), b.ID(), "/a GET,POST")
	}
	if id := Compile(cfg, nil, Defaults{}).Match("GET", "/b").ID(); id != "/b" {
		t.Fatalf("ID without methods = %q", id)
	}
}

type recordingPolicies struct {
	built   []string
	retired []string
}

func (r *recordingPolicies) Build(rt, prev *Route) any {
	r.built = append(r.built, rt.ID()+map[bool]string{true: "+prev", false: ""}[prev != nil])
	return nil
}

func (r *recordingPolicies) Retire(rt *Route) { r.retired = append(r.retired, rt.ID()) }

func TestPoliciesBuildAndRetire(t *testing.T) {
	pol := &recordingPolicies{}
	p := New(&config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/a"}, Upstream: "http://x:1"},
		{Match: config.Match{PathPrefix: "/b"}, Upstream: "http://x:1"},
	}}, Options{Policies: pol})
	pol.built = nil
	p.SetConfig(&config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/a"}, Upstream: "http://x:1"},
		{Match: config.Match{PathPrefix: "/c"}, Upstream: "http://x:1"},
	}})
	if len(pol.built) != 2 || !slices.Contains(pol.built, "/a+prev") || !slices.Contains(pol.built, "/c") {
		t.Fatalf("built %v", pol.built)
	}
	if len(pol.retired) != 1 || pol.retired[0] != "/b" {
		t.Fatalf("retired %v, want [/b]", pol.retired)
	}
}

func TestHasDotSegment(t *testing.T) {
	for _, c := range []struct {
		path string
		want bool
	}{
		{"/a/../b", true},
		{"/a/./b", true},
		{"/a/%2e%2E/b", true},
		{"/a%2f..%2fb", true},
		{"/a%2F..", true},
		{"/a%5c..%5cb", true},
		{`/a\..\b`, true},
		{"/a/..;/b", true},
		{"/a/..;x=1/b", true},
		{"/a/..%3b/b", true},
		{"/a/%252e%252e/b", true},
		{"/a%252f..%252fb", true},
		{"/a/%25252e%25252e/b", true},
		{"/", false},
		{"/a/b", false},
		{"/a%2Fb", false},
		{"/a%252Fb", false},
		{"/a/..x/.y/...", false},
		{"/a;v=1/b", false},
		{"/a/%zz", false},
	} {
		if got := hasDotSegment(c.path); got != c.want {
			t.Errorf("hasDotSegment(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}
