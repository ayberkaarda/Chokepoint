package capture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC)

func fixedClock() func() time.Time { return func() time.Time { return t0 } }

func ids(sums []Summary) []string {
	out := make([]string, len(sums))
	for i, s := range sums {
		out[i] = s.ID
	}
	return out
}

func TestAddAssignsOrderedUniqueIDs(t *testing.T) {
	s := New(WithClock(fixedClock()))
	var prev string
	for i := 0; i < 100; i++ {
		id := s.Add(Entry{ID: "ignored", Path: fmt.Sprint(i)})
		if len(id) != 16 || id <= prev {
			t.Fatalf("id %d = %q after %q", i, id, prev)
		}
		prev = id
	}
	e, ok := s.Get(prev)
	if !ok || e.Path != "99" || !e.Time.Equal(t0) {
		t.Fatalf("Get(%q) = %+v, %v", prev, e, ok)
	}
	if _, ok := s.Get("nope"); ok {
		t.Fatal("Get of unknown id succeeded")
	}
}

func TestAddKeepsGivenTime(t *testing.T) {
	s := New(WithClock(fixedClock()))
	when := t0.Add(-time.Hour)
	e, _ := s.Get(s.Add(Entry{Time: when}))
	if !e.Time.Equal(when) {
		t.Fatalf("time = %v, want %v", e.Time, when)
	}
}

func TestRingEvictionAndPaging(t *testing.T) {
	s := New(WithCapacity(5), WithClock(fixedClock()))
	var all []string
	for i := 0; i < 12; i++ {
		all = append(all, s.Add(Entry{Path: fmt.Sprintf("/%d", i), Status: 200 + i%2}))
	}
	if s.Len() != 5 {
		t.Fatalf("Len = %d, want 5", s.Len())
	}
	for _, id := range all[:7] {
		if _, ok := s.Get(id); ok {
			t.Fatalf("evicted %s still present", id)
		}
	}
	for _, id := range all[7:] {
		if _, ok := s.Get(id); !ok {
			t.Fatalf("kept %s missing", id)
		}
	}
	page1 := s.List(Filter{}, 2, "")
	if got, want := ids(page1), []string{all[11], all[10]}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("page1 = %v, want %v", got, want)
	}
	page2 := s.List(Filter{}, 2, page1[1].ID)
	if got, want := ids(page2), []string{all[9], all[8]}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("page2 = %v, want %v", got, want)
	}
	page3 := s.List(Filter{}, 2, page2[1].ID)
	if got, want := ids(page3), []string{all[7]}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("page3 = %v, want %v", got, want)
	}
	if got := s.List(Filter{}, 2, all[7]); len(got) != 0 {
		t.Fatalf("past the end = %v", ids(got))
	}
	// A cursor that was evicted still pages correctly.
	if got := s.List(Filter{}, 10, all[2]); len(got) != 0 {
		t.Fatalf("evicted cursor = %v", ids(got))
	}
	// Default limit and a filter.
	f, err := ParseFilter("status:201")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(s.List(f, 0, "")), []string{all[11], all[9], all[7]}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("filtered = %v, want %v", got, want)
	}
}

func TestRedaction(t *testing.T) {
	s := New()
	req := http.Header{
		"Authorization": {"Bearer a", "Bearer b"},
		"cookie":        {"sid=1"}, // non-canonical key
		"X-API-KEY":     {"k"},
		"Accept":        {"*/*"},
	}
	resp := http.Header{"Set-Cookie": {"a=1", "b=2"}, "Content-Type": {"text/plain"}}
	e, _ := s.Get(s.Add(Entry{ReqHeader: req, RespHeader: resp}))
	for _, k := range []string{"Authorization", "cookie", "X-API-KEY"} {
		for _, v := range e.ReqHeader[k] {
			if v != RedactedValue {
				t.Fatalf("%s = %q", k, v)
			}
		}
	}
	if n := len(e.ReqHeader["Authorization"]); n != 2 {
		t.Fatalf("Authorization has %d values, want 2", n)
	}
	if got := e.RespHeader["Set-Cookie"]; len(got) != 2 || got[0] != RedactedValue || got[1] != RedactedValue {
		t.Fatalf("Set-Cookie = %q", got)
	}
	if e.ReqHeader.Get("Accept") != "*/*" || e.RespHeader.Get("Content-Type") != "text/plain" {
		t.Fatal("unlisted headers changed")
	}
	if req.Get("Authorization") != "Bearer a" || resp.Get("Set-Cookie") != "a=1" {
		t.Fatal("caller's headers were modified")
	}

	custom := New(WithRedact("x-secret"))
	e, _ = custom.Get(custom.Add(Entry{ReqHeader: http.Header{"X-Secret": {"s"}, "Authorization": {"a"}}}))
	if e.ReqHeader.Get("X-Secret") != RedactedValue || e.ReqHeader.Get("Authorization") != "a" {
		t.Fatalf("custom redaction = %v", e.ReqHeader)
	}
	off := New(WithRedact())
	e, _ = off.Get(off.Add(Entry{ReqHeader: http.Header{"Authorization": {"a"}}}))
	if e.ReqHeader.Get("Authorization") != "a" {
		t.Fatal("empty redact list still redacted")
	}
}

func TestBodyCaps(t *testing.T) {
	s := New(WithBodyLimit(4))
	big := []byte("0123456789")
	e, _ := s.Get(s.Add(Entry{ReqBody: big, RespBody: []byte("ab"), RespSize: 100}))
	if string(e.ReqBody) != "0123" || !e.ReqTruncated || e.ReqSize != 10 {
		t.Fatalf("req = %q %v %d", e.ReqBody, e.ReqTruncated, e.ReqSize)
	}
	if string(e.RespBody) != "ab" || e.RespTruncated || e.RespSize != 100 {
		t.Fatalf("resp = %q %v %d", e.RespBody, e.RespTruncated, e.RespSize)
	}
	// A caller-set truncated flag survives.
	e, _ = s.Get(s.Add(Entry{ReqBody: []byte("ab"), ReqTruncated: true, ReqSize: 9}))
	if !e.ReqTruncated || e.ReqSize != 9 {
		t.Fatalf("truncated flag lost: %+v", e)
	}
	// Get returns a copy.
	e.ReqBody[0] = 'X'
	again, _ := s.Get(e.ID)
	if again.ReqBody[0] != 'a' {
		t.Fatal("Get shares body memory")
	}
	none := New(WithBodyLimit(0))
	e, _ = none.Get(none.Add(Entry{ReqBody: []byte("x")}))
	if e.ReqBody != nil || !e.ReqTruncated || e.ReqSize != 1 {
		t.Fatalf("zero limit = %+v", e)
	}
}

func TestConcurrentAddListGet(t *testing.T) {
	s := New(WithCapacity(64))
	f, err := ParseFilter("status:>=500 path:/x*")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				id := s.Add(Entry{Path: fmt.Sprintf("/x/%d", i), Status: 200 + 100*(i%4),
					ReqHeader: http.Header{"Authorization": {"t"}}, ReqBody: []byte("body")})
				if e, ok := s.Get(id); ok && e.ReqHeader.Get("Authorization") != RedactedValue {
					t.Error("header not redacted")
				}
				for _, sum := range s.List(f, 10, "") {
					if sum.Status < 500 {
						t.Errorf("filter let %d through", sum.Status)
					}
				}
			}
		}()
	}
	wg.Wait()
	if s.Len() != 64 {
		t.Fatalf("Len = %d", s.Len())
	}
	got := ids(s.List(Filter{}, 100, ""))
	for i := 1; i < len(got); i++ {
		if got[i] >= got[i-1] {
			t.Fatalf("List not newest first at %d: %v", i, got)
		}
	}
}

func TestEntryJSON(t *testing.T) {
	e := Entry{
		ID: "0000000000000001", Time: t0, Route: "/orders", Method: "POST", Host: "api.local",
		Path: "/orders/42", Query: "a=1", Upstream: "orders",
		ReqHeader: http.Header{"Content-Type": {"application/json"}},
		ReqBody:   []byte(`{"qty":1}`), ReqSize: 9,
		Status: 503, RespBody: []byte{0, 1, 0xff}, RespSize: 3, RespTruncated: true,
		Duration: 12500 * time.Microsecond, ReplayOf: "0000000000000000", Error: "boom",
	}
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	checks := map[string]any{
		"req_body": `{"qty":1}`, "resp_body": "AAH/", "resp_body_encoding": "base64",
		"duration_ms": 12.5, "replay_of": "0000000000000000", "status": 503.0, "resp_truncated": true,
	}
	for k, want := range checks {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	if _, ok := m["req_body_encoding"]; ok {
		t.Error("text body has an encoding")
	}
	var back Entry
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back.RespBody, e.RespBody) || back.Duration != e.Duration || !back.Time.Equal(e.Time) ||
		back.ReqHeader.Get("Content-Type") != "application/json" || back.Error != "boom" {
		t.Fatalf("round trip = %+v", back)
	}
	if err := json.Unmarshal([]byte(`{"resp_body":"x","resp_body_encoding":"rot13"}`), &back); err == nil {
		t.Fatal("unknown encoding accepted")
	}

	sum, err := json.Marshal(e.Summary())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sum), "header") || strings.Contains(string(sum), "body") ||
		!strings.Contains(string(sum), `"duration_ms":12.5`) {
		t.Fatalf("summary = %s", sum)
	}
}

func TestCapBuffer(t *testing.T) {
	b := NewCapBuffer(5)
	for _, p := range []string{"ab", "cd", "ef", "gh"} {
		if n, err := b.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if string(b.Bytes()) != "abcde" || b.Total() != 8 || !b.Truncated() {
		t.Fatalf("got %q %d %v", b.Bytes(), b.Total(), b.Truncated())
	}
	kept := b.Bytes()
	b.Reset()
	_, _ = b.Write([]byte("xyz"))
	if string(kept) != "abcde" || string(b.Bytes()) != "xyz" || b.Truncated() {
		t.Fatalf("after reset: kept %q, now %q", kept, b.Bytes())
	}
	z := NewCapBuffer(-1)
	_, _ = z.Write([]byte("a"))
	if len(z.Bytes()) != 0 || z.Total() != 1 || !z.Truncated() {
		t.Fatal("zero-limit buffer kept bytes")
	}
}

func TestCloseWithoutPersister(t *testing.T) {
	s := New()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.Add(Entry{})
	if s.Len() != 1 || s.Stats().Persistent {
		t.Fatalf("stats = %+v", s.Stats())
	}
}

func BenchmarkAdd(b *testing.B) {
	s := New()
	h := http.Header{"Authorization": {"x"}, "Accept": {"*/*"}, "User-Agent": {"bench"}}
	body := []byte(`{"qty":1}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s.Add(Entry{Method: "GET", Path: "/orders", ReqHeader: h, RespHeader: h, ReqBody: body, Status: 200})
	}
}
