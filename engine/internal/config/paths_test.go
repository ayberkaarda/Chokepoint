package config

import (
	"errors"
	"strings"
	"testing"
)

// Decoder errors name the field path and the line of the original document.
func TestDecodeErrorsCarryFieldPaths(t *testing.T) {
	doc := `# a comment that shifts every line by two

version: 3
routes:
  - match: { path_prefix: /a }
    upstream: http://a:1
  - match: { path_prefix: /b }
    upstream: http://b:1
    rate_limit: { algo: token_bucket, limit: many, window: 1s }
    retries: 3
`
	_, _, err := Decode([]byte(doc))
	var de *DecodeError
	if !errors.As(err, &de) {
		t.Fatalf("want a DecodeError, got %v", err)
	}
	got := map[string]string{}
	for _, p := range de.Problems {
		got[p.Path] = p.Message
	}
	if m, ok := got["routes[1].retries"]; !ok || !strings.HasPrefix(m, "line 10:") {
		t.Errorf("unknown field: %v", de.Problems)
	}
	if m, ok := got["routes[1].rate_limit.limit"]; !ok || !strings.HasPrefix(m, "line 9:") {
		t.Errorf("type mismatch: %v", de.Problems)
	}
	if !strings.Contains(err.Error(), "line 10:") {
		t.Errorf("message keeps the re-encoded line numbers: %v", err)
	}
}

func TestPathOf(t *testing.T) {
	for in, want := range map[string]string{
		"routes[0]: rate_limit.limit must be positive":         "routes[0].rate_limit.limit",
		"routes[2]: upstream is required":                      "routes[2].upstream",
		"routes[1]: faults[0].probability must be in [0, 1]":   "routes[1].faults[0].probability",
		"routes[3]: same path_prefix and methods as routes[1]": "routes[3]",
		"routes[0]: match.path_prefix must start with /":       "routes[0].match.path_prefix",
		"upstreams.orders: needs url or endpoints":             "upstreams.orders",
		"version must not be negative":                         "",
		"routes: 1001 routes, at most 1000 allowed":            "routes",
		"…and 3 more problems":                                 "",
	} {
		if got := PathOf(in); got != want {
			t.Errorf("PathOf(%q) = %q, want %q", in, got, want)
		}
	}
}
