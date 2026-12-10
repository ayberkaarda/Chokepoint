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

func problemsOf(t *testing.T, doc string) []Problem {
	t.Helper()
	_, _, err := Decode([]byte(doc))
	var de *DecodeError
	if !errors.As(err, &de) {
		t.Fatalf("want a DecodeError, got %v", err)
	}
	return de.Problems
}

func TestDecodePathsDuplicatesJSONAndUpstreams(t *testing.T) {
	// Identical values on one line: the duration error goes to the
	// duration field, the int error to the int field.
	ps := problemsOf(t, "routes:\n  - match: { path_prefix: /a }\n    upstream: http://a:1\n"+
		"    retry: { attempts: 2, budget_ratio: 0.1, min_per_second: x, backoff: x }\n")
	if len(ps) != 2 || ps[0].Path != "routes[0].retry.min_per_second" || ps[1].Path != "routes[0].retry.backoff" ||
		!strings.HasPrefix(ps[1].Message, "line 4:") {
		t.Errorf("duplicate values: %+v", ps)
	}
	// A whole JSON document on one line, the same bad value twice.
	ps = problemsOf(t, `{"routes":[{"match":{"path_prefix":"/a"},"upstream":"http://a:1","rate_limit":{"algo":"token_bucket","limit":"many","window":"1s"}},`+
		`{"match":{"path_prefix":"/b"},"upstream":"http://b:1","retry":{"attempts":"many","budget_ratio":0.1}}]}`)
	if len(ps) != 2 || ps[0].Path != "routes[0].rate_limit.limit" || ps[1].Path != "routes[1].retry.attempts" ||
		!strings.HasPrefix(ps[0].Message, "line 1:") {
		t.Errorf("one-line JSON: %+v", ps)
	}
	// An unknown field of an upstream (reported by its own decoder) names
	// the original line and the path.
	ps = problemsOf(t, "# one\n# two\n# three\n# four\nupstreams:\n  a: { url: \"http://a:1\", weight: 3 }\nroutes: []\n")
	if len(ps) != 1 || ps[0].Path != "upstreams.a.weight" || !strings.HasPrefix(ps[0].Message, "line 6:") {
		t.Errorf("upstream field: %+v", ps)
	}
}
