package capture

import (
	"bytes"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHeaderBudget(t *testing.T) {
	s := New(WithHeaderLimit(4096), WithBodyLimit(16))
	big := strings.Repeat("v", 3000)
	e, _ := s.Get(s.Add(Entry{
		Path:       "/" + strings.Repeat("p", 2000),
		Query:      "q=" + strings.Repeat("x", 2000),
		ReqHeader:  http.Header{"A-Small": {"1"}, "B-Big": {big}, "C-Big": {big}},
		RespHeader: http.Header{"Content-Type": {"text/plain"}, "X-Huge": {strings.Repeat("h", 5000)}},
	}))
	if len(e.Path) != 512 || len(e.Query) != 512 || !e.ReqHeaderTruncated {
		t.Fatalf("path %d query %d cut %v", len(e.Path), len(e.Query), e.ReqHeaderTruncated)
	}
	if e.ReqHeader.Get("A-Small") != "1" || e.ReqHeader.Get("B-Big") != "" || e.ReqHeader.Get("C-Big") != "" {
		t.Fatalf("request headers kept: %v", keys(e.ReqHeader))
	}
	if !e.RespHeaderTruncated || e.RespHeader.Get("Content-Type") != "text/plain" || e.RespHeader.Get("X-Huge") != "" {
		t.Fatalf("response headers %v cut %v", keys(e.RespHeader), e.RespHeaderTruncated)
	}
	size := len(e.Path) + len(e.Query)
	for _, h := range []http.Header{e.ReqHeader, e.RespHeader} {
		for k, vs := range h {
			size += headerSize(k, vs)
		}
	}
	if size > 4096 {
		t.Fatalf("entry keeps %d bytes of path, query and headers, budget 4096", size)
	}
	// Small entries are untouched and unflagged.
	e, _ = s.Get(s.Add(Entry{Path: "/x", ReqHeader: http.Header{"A": {"b"}}}))
	if e.ReqHeaderTruncated || e.RespHeaderTruncated || e.ReqHeader.Get("A") != "b" {
		t.Fatalf("small entry changed: %+v", e)
	}
	if sum := e.Summary(); sum.HeadersTruncated {
		t.Fatal("small entry flagged")
	}
}

func keys(h http.Header) []string {
	var out []string
	for k := range h {
		out = append(out, k)
	}
	return out
}

func TestDefaultRedactionCoversCommonCredentials(t *testing.T) {
	s := New()
	h := http.Header{}
	for _, k := range []string{"X-Auth-Token", "Api-Key", "X-Csrf-Token", "X-Amz-Security-Token", "X-Goog-Api-Key"} {
		h.Set(k, "secret-"+k)
	}
	e, _ := s.Get(s.Add(Entry{ReqHeader: h, Query: "a=1&access_token=qs&API_KEY=k2&x=%73ecret&Signature=s&key"}))
	for k := range h {
		if got := e.ReqHeader.Get(k); got != RedactedValue {
			t.Errorf("%s = %q", k, got)
		}
	}
	want := "a=1&access_token=" + RedactedValue + "&API_KEY=" + RedactedValue + "&x=%73ecret&Signature=" + RedactedValue + "&key"
	if e.Query != want {
		t.Errorf("query = %q, want %q", e.Query, want)
	}
	off := New(WithRedactQuery())
	if e, _ := off.Get(off.Add(Entry{Query: "token=t"})); e.Query != "token=t" {
		t.Errorf("query redaction off: %q", e.Query)
	}
}

func TestLoadAppliesCurrentLimitsAndRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	s, err := Open(WithSQLite(path), WithBodyLimit(1024), WithRedact())
	if err != nil {
		t.Fatal(err)
	}
	s.Add(Entry{ReqBody: bytes.Repeat([]byte("b"), 500), ReqHeader: http.Header{"X-New-Secret": {"v"}}, Query: "token=t"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopened with a smaller body limit and a wider redaction list.
	s, err = Open(WithSQLite(path), WithBodyLimit(10), WithRedact("X-New-Secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	list := s.List(Filter{}, 1, "")
	if len(list) != 1 {
		t.Fatal("nothing loaded")
	}
	e, _ := s.Get(list[0].ID)
	if len(e.ReqBody) != 10 || !e.ReqTruncated || e.ReqSize != 500 {
		t.Errorf("loaded body %d truncated %v size %d", len(e.ReqBody), e.ReqTruncated, e.ReqSize)
	}
	if e.ReqHeader.Get("X-New-Secret") != RedactedValue || e.Query != "token="+RedactedValue {
		t.Errorf("loaded entry not redacted: %v %q", e.ReqHeader, e.Query)
	}
}

func TestSQLiteFileModeAndPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "capture.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(WithSQLite(path))
	if err != nil {
		t.Fatal(err)
	}
	s.Add(Entry{Path: "/x"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(path + "*")
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil {
			t.Fatal(err)
		}
		if mode := fi.Mode().Perm(); mode&0o077 != 0 {
			t.Errorf("%s has mode %o", filepath.Base(m), mode)
		}
	}
	for _, bad := range []string{"", filepath.Join(dir, "a.db?_pragma=x"), filepath.Join(dir, "a#b"), "file:" + path} {
		if _, err := OpenSQLite(bad); err == nil {
			t.Errorf("path %q accepted", bad)
		}
	}
}

func TestSQLiteWriteFailuresAreCounted(t *testing.T) {
	var logged bytes.Buffer
	db := openTestDB(t, filepath.Join(t.TempDir(), "capture.db"),
		WithLogger(slog.New(slog.NewTextHandler(&syncWriter{w: &logged}, nil))))
	var once sync.Once
	db.beforeWrite = func() { once.Do(func() { _ = db.db.Close() }) } // every write fails from now on
	s, err := Open(WithPersister(db))
	if err != nil {
		t.Fatal(err)
	}
	s.Add(Entry{Path: "/a"})
	s.Add(Entry{Path: "/b"})
	_ = s.Close()
	st := s.Stats()
	if st.WriteErrors == 0 || st.LastError == "" {
		t.Fatalf("stats after failed writes: %+v", st)
	}
	if !strings.Contains(logged.String(), "sqlite write failed") {
		t.Fatalf("no log line: %q", logged.String())
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// TestSlowListDoesNotBlockAdd: filters run outside the store lock, so an
// Add during a long listing is not held up.
func TestSlowListDoesNotBlockAdd(t *testing.T) {
	s := New(WithCapacity(60))
	body := bytes.Repeat([]byte("a"), DefaultBodyLimit)
	for range 60 {
		s.Add(Entry{ReqBody: body, RespBody: body})
	}
	// Negated terms that never match make every entry expensive.
	q := strings.Repeat(`-"aaaaaaaaaaaaaaaaaaab" `, 10)
	f, err := ParseFilter(q)
	if err != nil {
		t.Fatal(err)
	}
	listing := make(chan time.Duration)
	go func() {
		start := time.Now()
		s.Page(f, 1000, "", 0)
		listing <- time.Since(start)
	}()
	time.Sleep(20 * time.Millisecond)
	var worst time.Duration
	for range 20 {
		start := time.Now()
		s.Add(Entry{Path: "/during"})
		worst = max(worst, time.Since(start))
	}
	took := <-listing
	if worst > 50*time.Millisecond && worst > took/4 {
		t.Fatalf("Add blocked for %s while a %s listing ran", worst, took)
	}
	t.Logf("listing %s, worst Add %s", took, worst)
}

func TestPageBudgetReturnsPartial(t *testing.T) {
	s := New(WithCapacity(300))
	body := bytes.Repeat([]byte("a"), 4<<10)
	for range 300 {
		s.Add(Entry{RespBody: body})
	}
	f, _ := ParseFilter(strings.Repeat(`-"aaaaaaaaaaaaaaaaab" `, 4))
	p := s.Page(f, 1000, "", time.Nanosecond) // runs out after the first check
	if !p.Partial || p.Next == "" {
		t.Fatalf("partial %v next %q after %d summaries", p.Partial, p.Next, len(p.Summaries))
	}
	// The cursor continues below the last examined entry, and a page
	// without a budget finishes.
	rest := s.Page(f, 1000, p.Next, 0)
	if rest.Partial || len(p.Summaries)+len(rest.Summaries) != 300 {
		t.Fatalf("pages hold %d+%d of 300", len(p.Summaries), len(rest.Summaries))
	}
	// A full page names the cursor of the next one.
	full := s.Page(Filter{}, 10, "", 0)
	if len(full.Summaries) != 10 || full.Next != full.Summaries[9].ID || full.Partial {
		t.Fatalf("full page: %d next %q", len(full.Summaries), full.Next)
	}
}

func TestTextSearchIsLinear(t *testing.T) {
	// The naive scan is quadratic on this input; KMP is not.
	hay := bytes.Repeat([]byte("a"), 4<<20)
	f, _ := ParseFilter(`"` + strings.Repeat("a", 1000) + `b"`)
	start := time.Now()
	if f.Match(&Entry{RespBody: hay}) {
		t.Fatal("matched")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("search took %s", d)
	}
	g, _ := ParseFilter(`"AaB"`)
	if !g.Match(&Entry{ReqBody: []byte("xxaAAbyy")}) {
		t.Fatal("folded match missed")
	}
}

func TestCapBufferSeal(t *testing.T) {
	b := NewCapBuffer(4)
	_, _ = b.Write([]byte("ab"))
	kept, total, cut := b.Seal()
	_, _ = b.Write([]byte("cdef"))
	if string(kept) != "ab" || total != 2 || cut || b.Total() != 2 || string(b.Bytes()) != "ab" {
		t.Fatalf("after seal: %q %d %v, now %q %d", kept, total, cut, b.Bytes(), b.Total())
	}
	b.Reset()
	_, _ = b.Write([]byte("xyz"))
	if string(b.Bytes()) != "xyz" {
		t.Fatal("reset did not unseal")
	}
}

func TestCapBufferGrow(t *testing.T) {
	b := NewCapBuffer(8)
	b.Grow(1 << 20)
	_, _ = b.Write([]byte("abcdefghij"))
	if got := b.Bytes(); string(got) != "abcdefgh" || cap(got) > 8 {
		t.Fatalf("kept %q with capacity %d", got, cap(got))
	}
}

func TestBudgetMeasuredAfterRedaction(t *testing.T) {
	s := New(WithHeaderLimit(MinHeaderLimit))
	e, _ := s.Get(s.Add(Entry{ReqHeader: http.Header{
		"Cookie": {strings.Repeat("c", 8000)}, "Authorization": {"Bearer " + strings.Repeat("j", 8000)}, "Accept": {"*/*"},
	}}))
	if e.ReqHeaderTruncated || e.ReqHeader.Get("Cookie") != RedactedValue || e.ReqHeader.Get("Accept") != "*/*" {
		t.Fatalf("large redacted headers cut the entry: cut %v, %v", e.ReqHeaderTruncated, keys(e.ReqHeader))
	}
}

func TestURLHeadersQueryRedacted(t *testing.T) {
	s := New()
	e, _ := s.Get(s.Add(Entry{
		ReqHeader:  http.Header{"Referer": {"http://app/cb?access_token=SECRET&x=1#frag"}},
		RespHeader: http.Header{"Location": {"/next?code=1&token=SECRET2"}},
	}))
	if got := e.ReqHeader.Get("Referer"); got != "http://app/cb?access_token="+RedactedValue+"&x=1#frag" {
		t.Errorf("Referer = %q", got)
	}
	if got := e.RespHeader.Get("Location"); got != "/next?code=1&token="+RedactedValue {
		t.Errorf("Location = %q", got)
	}
}

// TestSQLiteQueueKeepsNewest: a full queue drops its oldest entry, not the
// new one, and the default queue is at least the store's capacity.
func TestSQLiteQueueKeepsNewest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	db := openTestDB(t, path, WithQueueSize(2), WithFlushInterval(time.Hour))
	for _, id := range []string{"0000000000000001", "0000000000000002", "0000000000000003"} {
		db.Save(Entry{ID: id, Path: "/" + id})
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openTestDB(t, path)
	defer db.Close()
	got, err := db.Load(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "0000000000000003" || got[1].ID != "0000000000000002" {
		t.Fatalf("written %d entries: %+v", len(got), got)
	}

	s, err := Open(WithCapacity(5000), WithSQLite(filepath.Join(t.TempDir(), "big.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if q := len(s.persister.(*SQLite).ring); q != 5000 {
		t.Fatalf("queue size %d, want the capacity 5000", q)
	}
}
