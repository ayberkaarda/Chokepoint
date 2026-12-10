// Package jsondiff compares two response bodies. JSON documents get a
// structural diff (added, removed and changed values, addressed by JSON
// pointer); anything else gets a line diff. Every input and every output is
// capped so that a diff of two large bodies costs bounded time and memory.
package jsondiff

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Defaults for Options.
const (
	DefaultMaxBytes   = 256 << 10 // per input document
	DefaultMaxDepth   = 32
	DefaultMaxChanges = 200
	DefaultMaxLines   = 400
	// DefaultMaxCells bounds the line diff table (old lines × new lines,
	// after the common head and tail are removed).
	DefaultMaxCells = 1 << 20
	// DefaultContext is the number of unchanged lines kept around each change.
	DefaultContext = 3
)

// Kinds of Result.
const (
	KindJSON   = "json"   // both bodies are JSON documents
	KindText   = "text"   // line diff of UTF-8 text
	KindBinary = "binary" // at least one body is not UTF-8 text: equal or not, sizes only
)

// Change operations.
const (
	OpAdd    = "add"
	OpRemove = "remove"
	OpChange = "change"
)

// Line operations.
const (
	LineEqual  = "equal"
	LineAdd    = "add"
	LineRemove = "remove"
	LineSkip   = "skip" // Count unchanged lines left out
)

// Options bound the work of a diff. Zero fields take the defaults.
type Options struct {
	// MaxBytes caps each input; longer inputs are compared on their first
	// MaxBytes only and the result is marked Truncated.
	MaxBytes int
	// MaxDepth is how deep the JSON diff descends; differing values below it
	// are reported as one change of the whole subtree.
	MaxDepth int
	// MaxChanges caps the JSON changes reported.
	MaxChanges int
	// MaxLines caps the lines of a text diff.
	MaxLines int
	// MaxCells caps the line diff table; above it the differing middle part
	// is reported as removed and added as a whole (Approximate).
	MaxCells int
	// Context is the number of unchanged lines shown around a change (0 uses
	// DefaultContext; negative shows none).
	Context int
}

func (o Options) withDefaults() Options {
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.MaxDepth <= 0 {
		o.MaxDepth = DefaultMaxDepth
	}
	if o.MaxChanges <= 0 {
		o.MaxChanges = DefaultMaxChanges
	}
	if o.MaxLines <= 0 {
		o.MaxLines = DefaultMaxLines
	}
	if o.MaxCells <= 0 {
		o.MaxCells = DefaultMaxCells
	}
	switch {
	case o.Context == 0:
		o.Context = DefaultContext
	case o.Context < 0:
		o.Context = 0
	}
	return o
}

// Change is one difference between two JSON documents. Path is a JSON
// pointer (RFC 6901); the root is "". From and To hold the JSON values
// before and after (absent for an add and a remove respectively).
type Change struct {
	Op   string          `json:"op"`
	Path string          `json:"path"`
	From json.RawMessage `json:"from,omitempty"`
	To   json.RawMessage `json:"to,omitempty"`
}

// Line is one line of a text diff.
type Line struct {
	Op    string `json:"op"`
	Text  string `json:"text,omitempty"`
	Count int    `json:"count,omitempty"` // lines left out, for LineSkip
}

// Result is the outcome of a diff.
type Result struct {
	Kind  string `json:"kind"`
	Equal bool   `json:"equal"`
	// Changes lists JSON differences (KindJSON).
	Changes []Change `json:"changes,omitempty"`
	// Lines is the line diff with context (KindText).
	Lines []Line `json:"lines,omitempty"`
	// Sizes of the two inputs in bytes, before any cap.
	FromSize int `json:"from_size"`
	ToSize   int `json:"to_size"`
	// Truncated is set when an input was cut to MaxBytes, or when changes or
	// lines were dropped beyond MaxChanges or MaxLines.
	Truncated bool `json:"truncated,omitempty"`
	// Approximate is set when the line diff gave up on finding the minimal
	// edit for its middle part (see Options.MaxCells).
	Approximate bool `json:"approximate,omitempty"`
}

// ErrNotJSON is returned by JSON when an input is not a single JSON document.
var ErrNotJSON = errors.New("not a JSON document")

// Compare diffs a and b as JSON when both are JSON documents, as lines of
// text when both are UTF-8, and otherwise only reports whether they are equal.
func Compare(a, b []byte, opts Options) Result {
	opts = opts.withDefaults()
	if r, err := JSON(a, b, opts); err == nil {
		return r
	}
	return Text(a, b, opts)
}

// JSON returns the structural diff of two JSON documents, or ErrNotJSON when
// either input is not one (or is cut by MaxBytes).
func JSON(a, b []byte, opts Options) (Result, error) {
	opts = opts.withDefaults()
	r := Result{Kind: KindJSON, FromSize: len(a), ToSize: len(b)}
	if len(a) > opts.MaxBytes || len(b) > opts.MaxBytes {
		return r, ErrNotJSON // a cut document does not parse
	}
	va, err := decode(a)
	if err != nil {
		return r, err
	}
	vb, err := decode(b)
	if err != nil {
		return r, err
	}
	d := differ{opts: opts}
	d.diff(nil, va, vb, 0)
	r.Changes, r.Truncated = d.changes, d.truncated
	r.Equal = len(d.changes) == 0 && !d.truncated
	return r, nil
}

func decode(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, ErrNotJSON
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrNotJSON // trailing data
	}
	return v, nil
}

type differ struct {
	opts      Options
	changes   []Change
	truncated bool
}

func (d *differ) add(c Change) bool {
	if len(d.changes) >= d.opts.MaxChanges {
		d.truncated = true
		return false
	}
	d.changes = append(d.changes, c)
	return true
}

// diff compares a and b at path; it returns false once MaxChanges is hit.
func (d *differ) diff(path []string, a, b any, depth int) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || depth >= d.opts.MaxDepth {
			break
		}
		keys := make([]string, 0, len(x)+len(y))
		for k := range x {
			keys = append(keys, k)
		}
		for k := range y {
			if _, ok := x[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			va, inA := x[k]
			vb, inB := y[k]
			p := append(path, k) //nolint:gocritic // a fresh path per key
			var ok bool
			switch {
			case !inA:
				ok = d.add(Change{Op: OpAdd, Path: pointer(p), To: raw(vb)})
			case !inB:
				ok = d.add(Change{Op: OpRemove, Path: pointer(p), From: raw(va)})
			default:
				ok = d.diff(p[:len(p):len(p)], va, vb, depth+1)
			}
			if !ok {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || depth >= d.opts.MaxDepth {
			break
		}
		for i := 0; i < max(len(x), len(y)); i++ {
			p := append(path, strconv.Itoa(i)) //nolint:gocritic // a fresh path per index
			var ok bool
			switch {
			case i >= len(x):
				ok = d.add(Change{Op: OpAdd, Path: pointer(p), To: raw(y[i])})
			case i >= len(y):
				ok = d.add(Change{Op: OpRemove, Path: pointer(p), From: raw(x[i])})
			default:
				ok = d.diff(p[:len(p):len(p)], x[i], y[i], depth+1)
			}
			if !ok {
				return false
			}
		}
		return true
	}
	if equal(a, b) {
		return true
	}
	return d.add(Change{Op: OpChange, Path: pointer(path), From: raw(a), To: raw(b)})
}

// equal compares decoded JSON values; numbers compare by their text, so 1
// and 1.0 differ (the bodies differ too).
func equal(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !equal(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equal(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		return a == b // string, json.Number, bool, nil
	}
}

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`null`)
	}
	return b
}

// pointer renders a JSON pointer (RFC 6901).
func pointer(path []string) string {
	if len(path) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, s := range path {
		sb.WriteByte('/')
		sb.WriteString(strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1"))
	}
	return sb.String()
}

// Text returns a line diff of a and b with Options.Context unchanged lines
// around each change. Inputs that are not valid UTF-8 are not split into
// lines: the result is KindBinary and only says whether they are equal.
func Text(a, b []byte, opts Options) Result {
	opts = opts.withDefaults()
	r := Result{Kind: KindText, FromSize: len(a), ToSize: len(b), Equal: bytes.Equal(a, b)}
	if len(a) > opts.MaxBytes {
		a, r.Truncated = a[:opts.MaxBytes], true
	}
	if len(b) > opts.MaxBytes {
		b, r.Truncated = b[:opts.MaxBytes], true
	}
	if !utf8.Valid(trimPartialRune(a)) || !utf8.Valid(trimPartialRune(b)) {
		r.Kind = KindBinary
		return r
	}
	if r.Equal {
		return r
	}
	ops, approx := lineDiff(splitLines(a), splitLines(b), opts.MaxCells, opts.Context)
	r.Approximate = approx
	var cut bool
	r.Lines, cut = withContext(ops, opts.Context, opts.MaxLines)
	r.Truncated = r.Truncated || cut
	return r
}

// trimPartialRune drops an incomplete UTF-8 sequence that a cap may have cut.
func trimPartialRune(b []byte) []byte {
	for i := 1; i <= utf8.UTFMax && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := strings.TrimSuffix(string(b), "\n")
	return strings.Split(s, "\n")
}

type lineOp struct {
	op    string
	text  string
	count int // for LineSkip: unchanged lines folded away
}

// lineDiff returns the edit script from a to b. The common head and tail
// are matched directly (and all but ctx lines of each folded into a skip);
// the middle is diffed by longest common subsequence when its table fits
// maxCells, and otherwise replaced wholesale. The work is linear in the
// input plus at most maxCells table cells.
func lineDiff(a, b []string, maxCells, ctx int) ([]lineOp, bool) {
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < len(a)-head && tail < len(b)-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	var ops []lineOp
	if head > ctx {
		ops = append(ops, lineOp{op: LineSkip, count: head - ctx})
	}
	for _, s := range a[max(0, head-ctx):head] {
		ops = append(ops, lineOp{op: LineEqual, text: s})
	}
	ma, mb := a[head:len(a)-tail], b[head:len(b)-tail]
	approx := false
	n, m := len(ma), len(mb)
	if n > 0 && m > 0 && n <= maxCells/m && min(n, m) < 1<<16 {
		ops = append(ops, lcs(ma, mb)...)
	} else {
		approx = n > 0 && m > 0
		for _, s := range ma {
			ops = append(ops, lineOp{op: LineRemove, text: s})
		}
		for _, s := range mb {
			ops = append(ops, lineOp{op: LineAdd, text: s})
		}
	}
	end := len(a) - tail
	for _, s := range a[end:min(len(a), end+ctx)] {
		ops = append(ops, lineOp{op: LineEqual, text: s})
	}
	if tail > ctx {
		ops = append(ops, lineOp{op: LineSkip, count: tail - ctx})
	}
	return ops, approx
}

// lcs is the classic dynamic programme over an (n+1)×(m+1) table of uint16
// suffix lengths; callers keep n×m within MaxCells and min(n, m) < 65536.
func lcs(a, b []string) []lineOp {
	n, m := len(a), len(b)
	w := m + 1
	t := make([]uint16, (n+1)*w)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				t[i*w+j] = t[(i+1)*w+j+1] + 1
			case t[(i+1)*w+j] >= t[i*w+j+1]:
				t[i*w+j] = t[(i+1)*w+j]
			default:
				t[i*w+j] = t[i*w+j+1]
			}
		}
	}
	ops := make([]lineOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, lineOp{op: LineEqual, text: a[i]})
			i++
			j++
		case t[(i+1)*w+j] >= t[i*w+j+1]:
			ops = append(ops, lineOp{op: LineRemove, text: a[i]})
			i++
		default:
			ops = append(ops, lineOp{op: LineAdd, text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, lineOp{op: LineRemove, text: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, lineOp{op: LineAdd, text: b[j]})
	}
	return ops
}

// withContext keeps ctx unchanged lines around every change, folds the rest
// into skip lines and stops at maxLines.
func withContext(ops []lineOp, ctx, maxLines int) ([]Line, bool) {
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.op == LineEqual || op.op == LineSkip {
			continue
		}
		for k := max(0, i-ctx); k <= min(len(ops)-1, i+ctx); k++ {
			keep[k] = ops[k].op != LineSkip
		}
	}
	var out []Line
	skipped := 0
	for i, op := range ops {
		if !keep[i] {
			if op.op == LineSkip {
				skipped += op.count
			} else {
				skipped++
			}
			continue
		}
		if skipped > 0 {
			if len(out) >= maxLines {
				return out, true
			}
			out = append(out, Line{Op: LineSkip, Count: skipped})
			skipped = 0
		}
		if len(out) >= maxLines {
			return out, true
		}
		out = append(out, Line{Op: op.op, Text: op.text})
	}
	if skipped > 0 && len(out) < maxLines {
		out = append(out, Line{Op: LineSkip, Count: skipped})
	}
	return out, false
}
