package rules

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

type applier struct {
	mu   sync.Mutex
	cfgs []*config.Config
}

func (a *applier) SetConfig(cfg *config.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfgs = append(a.cfgs, cfg)
}

func route(prefix string) config.Route {
	return config.Route{Match: config.Match{PathPrefix: prefix}, Upstream: "http://up.internal:1"}
}

func TestStoreVersions(t *testing.T) {
	ap := &applier{}
	var applied []int
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	initial := &config.Config{Version: 7, Routes: []config.Route{route("/a")}}
	s, err := New(ap, initial, SourceFile, Options{
		History: 3, Now: func() time.Time { return now },
		OnApply: func(c *config.Config) { applied = append(applied, c.Version) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if cur := s.Current(); cur.Number != 7 || cur.Source != SourceFile || !cur.Created.Equal(now) || cur.Rules.Version != 7 {
		t.Fatalf("initial = %+v", cur)
	}

	next := &config.Config{Version: 99, Routes: []config.Route{route("/b")}}
	v, err := s.Apply(next, 7, SourceAPI, "note")
	if err != nil {
		t.Fatal(err)
	}
	if v.Number != 8 || v.Rules.Version != 8 || next.Version != 99 {
		t.Errorf("applied %d (rules %d); the caller's config must stay untouched (%d)", v.Number, v.Rules.Version, next.Version)
	}

	var conflict *ConflictError
	if _, err := s.Apply(next, 7, SourceAPI, ""); !errors.As(err, &conflict) || conflict.Current != 8 || conflict.Base != 7 {
		t.Errorf("stale base: %v", err)
	}
	if _, err := s.Apply(next, Any, SourceSignal, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(next, 9, SourceAPI, strings.Repeat("é", MaxNoteLen)); err != nil {
		t.Fatal(err)
	}
	// History is bounded to 3: 10, 9, 8.
	vs := s.Versions()
	if len(vs) != 3 || vs[0].Number != 10 || vs[2].Number != 8 {
		t.Fatalf("versions = %v", numbers(vs))
	}
	if n := vs[0].Note; len(n) > MaxNoteLen || !strings.HasPrefix(strings.Repeat("é", MaxNoteLen), n) {
		t.Errorf("note not cut at a rune boundary within %d bytes: %d bytes", MaxNoteLen, len(n))
	}
	if _, err := s.Get(7); !errors.Is(err, ErrNotFound) {
		t.Errorf("evicted version: %v", err)
	}
	v8, err := s.Get(8)
	if err != nil || v8.Rules.Routes[0].Match.PathPrefix != "/b" {
		t.Fatalf("get 8: %v %v", v8, err)
	}

	// Rollback re-applies an old version's rules as a new version.
	if _, err := s.Rollback(8, 9, ""); !errors.As(err, &conflict) {
		t.Errorf("stale rollback: %v", err)
	}
	if _, err := s.Rollback(7, 10, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("rollback to evicted: %v", err)
	}
	v, err = s.Rollback(8, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if v.Number != 11 || v.Source != SourceRollback || v.Rules.Version != 11 || v.Note != "rollback to version 8" {
		t.Errorf("rollback = %+v", v)
	}
	if v8.Rules.Version != 8 {
		t.Error("rollback modified the old version")
	}
	if want := []int{7, 8, 9, 10, 11}; len(applied) != len(want) || applied[4] != 11 {
		t.Errorf("OnApply saw %v, want %v", applied, want)
	}
	if len(ap.cfgs) != 5 || ap.cfgs[4] != v.Rules {
		t.Errorf("applier saw %d configs", len(ap.cfgs))
	}
}

func numbers(vs []*Version) []int {
	out := make([]int, len(vs))
	for i, v := range vs {
		out[i] = v.Number
	}
	return out
}

func TestStoreRefusesInvalid(t *testing.T) {
	ap := &applier{}
	if _, err := New(ap, &config.Config{Routes: []config.Route{{}}}, SourceFile, Options{}); err == nil {
		t.Fatal("invalid initial rules accepted")
	}
	s, err := New(ap, nil, SourceFile, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Current().Number != 1 {
		t.Errorf("empty initial rules got version %d, want 1", s.Current().Number)
	}
	bad := &config.Config{Routes: []config.Route{{Match: config.Match{PathPrefix: "x"}}}}
	var invalid *InvalidError
	if _, err := s.Apply(bad, Any, SourceAPI, ""); !errors.As(err, &invalid) || len(invalid.Problems) != 2 || invalid.Decode {
		t.Errorf("invalid rules: %v", err)
	}
	if len(ap.cfgs) != 1 {
		t.Error("invalid rules were applied")
	}
}

func TestParse(t *testing.T) {
	cfg, err := Parse([]byte(`{"routes": [{"match": {"path_prefix": "/a"}, "upstream": "http://a:1", "timeout": "250ms"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routes[0].Timeout != 250*time.Millisecond {
		t.Errorf("timeout = %v", cfg.Routes[0].Timeout)
	}
	var invalid *InvalidError
	if _, err := Parse([]byte("routes: [")); !errors.As(err, &invalid) || !invalid.Decode {
		t.Errorf("undecodable: %v", err)
	}
	if _, err := Parse([]byte("routes: [{match: {path_prefix: a}, upstream: ''}]")); !errors.As(err, &invalid) ||
		invalid.Decode || len(invalid.Problems) != 2 || !strings.Contains(err.Error(), "2 problems") {
		t.Errorf("invalid: %v", err)
	}
	if cfg, err := Parse(nil); err != nil || len(cfg.Routes) != 0 {
		t.Errorf("empty document: %v %v", cfg, err)
	}
}

func TestRouteNames(t *testing.T) {
	names := RouteNames(&config.Config{Routes: []config.Route{route("/a"), route("/b")}}, "unmatched")
	if len(names) != 3 || !names["/a"] || !names["/b"] || !names["unmatched"] {
		t.Errorf("names = %v", names)
	}
}

func TestParseDocumentStrict(t *testing.T) {
	cfg, base, err := ParseDocument([]byte("base_version: 4\nroutes: [{match: {path_prefix: /a}, upstream: 'http://a:1'}]"))
	if err != nil || base == nil || *base != 4 || len(cfg.Routes) != 1 {
		t.Fatalf("base_version document: %v %v %v", cfg, base, err)
	}
	if _, base, err := ParseDocument([]byte("routes: []")); err != nil || base != nil {
		t.Errorf("no base_version: %v %v", base, err)
	}
	for name, doc := range map[string]string{
		"unknown field":        "routes: [{match: {path_prefix: /a}, upstream: 'http://a:1', rate_limt: {}}]",
		"unknown top level":    "route: []",
		"unknown upstream":     "upstreams: {a: {url: 'http://a:1', endpoint: ['http://b:1']}}",
		"anchor and alias":     "upstreams: {a: &u {url: 'http://a:1'}, b: *u}",
		"two documents":        "routes: []\n---\nroutes: []",
		"bad base_version":     "base_version: x\nroutes: []",
		"negative base":        "base_version: -1",
		"base_version in base": "base_version: {a: 1}",
	} {
		var invalid *InvalidError
		if _, _, err := ParseDocument([]byte(doc)); !errors.As(err, &invalid) || !invalid.Decode {
			t.Errorf("%s: %v, want a decode error", name, err)
		}
	}
}
