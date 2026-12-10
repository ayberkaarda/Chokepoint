package capture

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults for New.
const (
	DefaultCapacity  = 1000
	DefaultBodyLimit = 64 << 10
	// DefaultHeaderLimit is the per-entry budget for the path, the query and
	// the headers of both directions (see WithHeaderLimit).
	DefaultHeaderLimit = 16 << 10
	// MinHeaderLimit is the smallest header budget WithHeaderLimit accepts.
	MinHeaderLimit = 1 << 10
	// DefaultListLimit is the page size List uses when limit is not positive.
	DefaultListLimit = 100
	// RedactedValue replaces every value of a redacted header.
	RedactedValue = "[REDACTED]"
)

// DefaultRedactHeaders returns the headers redacted when WithRedact is not
// used.
func DefaultRedactHeaders() []string {
	return []string{
		"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie",
		"X-Api-Key", "Api-Key", "X-Auth-Token", "X-Access-Token", "X-Refresh-Token",
		"X-Session-Token", "X-Csrf-Token", "X-Xsrf-Token", "X-Amz-Security-Token",
		"X-Goog-Api-Key", "X-Vault-Token", "X-Hub-Signature", "X-Hub-Signature-256",
	}
}

// DefaultRedactQuery returns the query parameters whose values are redacted
// when WithRedactQuery is not used.
func DefaultRedactQuery() []string {
	return []string{
		"access_token", "refresh_token", "id_token", "token", "api_key", "apikey", "key",
		"password", "passwd", "secret", "client_secret", "signature", "sig",
		"x-amz-signature", "x-amz-security-token", "x-amz-credential", "x-goog-signature",
		"x-goog-credential", "session", "sessionid", "auth",
	}
}

// Persister stores entries outside the process. Load returns up to max of
// the newest stored entries in any order. Save must not block: it returns
// false when it drops the entry. Close flushes what was saved and releases
// the persister.
type Persister interface {
	Load(max int) ([]Entry, error)
	Save(e Entry) bool
	Close() error
}

// Clearer is implemented by persisters that can delete what they stored.
// ClearThrough deletes every entry with an ID up to and including id,
// including entries still waiting to be written.
type Clearer interface {
	ClearThrough(id string)
}

// IsRedacted reports whether a header value is the redaction marker. Replay
// uses it to avoid sending the marker upstream as if it were a credential.
func IsRedacted(v string) bool { return v == RedactedValue }

// Option configures a Store.
type Option func(*options)

type options struct {
	capacity    int
	bodyLimit   int
	headerLimit int
	redact      []string
	redactQuery []string
	clock       func() time.Time
	persister   Persister

	sqlitePath string
	sqliteOpts []SQLiteOption
}

// WithCapacity sets how many entries the ring keeps (default 1000). Values
// below 1 are ignored.
func WithCapacity(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.capacity = n
		}
	}
}

// WithBodyLimit sets how many bytes of each body are kept (default 64 KiB).
// Zero keeps no body bytes; negative values are ignored.
func WithBodyLimit(bytes int) Option {
	return func(o *options) {
		if bytes >= 0 {
			o.bodyLimit = bytes
		}
	}
}

// WithHeaderLimit sets the per-entry budget, in bytes, for the request path,
// the query string and the headers of both directions (default 16 KiB;
// values below MinHeaderLimit are ignored). The path and the query may use an
// eighth of it each and are cut beyond that; the request headers get half of
// the budget minus what the path and query use, the response headers the
// other half. Headers that do not fit are left out whole. Either cut sets
// ReqHeaderTruncated or RespHeaderTruncated.
func WithHeaderLimit(bytes int) Option {
	return func(o *options) {
		if bytes >= MinHeaderLimit {
			o.headerLimit = bytes
		}
	}
}

// WithRedactQuery replaces the list of query parameters whose values are
// redacted in the stored query string. Names match case-insensitively. An
// empty list turns query redaction off.
func WithRedactQuery(params ...string) Option {
	return func(o *options) { o.redactQuery = append([]string(nil), params...) }
}

// WithRedact replaces the list of headers whose values are redacted. Names
// match case-insensitively. An empty list turns header redaction off.
func WithRedact(headers ...string) Option {
	return func(o *options) { o.redact = append([]string(nil), headers...) }
}

// WithClock sets the time source used for IDs and missing entry times.
func WithClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.clock = now
		}
	}
}

// WithPersister makes the store load entries from p on start and save every
// new entry to it. The store closes p on Close.
func WithPersister(p Persister) Option {
	return func(o *options) { o.persister = p }
}

// WithSQLite persists entries to the SQLite database at path, as
// OpenSQLite with opts would. An error opening it leaves the store in
// memory only and is reported by LoadErr, or returned by Open.
func WithSQLite(path string, opts ...SQLiteOption) Option {
	return func(o *options) {
		o.sqlitePath = path
		o.sqliteOpts = opts
	}
}

// Stats describes a Store.
type Stats struct {
	Len      int `json:"len"`
	Capacity int `json:"capacity"`
	// Dropped counts entries the persister refused (it was closed).
	Dropped uint64 `json:"dropped"`
	// Skipped counts entries the persister's queue replaced with newer ones
	// before a flush; with a queue at least as large as the capacity they
	// are entries the ring evicts anyway.
	Skipped uint64 `json:"skipped"`
	// WriteErrors counts entries lost because the persister failed to write
	// them; LastError is the persister's last problem.
	WriteErrors uint64 `json:"write_errors"`
	LastError   string `json:"last_error,omitempty"`
	Persistent  bool   `json:"persistent"`
}

// skipReporter is implemented by persisters that skip superseded entries.
type skipReporter interface{ Skipped() uint64 }

// failureReporter is implemented by persisters that count failed writes.
type failureReporter interface {
	Failed() uint64
	Err() error
}

// Store is a bounded ring of captured entries, safe for concurrent use.
type Store struct {
	capacity    int
	bodyLimit   int
	headerLimit int
	redact      map[string]bool // canonical header names
	redactQuery map[string]bool
	clock       func() time.Time
	persister   Persister
	loadErr     error
	dropped     atomic.Uint64
	closeOnce   sync.Once
	closed      atomic.Bool
	closeErr    error

	// Entries are immutable once stored, so readers may keep a pointer
	// after releasing mu.
	mu     sync.RWMutex
	buf    []*Entry // ring in ID order starting at start once full
	start  int
	lastNS int64
}

// New returns a Store. With a persister, it loads the newest stored entries
// first; a load error leaves the store empty and is reported by LoadErr.
func New(opts ...Option) *Store {
	o := options{
		capacity:    DefaultCapacity,
		bodyLimit:   DefaultBodyLimit,
		headerLimit: DefaultHeaderLimit,
		redact:      DefaultRedactHeaders(),
		redactQuery: DefaultRedactQuery(),
		clock:       time.Now,
	}
	for _, opt := range opts {
		opt(&o)
	}
	s := &Store{
		capacity:    o.capacity,
		bodyLimit:   o.bodyLimit,
		headerLimit: o.headerLimit,
		clock:       o.clock,
		persister:   o.persister,
		redactQuery: map[string]bool{},
	}
	s.redact = map[string]bool{}
	for _, h := range o.redact {
		if h = strings.TrimSpace(h); h != "" {
			s.redact[http.CanonicalHeaderKey(h)] = true
		}
	}
	for _, q := range o.redactQuery {
		if q = strings.TrimSpace(q); q != "" {
			s.redactQuery[strings.ToLower(q)] = true
		}
	}
	if o.sqlitePath != "" {
		// A queue at least as large as the ring: entries it skips are then
		// always entries the ring has evicted too. Explicit options win.
		sqlOpts := append([]SQLiteOption{WithQueueSize(max(DefaultQueueSize, o.capacity))}, o.sqliteOpts...)
		db, err := OpenSQLite(o.sqlitePath, sqlOpts...)
		if err != nil {
			s.loadErr = err
			return s
		}
		s.persister = db
	}
	if s.persister != nil {
		s.loadErr = s.load()
	}
	return s
}

// Open is New that also returns the persister's load error.
func Open(opts ...Option) (*Store, error) {
	s := New(opts...)
	return s, s.loadErr
}

// LoadErr returns the error from loading the persister in New, if any.
func (s *Store) LoadErr() error { return s.loadErr }

func (s *Store) load() error {
	entries, err := s.persister.Load(s.capacity)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	if len(entries) > s.capacity {
		entries = entries[len(entries)-s.capacity:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := ""
	for i := range entries {
		e := entries[i]
		if e.ID == "" || e.ID == prev {
			continue
		}
		prev = e.ID
		// Rows may predate the current limits and redaction lists.
		s.sanitize(&e)
		s.push(&e)
		if ns, ok := parseID(e.ID); ok && ns > s.lastNS {
			s.lastNS = ns
		}
	}
	return nil
}

// Add stores a copy of e and returns its new ID, replacing e.ID. It redacts
// headers, cuts bodies to the body limit (setting the truncated flags and
// raising the sizes to at least the given body lengths), sets Time to now
// when it is zero and evicts the oldest entry when the ring is full. Headers
// are copied; body slices within the limit are kept as they are, so callers
// must not modify them after Add.
func (s *Store) Add(e Entry) string {
	s.sanitize(&e)
	now := s.clock()
	if e.Time.IsZero() {
		e.Time = now
	}
	ns := now.UnixNano()
	s.mu.Lock()
	if ns <= s.lastNS {
		ns = s.lastNS + 1
	}
	s.lastNS = ns
	e.ID = formatID(ns)
	s.push(&e)
	s.mu.Unlock()
	if s.persister != nil && !s.closed.Load() && !s.persister.Save(e) {
		s.dropped.Add(1)
	}
	return e.ID
}

// push appends e, evicting the oldest entry when full. Callers hold mu.
func (s *Store) push(e *Entry) {
	if len(s.buf) < s.capacity {
		s.buf = append(s.buf, e)
		return
	}
	s.buf[s.start] = e
	s.start = (s.start + 1) % s.capacity
}

// at returns the i-th oldest entry. Callers hold mu.
func (s *Store) at(i int) *Entry {
	return s.buf[(s.start+i)%len(s.buf)]
}

func (s *Store) sanitize(e *Entry) {
	eighth := s.headerLimit / 8
	if len(e.Path) > eighth {
		e.Path, e.ReqHeaderTruncated = e.Path[:eighth], true
	}
	e.Query = s.redactQueryString(e.Query)
	if len(e.Query) > eighth {
		e.Query, e.ReqHeaderTruncated = e.Query[:eighth], true
	}
	var cut bool
	e.ReqHeader, cut = s.redactHeader(e.ReqHeader, s.headerLimit/2-len(e.Path)-len(e.Query))
	e.ReqHeaderTruncated = e.ReqHeaderTruncated || cut
	e.RespHeader, cut = s.redactHeader(e.RespHeader, s.headerLimit/2)
	e.RespHeaderTruncated = e.RespHeaderTruncated || cut
	e.ReqBody, e.ReqTruncated, e.ReqSize = s.capBody(e.ReqBody, e.ReqTruncated, e.ReqSize)
	e.RespBody, e.RespTruncated, e.RespSize = s.capBody(e.RespBody, e.RespTruncated, e.RespSize)
}

func (s *Store) capBody(b []byte, truncated bool, size int64) ([]byte, bool, int64) {
	if int64(len(b)) > size {
		size = int64(len(b))
	}
	if len(b) > s.bodyLimit {
		truncated = true
		b = b[:s.bodyLimit]
	}
	if len(b) == 0 {
		return nil, truncated, size
	}
	if cap(b) > s.bodyLimit {
		// Do not pin a larger backing array than the limit.
		b = cloneBytes(b)
	}
	return b, truncated, size
}

// urlHeaders carry URLs whose query strings get the query redaction.
var urlHeaders = []string{"Referer", "Location", "Content-Location"}

// redactHeader returns a copy of h with redacted values replaced (and the
// query strings of URL headers redacted), then keeps headers in name order
// while their names and values, measured after redaction, fit in budget
// bytes. cut reports whether a header was left out.
func (s *Store) redactHeader(h http.Header, budget int) (c http.Header, cut bool) {
	if h == nil {
		return nil, false
	}
	c = h.Clone()
	size := 0
	for k, vs := range c {
		// CanonicalHeaderKey does not allocate for keys already canonical.
		if s.redact[http.CanonicalHeaderKey(k)] {
			for i := range vs {
				vs[i] = RedactedValue
			}
		}
		size += headerSize(k, vs)
	}
	for _, k := range urlHeaders {
		vs := c[k]
		for i, v := range vs {
			before := len(v)
			vs[i] = s.redactURL(v)
			size += len(vs[i]) - before
		}
	}
	if size <= budget {
		return c, false
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := headerSize(k, c[k])
		if n > budget {
			delete(c, k)
			cut = true
			continue
		}
		budget -= n
	}
	return c, cut
}

// redactURL applies the query redaction to the query part of a URL value.
func (s *Store) redactURL(v string) string {
	i := strings.IndexByte(v, '?')
	if i < 0 {
		return v
	}
	end := len(v)
	if j := strings.IndexByte(v[i:], '#'); j >= 0 {
		end = i + j
	}
	q := v[i+1 : end]
	r := s.redactQueryString(q)
	if r == q {
		return v
	}
	return v[:i+1] + r + v[end:]
}

func headerSize(k string, vs []string) int {
	n := len(k)
	for _, v := range vs {
		n += len(v) + 2
	}
	return n
}

// redactQueryString replaces the values of listed parameters in a raw
// query string with RedactedValue, keeping everything else byte for byte.
func (s *Store) redactQueryString(q string) string {
	if q == "" || len(s.redactQuery) == 0 {
		return q
	}
	var sb strings.Builder
	changed := false
	for i, part := range strings.Split(q, "&") {
		if i > 0 {
			sb.WriteByte('&')
		}
		name, _, hasValue := strings.Cut(part, "=")
		if un, err := url.QueryUnescape(name); err == nil {
			name = un
		}
		if hasValue && s.redactQuery[strings.ToLower(name)] {
			sb.WriteString(part[:strings.IndexByte(part, '=')+1])
			sb.WriteString(RedactedValue)
			changed = true
			continue
		}
		sb.WriteString(part)
	}
	if !changed {
		return q
	}
	return sb.String()
}

// search returns the number of entries with an ID below id. Callers hold mu.
func (s *Store) search(id string) int {
	return sort.Search(len(s.buf), func(i int) bool { return s.at(i).ID >= id })
}

// Get returns a deep copy of the entry with the given ID.
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i := s.search(id)
	if i == len(s.buf) || s.at(i).ID != id {
		return Entry{}, false
	}
	return s.at(i).Clone(), true
}

// List returns up to limit summaries of entries matching f, newest first.
// With a non-empty before, only entries with an ID below it are considered,
// so passing the last ID of a page fetches the next one. A limit below 1
// means DefaultListLimit. List has no time budget; see Page.
func (s *Store) List(f Filter, limit int, before string) []Summary {
	return s.Page(f, limit, before, 0).Summaries
}

// Page is one page of List results.
type Page struct {
	Summaries []Summary
	// Next is the cursor for the following page (pass it as before), or ""
	// when every older entry has been examined.
	Next string
	// Partial is set when the time budget ran out before the page was full:
	// entries older than Next were not examined yet.
	Partial bool
}

// Page is List with a time budget: when matching takes longer than budget
// (zero or negative: no budget) it stops and returns what it found with
// Partial set. The store lock is held only to copy the entry pointers, never
// while filters run, so a slow filter cannot hold up Add.
func (s *Store) Page(f Filter, limit int, before string, budget time.Duration) Page {
	if limit < 1 {
		limit = DefaultListLimit
	}
	s.mu.RLock()
	end := len(s.buf)
	if before != "" {
		end = s.search(before)
	}
	snap := make([]*Entry, end)
	for i := range snap {
		snap[i] = s.at(i)
	}
	s.mu.RUnlock()

	var deadline time.Time
	if budget > 0 {
		deadline = time.Now().Add(budget)
	}
	p := Page{Summaries: make([]Summary, 0, min(limit, end))}
	for i := end - 1; i >= 0; i-- {
		if len(p.Summaries) == limit {
			p.Next = p.Summaries[limit-1].ID
			return p
		}
		if !deadline.IsZero() && i%8 == 0 && time.Now().After(deadline) && i < end-1 {
			p.Next, p.Partial = snap[i+1].ID, true
			return p
		}
		if e := snap[i]; f.Match(e) {
			p.Summaries = append(p.Summaries, e.Summary())
		}
	}
	return p
}

// Clear removes every entry and returns how many the ring held. When the
// persister implements Clearer, the entries it stored are deleted too. IDs
// assigned after Clear still sort after the cleared ones.
func (s *Store) Clear() int {
	s.mu.Lock()
	n := len(s.buf)
	clear(s.buf)
	s.buf = s.buf[:0]
	s.start = 0
	last := s.lastNS
	s.mu.Unlock()
	// Entries added before the lock was taken but saved after this point
	// have IDs up to last, so the persister skips them as well.
	if c, ok := s.persister.(Clearer); ok && last > 0 && !s.closed.Load() {
		c.ClearThrough(formatID(last))
	}
	return n
}

// Len returns the number of stored entries.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.buf)
}

// Stats returns the store's size, capacity and persistence drop count.
func (s *Store) Stats() Stats {
	st := Stats{
		Len:        s.Len(),
		Capacity:   s.capacity,
		Dropped:    s.dropped.Load(),
		Persistent: s.persister != nil,
	}
	if sr, ok := s.persister.(skipReporter); ok {
		st.Skipped = sr.Skipped()
	}
	if fr, ok := s.persister.(failureReporter); ok {
		st.WriteErrors = fr.Failed()
		if err := fr.Err(); err != nil {
			st.LastError = err.Error()
		}
	}
	return st
}

// Close closes the persister, if any, after it has written queued entries.
// The in-memory ring stays readable and Add keeps working without
// persistence. Close is idempotent.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.persister != nil {
			s.closeErr = s.persister.Close()
		}
	})
	return s.closeErr
}

// formatID returns ns, which is never negative, as 16 lower-case hex
// digits.
func formatID(ns int64) string {
	const digits = "0123456789abcdef"
	var b [16]byte
	for i := len(b) - 1; i >= 0; i-- {
		b[i] = digits[ns&0xf]
		ns >>= 4
	}
	return string(b[:])
}

func parseID(id string) (int64, bool) {
	if len(id) != 16 {
		return 0, false
	}
	v, err := strconv.ParseUint(id, 16, 64)
	if err != nil || v > 1<<63-1 {
		return 0, false
	}
	return int64(v), true
}
