package capture

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Limits on filter input.
const (
	MaxFilterLen   = 1024
	MaxFilterTerms = 32
)

// SyntaxError is a filter parse error. Pos is the 1-based byte column the
// problem starts at.
type SyntaxError struct {
	Pos int
	Msg string
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("filter: column %d: %s", e.Pos, e.Msg)
}

// errAt builds a SyntaxError for the 0-based byte offset i.
func errAt(i int, format string, args ...any) error {
	return &SyntaxError{Pos: i + 1, Msg: fmt.Sprintf(format, args...)}
}

type fieldKind uint8

const (
	fieldText fieldKind = iota
	fieldRoute
	fieldPath
	fieldMethod
	fieldHost
	fieldUpstream
	fieldStatus
	fieldLatency
	fieldFault
)

var fieldNames = map[string]fieldKind{
	"route":    fieldRoute,
	"path":     fieldPath,
	"method":   fieldMethod,
	"host":     fieldHost,
	"upstream": fieldUpstream,
	"status":   fieldStatus,
	"latency":  fieldLatency,
	"fault":    fieldFault,
}

const knownFields = "route, path, method, host, upstream, status, latency, fault"

type cmpOp uint8

const (
	opEq cmpOp = iota
	opGt
	opGe
	opLt
	opLe
)

func (o cmpOp) holds(a, b int64) bool {
	switch o {
	case opGt:
		return a > b
	case opGe:
		return a >= b
	case opLt:
		return a < b
	case opLe:
		return a <= b
	default:
		return a == b
	}
}

type term struct {
	kind    fieldKind
	neg     bool
	pattern string   // route, path, host, upstream; text (lower-cased)
	fail    []int    // text: KMP failure table of pattern
	methods []string // upper-cased
	op      cmpOp
	num     int64 // status code or latency in nanoseconds
	class   int   // status class 1..9, or 0 for none
}

// Filter selects entries. The zero value matches everything. Build one with
// ParseFilter.
type Filter struct {
	src   string
	terms []term
}

// String returns the source the filter was parsed from.
func (f Filter) String() string { return f.src }

// Empty reports whether f has no terms and so matches every entry.
func (f Filter) Empty() bool { return len(f.terms) == 0 }

// Match reports whether e satisfies every term of f.
func (f Filter) Match(e *Entry) bool {
	for i := range f.terms {
		t := &f.terms[i]
		if t.match(e) == t.neg {
			return false
		}
	}
	return true
}

func (t *term) match(e *Entry) bool {
	switch t.kind {
	case fieldRoute:
		return wildcard(t.pattern, e.Route, false)
	case fieldPath:
		return wildcard(t.pattern, e.Path, false)
	case fieldHost:
		return wildcard(t.pattern, e.Host, true)
	case fieldUpstream:
		return wildcard(t.pattern, e.Upstream, true)
	case fieldMethod:
		for _, m := range t.methods {
			if strings.EqualFold(m, e.Method) {
				return true
			}
		}
		return false
	case fieldStatus:
		if t.class != 0 {
			return e.Status/100 == t.class
		}
		return t.op.holds(int64(e.Status), t.num)
	case fieldLatency:
		return t.op.holds(int64(e.Duration), t.num)
	case fieldFault:
		if t.pattern == "any" {
			return e.Fault != ""
		}
		for _, k := range strings.Split(e.Fault, ",") {
			if k == t.pattern {
				return true
			}
		}
		return false
	default:
		return containsFold(e.Path, t.pattern, t.fail) ||
			containsFold(e.Query, t.pattern, t.fail) ||
			containsFold(e.ReqBody, t.pattern, t.fail) ||
			containsFold(e.RespBody, t.pattern, t.fail)
	}
}

// ParseFilter parses the filter language described in the package comment.
func ParseFilter(q string) (Filter, error) {
	if len(q) > MaxFilterLen {
		return Filter{}, errAt(MaxFilterLen, "filter is %d bytes long; the limit is %d", len(q), MaxFilterLen)
	}
	f := Filter{src: q}
	p := 0
	for {
		for p < len(q) && isSpace(q[p]) {
			p++
		}
		if p >= len(q) {
			break
		}
		if len(f.terms) == MaxFilterTerms {
			return Filter{}, errAt(p, "too many terms; the limit is %d", MaxFilterTerms)
		}
		t, next, err := parseTerm(q, p)
		if err != nil {
			return Filter{}, err
		}
		f.terms = append(f.terms, t)
		p = next
	}
	return f, nil
}

// parseTerm parses one term starting at q[p], which is not a space, and
// returns it with the offset just past it.
func parseTerm(q string, p int) (term, int, error) {
	start := p
	neg := false
	if q[p] == '-' {
		neg = true
		p++
		if p >= len(q) || isSpace(q[p]) {
			return term{}, 0, errAt(start, `"-" must be followed by a term`)
		}
	}
	if q[p] == '"' {
		text, next, err := parseQuoted(q, p)
		if err != nil {
			return term{}, 0, err
		}
		t := textTerm(text)
		t.neg = neg
		return t, next, nil
	}
	i := p
	for i < len(q) && !isSpace(q[i]) && q[i] != ':' && q[i] != '"' {
		i++
	}
	if i < len(q) && q[i] == ':' && isFieldName(q[p:i]) {
		kind, ok := fieldNames[strings.ToLower(q[p:i])]
		if !ok {
			return term{}, 0, errAt(p, "unknown field %q (known: %s); quote the term to search for it as text", q[p:i], knownFields)
		}
		vp := i + 1
		var val string
		var next int
		if vp < len(q) && q[vp] == '"' {
			var err error
			if val, next, err = parseQuoted(q, vp); err != nil {
				return term{}, 0, err
			}
		} else {
			next = vp
			for next < len(q) && !isSpace(q[next]) {
				next++
			}
			val = q[vp:next]
			if val == "" {
				return term{}, 0, errAt(vp, "missing value after %q", q[p:vp])
			}
		}
		t, err := fieldTerm(kind, q[p:i], val, vp)
		if err != nil {
			return term{}, 0, err
		}
		t.neg = neg
		return t, next, nil
	}
	next := p
	for next < len(q) && !isSpace(q[next]) {
		next++
	}
	t := textTerm(q[p:next])
	t.neg = neg
	return t, next, nil
}

// parseQuoted parses a quoted string starting at the quote q[p]. The
// closing quote must be followed by a space or the end of the filter.
func parseQuoted(q string, p int) (string, int, error) {
	var b strings.Builder
	i := p + 1
	for {
		if i >= len(q) {
			return "", 0, errAt(p, "unterminated quote")
		}
		c := q[i]
		if c == '"' {
			i++
			break
		}
		if c == '\\' && i+1 < len(q) && (q[i+1] == '"' || q[i+1] == '\\') {
			b.WriteByte(q[i+1])
			i += 2
			continue
		}
		b.WriteByte(c)
		i++
	}
	if i < len(q) && !isSpace(q[i]) {
		return "", 0, errAt(i, "expected a space after the closing quote")
	}
	if b.Len() == 0 {
		return "", 0, errAt(p, "empty quoted text")
	}
	return b.String(), i, nil
}

func textTerm(s string) term {
	lower := strings.ToLower(s)
	return term{kind: fieldText, pattern: lower, fail: failureTable(lower)}
}

// failureTable is the Knuth-Morris-Pratt prefix function of p.
func failureTable(p string) []int {
	f := make([]int, len(p))
	k := 0
	for i := 1; i < len(p); i++ {
		for k > 0 && p[i] != p[k] {
			k = f[k-1]
		}
		if p[i] == p[k] {
			k++
		}
		f[i] = k
	}
	return f
}

// fieldTerm builds a term for key:val, where val starts at offset vp.
func fieldTerm(kind fieldKind, key, val string, vp int) (term, error) {
	t := term{kind: kind}
	switch kind {
	case fieldRoute, fieldPath:
		t.pattern = val
	case fieldFault:
		t.pattern = strings.ToLower(val)
		switch t.pattern {
		case "delay", "status", "drop", "any":
		default:
			return term{}, errAt(vp, "bad fault %q: use delay, status, drop or any", val)
		}
	case fieldHost, fieldUpstream:
		t.pattern = strings.ToLower(val)
	case fieldMethod:
		for _, m := range strings.Split(val, ",") {
			m = strings.TrimSpace(m)
			if m == "" {
				return term{}, errAt(vp, "empty method in %q", val)
			}
			t.methods = append(t.methods, strings.ToUpper(m))
		}
	case fieldStatus:
		op, rest := parseOp(val)
		if op == opEq && len(rest) == 3 && rest[0] >= '1' && rest[0] <= '9' &&
			(rest[1] == 'x' || rest[1] == 'X') && (rest[2] == 'x' || rest[2] == 'X') {
			t.class = int(rest[0] - '0')
			return t, nil
		}
		n, ok := parseStatus(rest)
		if !ok {
			return term{}, errAt(vp, "bad status %q: use a code like 503, a class like 5xx or a comparison like >=400", val)
		}
		t.op, t.num = op, n
	case fieldLatency:
		op, rest := parseOp(val)
		if op == opEq {
			return term{}, errAt(vp, "latency needs a comparison, for example %s:>300ms", key)
		}
		d, ok := parseLatency(rest)
		if !ok {
			return term{}, errAt(vp+len(val)-len(rest), "bad duration %q: use a value like 300ms, 1.5s or 250 (milliseconds)", rest)
		}
		t.op, t.num = op, int64(d)
	}
	return t, nil
}

func parseOp(s string) (cmpOp, string) {
	switch {
	case strings.HasPrefix(s, ">="):
		return opGe, s[2:]
	case strings.HasPrefix(s, "<="):
		return opLe, s[2:]
	case strings.HasPrefix(s, ">"):
		return opGt, s[1:]
	case strings.HasPrefix(s, "<"):
		return opLt, s[1:]
	}
	return opEq, s
}

func parseStatus(s string) (int64, bool) {
	if s == "" || len(s) > 3 {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int64(s[i]-'0')
	}
	return n, true
}

// parseLatency parses a Go duration, or a bare number of milliseconds.
func parseLatency(s string) (time.Duration, bool) {
	if s == "" {
		return 0, false
	}
	if ms, err := strconv.ParseFloat(s, 64); err == nil {
		if ms < 0 || ms > float64(time.Duration(1<<63-1)/time.Millisecond) || math.IsNaN(ms) {
			return 0, false
		}
		return time.Duration(ms * float64(time.Millisecond)), true
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isFieldName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// containsFold reports whether h contains the lower-cased needle, folding
// ASCII letters of h. It is Knuth-Morris-Pratt over the folded bytes, so the
// work is linear in len(h) whatever the needle, and it never allocates.
// Non-ASCII bytes compare exactly: a lower-case non-ASCII needle matches
// lower-case text only.
func containsFold[T string | []byte](h T, needle string, fail []int) bool {
	n := len(needle)
	if n == 0 {
		return true
	}
	k := 0
	for i := 0; i < len(h); i++ {
		c := lowerASCII(h[i])
		for k > 0 && c != needle[k] {
			k = fail[k-1]
		}
		if c == needle[k] {
			k++
			if k == n {
				return true
			}
		}
	}
	return false
}

// wildcard reports whether s matches pattern, where * matches any run of
// bytes and everything else matches itself (ignoring ASCII case with fold).
func wildcard(pattern, s string, fold bool) bool {
	px, sx := 0, 0
	star, mark := -1, 0
	for sx < len(s) {
		switch {
		case px < len(pattern) && pattern[px] == '*':
			star, mark = px, sx
			px++
		case px < len(pattern) && sameByte(pattern[px], s[sx], fold):
			px++
			sx++
		case star >= 0:
			mark++
			px, sx = star+1, mark
		default:
			return false
		}
	}
	for px < len(pattern) && pattern[px] == '*' {
		px++
	}
	return px == len(pattern)
}

func sameByte(a, b byte, fold bool) bool {
	if fold {
		return lowerASCII(a) == lowerASCII(b)
	}
	return a == b
}
