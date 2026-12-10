package capture

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseFilterValid(t *testing.T) {
	for _, q := range []string{
		"", "   ", "route:/orders", "method:POST", "method:get,Post", "status:503", "status:5xx",
		"status:>=400", "status:<300", "latency:>300ms", "latency:<=1.5s", "latency:>=250",
		"latency:<2", "path:/x*", "host:API.local", "upstream:orders", "timeout", `"order 42"`,
		`-status:2xx`, `-"a b"`, `route:"/with space"`, `"esc \"q\" \\"`, `"http://x/y"`, "STATUS:500",
		"/a:b", "100%", strings.Repeat("a ", MaxFilterTerms),
	} {
		f, err := ParseFilter(q)
		if err != nil {
			t.Errorf("ParseFilter(%q): %v", q, err)
			continue
		}
		if f.String() != q {
			t.Errorf("String() = %q, want %q", f.String(), q)
		}
	}
}

func TestParseFilterInvalid(t *testing.T) {
	for _, tc := range []struct {
		q   string
		pos int
		msg string
	}{
		{"status:abc", 8, "bad status"},
		{"status:1000", 8, "bad status"},
		{"status:>=5xx", 8, "bad status"},
		{"latency:300ms", 9, "needs a comparison"},
		{"latency:>soon", 10, "bad duration"},
		{"latency:>-5ms", 10, "bad duration"},
		{"route:", 7, "missing value"},
		{"method:GET,,POST", 8, "empty method"},
		{"colour:red", 1, "unknown field"},
		{"x http://a", 3, "unknown field"},
		{`"open`, 1, "unterminated quote"},
		{`ok "open`, 4, "unterminated quote"},
		{`""`, 1, "empty quoted text"},
		{`"a"b`, 4, "space after the closing quote"},
		{"a - b", 3, `"-" must be followed`},
		{"-", 1, `"-" must be followed`},
		{strings.Repeat("a ", MaxFilterTerms+1), 2*MaxFilterTerms + 1, "too many terms"},
		{strings.Repeat("a", MaxFilterLen+1), MaxFilterLen + 1, "limit is"},
	} {
		_, err := ParseFilter(tc.q)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("ParseFilter(%q) error = %v, want a SyntaxError", tc.q, err)
			continue
		}
		if se.Pos != tc.pos || !strings.Contains(se.Msg, tc.msg) {
			t.Errorf("ParseFilter(%q) = %v, want column %d with %q", tc.q, err, tc.pos, tc.msg)
		}
		if !strings.HasPrefix(err.Error(), "filter: column ") {
			t.Errorf("error text %q", err)
		}
	}
}

func TestFilterMatch(t *testing.T) {
	e := &Entry{
		Route: "/orders", Method: "POST", Host: "API.local", Path: "/orders/42", Query: "Debug=1",
		Upstream: "Orders", Status: 503, Duration: 350 * time.Millisecond,
		ReqBody: []byte(`{"note":"Rush Order"}`), RespBody: []byte("upstream Timeout"),
	}
	for _, tc := range []struct {
		q    string
		want bool
	}{
		{"", true},
		{"route:/orders", true},
		{"route:/order", false},
		{"route:/ord*", true},
		{"path:/orders/*", true},
		{"path:/orders", false},
		{"path:/ORDERS/*", false},
		{"path:*/42", true},
		{"path:/o*s/4*", true},
		{"method:post", true},
		{"method:GET,POST", true},
		{"method:GET", false},
		{"host:api.LOCAL", true},
		{"host:*.local", true},
		{"upstream:orders", true},
		{"status:503", true},
		{"status:500", false},
		{"status:5xx", true},
		{"status:4xx", false},
		{"status:>=400", true},
		{"status:<500", false},
		{"status:>503", false},
		{"status:<=503", true},
		{"latency:>300ms", true},
		{"latency:>350ms", false},
		{"latency:>=350ms", true},
		{"latency:<1s", true},
		{"latency:<=349", false},
		{"rush", true},
		{"TIMEOUT", true},
		{"debug=1", true},
		{`"rush order"`, true},
		{`"rush  order"`, false},
		{"nothere", false},
		{"route:/orders status:5xx latency:>300ms rush", true},
		{"route:/orders status:4xx", false},
		{"-status:2xx", true},
		{"-status:5xx", false},
		{"-nothere route:/orders", true},
	} {
		f, err := ParseFilter(tc.q)
		if err != nil {
			t.Fatalf("ParseFilter(%q): %v", tc.q, err)
		}
		if got := f.Match(e); got != tc.want {
			t.Errorf("%q matched = %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestFilterTextUnicode(t *testing.T) {
	e := &Entry{RespBody: []byte("Grüße aus İzmir"), ReqBody: []byte{0xff, 0xfe, 'O', 'K'}}
	for q, want := range map[string]bool{"GRÜSSE": false, "grüße": true, "ok": true, "AUS": true} {
		f, err := ParseFilter(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Match(e); got != want {
			t.Errorf("%q matched = %v, want %v", q, got, want)
		}
	}
}

func TestWildcard(t *testing.T) {
	for _, tc := range []struct {
		p, s string
		want bool
	}{
		{"", "", true}, {"", "a", false}, {"*", "", true}, {"*", "abc", true},
		{"a*c", "abbbc", true}, {"a*c", "abcd", false}, {"**", "x", true},
		{"*b*", "abc", true}, {"a*b*c", "aXbYc", true}, {"a*b*c", "aXcYb", false},
	} {
		if got := wildcard(tc.p, tc.s, false); got != tc.want {
			t.Errorf("wildcard(%q, %q) = %v", tc.p, tc.s, got)
		}
	}
}

func FuzzParseFilter(f *testing.F) {
	for _, s := range []string{
		"route:/orders method:POST status:5xx latency:>300ms", `-"quoted \" text" path:/x*`,
		"status:>=400", `route:"a b"`, "-", `"`, "latency:>1e400", "status:9xx", "\xff:\xfe",
	} {
		f.Add(s)
	}
	e := &Entry{Route: "/a", Path: "/a/b", Query: "q=1", Method: "GET", Status: 200,
		ReqBody: []byte("hello"), RespBody: []byte{0xff, 'x'}}
	f.Fuzz(func(t *testing.T, q string) {
		flt, err := ParseFilter(q)
		if err != nil {
			var se *SyntaxError
			if !errors.As(err, &se) || se.Pos < 1 || se.Pos > len(q)+1 {
				t.Fatalf("ParseFilter(%q) = %v", q, err)
			}
			return
		}
		if len(flt.terms) > MaxFilterTerms {
			t.Fatalf("%d terms", len(flt.terms))
		}
		flt.Match(e)
	})
}
