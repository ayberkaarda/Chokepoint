package jsondiff

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func changesOf(t *testing.T, a, b string, opts Options) Result {
	t.Helper()
	r, err := JSON([]byte(a), []byte(b), opts)
	if err != nil {
		t.Fatalf("JSON(%q, %q): %v", a, b, err)
	}
	return r
}

func TestJSONStructuralDiff(t *testing.T) {
	a := `{"id":1,"name":"a","tags":["x","y"],"meta":{"k":true,"gone":1},"a/b":1,"t~":1}`
	b := `{"id":2,"name":"a","tags":["x","z","w"],"meta":{"k":true,"new":null},"a/b":2,"t~":1}`
	r := changesOf(t, a, b, Options{})
	if r.Kind != KindJSON || r.Equal {
		t.Fatalf("kind %s equal %v", r.Kind, r.Equal)
	}
	got := map[string]string{}
	for _, c := range r.Changes {
		got[c.Path] = c.Op + " " + string(c.From) + ">" + string(c.To)
	}
	want := map[string]string{
		"/a~1b":      "change 1>2",
		"/id":        "change 1>2",
		"/meta/gone": "remove 1>",
		"/meta/new":  "add >null",
		"/tags/1":    `change "y">"z"`,
		"/tags/2":    `add >"w"`,
	}
	if len(got) != len(want) {
		t.Fatalf("changes = %v, want %v", got, want)
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: got %q, want %q", p, got[p], w)
		}
	}
}

func TestJSONEqualAndRoot(t *testing.T) {
	if r := changesOf(t, `{"a":[1,2]}`, ` {"a": [1, 2]} `, Options{}); !r.Equal || len(r.Changes) != 0 {
		t.Fatalf("equal documents: %+v", r)
	}
	r := changesOf(t, `1`, `"x"`, Options{})
	if len(r.Changes) != 1 || r.Changes[0].Path != "" || r.Changes[0].Op != OpChange {
		t.Fatalf("root change: %+v", r.Changes)
	}
	// Type change of a subtree is one change.
	r = changesOf(t, `{"a":{"b":1}}`, `{"a":[1]}`, Options{})
	if len(r.Changes) != 1 || r.Changes[0].Path != "/a" {
		t.Fatalf("type change: %+v", r.Changes)
	}
}

func TestJSONRejectsNonJSON(t *testing.T) {
	for _, s := range []string{"", "nope", `{"a":1} {"b":2}`, `{"a":`} {
		if _, err := JSON([]byte(s), []byte(`{}`), Options{}); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestJSONCaps(t *testing.T) {
	// Depth: below MaxDepth the whole subtree is one change.
	r := changesOf(t, `{"a":{"b":{"c":1,"d":1}}}`, `{"a":{"b":{"c":2,"d":2}}}`, Options{MaxDepth: 2})
	if len(r.Changes) != 1 || r.Changes[0].Path != "/a/b" {
		t.Fatalf("depth cap: %+v", r.Changes)
	}
	// Changes cap.
	var a, b strings.Builder
	a.WriteString("[")
	b.WriteString("[")
	for i := range 50 {
		if i > 0 {
			a.WriteString(",")
			b.WriteString(",")
		}
		fmt.Fprint(&a, i)
		fmt.Fprint(&b, i+1)
	}
	a.WriteString("]")
	b.WriteString("]")
	r = changesOf(t, a.String(), b.String(), Options{MaxChanges: 10})
	if len(r.Changes) != 10 || !r.Truncated || r.Equal {
		t.Fatalf("changes cap: %d truncated=%v", len(r.Changes), r.Truncated)
	}
	// Size cap: too large for a JSON diff, falls back to text.
	big := `{"a":"` + strings.Repeat("x", 100) + `"}`
	if _, err := JSON([]byte(big), []byte(big), Options{MaxBytes: 50}); err == nil {
		t.Fatal("oversized input accepted as JSON")
	}
	if res := Compare([]byte(big), []byte(big+" "), Options{MaxBytes: 50}); res.Kind != KindText || !res.Truncated {
		t.Fatalf("oversized compare: %+v", res)
	}
}

func TestTextDiff(t *testing.T) {
	a := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n"
	b := "one\ntwo\nthree\nfour\nfive\nSIX\nseven\neight\nnine\nten\neleven\n"
	r := Text([]byte(a), []byte(b), Options{Context: 1})
	if r.Kind != KindText || r.Equal || r.Approximate {
		t.Fatalf("result: %+v", r)
	}
	var sb strings.Builder
	for _, l := range r.Lines {
		switch l.Op {
		case LineSkip:
			fmt.Fprintf(&sb, "@%d ", l.Count)
		case LineAdd:
			sb.WriteString("+" + l.Text + " ")
		case LineRemove:
			sb.WriteString("-" + l.Text + " ")
		default:
			sb.WriteString("=" + l.Text + " ")
		}
	}
	want := "@4 =five -six +SIX =seven @2 =ten +eleven "
	if sb.String() != want {
		t.Fatalf("lines = %q, want %q", sb.String(), want)
	}
	if r := Text([]byte(a), []byte(a), Options{}); !r.Equal || len(r.Lines) != 0 {
		t.Fatalf("equal text: %+v", r)
	}
}

func TestCompareFallsBack(t *testing.T) {
	if r := Compare([]byte(`{"a":1}`), []byte(`{"a":2}`), Options{}); r.Kind != KindJSON || len(r.Changes) != 1 {
		t.Fatalf("json: %+v", r)
	}
	if r := Compare([]byte(`{"a":1}`), []byte(`plain`), Options{}); r.Kind != KindText || r.Equal {
		t.Fatalf("mixed: %+v", r)
	}
	if r := Compare([]byte{0xff, 0xfe}, []byte{0xff, 0xfe}, Options{}); r.Kind != KindBinary || !r.Equal {
		t.Fatalf("binary: %+v", r)
	}
	if r := Compare([]byte{0xff}, []byte("x"), Options{}); r.Kind != KindBinary || r.Equal {
		t.Fatalf("binary differ: %+v", r)
	}
}

func TestTextBounded(t *testing.T) {
	// Two large inputs with nothing in common: the table would be 4e8 cells,
	// so the middle is replaced wholesale and output is capped.
	var a, b strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&a, "a%d\n", i)
		fmt.Fprintf(&b, "b%d\n", i)
	}
	start := time.Now()
	r := Text([]byte(a.String()), []byte(b.String()), Options{MaxLines: 50})
	if !r.Approximate || !r.Truncated || len(r.Lines) != 50 {
		t.Fatalf("approx=%v truncated=%v lines=%d", r.Approximate, r.Truncated, len(r.Lines))
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s", d)
	}
	// Input cap.
	r = Text([]byte(strings.Repeat("x\n", 1000)), []byte(strings.Repeat("y\n", 1000)), Options{MaxBytes: 100})
	if !r.Truncated || r.FromSize != 2000 {
		t.Fatalf("input cap: %+v", r)
	}
}

func TestResultJSONShape(t *testing.T) {
	r := Compare([]byte(`{"a":null}`), []byte(`{}`), Options{})
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"json","equal":false,"changes":[{"op":"remove","path":"/a","from":null}],"from_size":10,"to_size":2}`
	if string(raw) != want {
		t.Fatalf("got %s\nwant %s", raw, want)
	}
}

// FuzzCompare checks that any pair of inputs is diffed without panicking,
// within the caps, and that a document compared with itself is equal.
func FuzzCompare(f *testing.F) {
	f.Add([]byte(`{"a":[1,2,{"b":"c"}]}`), []byte(`{"a":[1,3]}`))
	f.Add([]byte("x\ny\nz"), []byte("x\nz\n"))
	f.Add([]byte{0xff, 'a'}, []byte(`"é"`))
	f.Add([]byte(`[[[[[[1]]]]]]`), []byte(`[[[[[[2]]]]]]`))
	opts := Options{MaxBytes: 4096, MaxDepth: 8, MaxChanges: 20, MaxLines: 30, MaxCells: 4096}
	f.Fuzz(func(t *testing.T, a, b []byte) {
		r := Compare(a, b, opts)
		if len(r.Changes) > opts.MaxChanges || len(r.Lines) > opts.MaxLines {
			t.Fatalf("caps exceeded: %d changes, %d lines", len(r.Changes), len(r.Lines))
		}
		if r.Equal && len(r.Changes)+len(r.Lines) > 0 {
			t.Fatalf("equal with differences: %+v", r)
		}
		if self := Compare(a, a, opts); !self.Equal {
			t.Fatalf("input not equal to itself: %+v", self)
		}
		for _, c := range r.Changes {
			if c.Path != "" && c.Path[0] != '/' {
				t.Fatalf("bad pointer %q", c.Path)
			}
		}
	})
}
