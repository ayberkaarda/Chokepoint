package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/jsondiff"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
)

// captureFixture is an admin API over a real proxy with the capture stage,
// in front of an upstream that echoes the request.
type captureFixture struct {
	*fixture
	captures *capture.Store
	front    *httptest.Server
	upstream *httptest.Server
	mu       sync.Mutex
	seen     []*http.Request // requests that reached the upstream
}

func newCaptureFixture(t *testing.T, opts Options) *captureFixture {
	t.Helper()
	cf := &captureFixture{captures: capture.New(capture.WithCapacity(100), capture.WithBodyLimit(1024), capture.WithHeaderLimit(capture.MinHeaderLimit))}
	t.Cleanup(func() { _ = cf.captures.Close() })
	cf.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cf.mu.Lock()
		cf.seen = append(cf.seen, r.Clone(r.Context()))
		cf.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Method", r.Method)
		echo := json.RawMessage("null")
		if json.Valid(b) {
			echo = b
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path": r.URL.Path, "query": r.URL.RawQuery, "echo": echo,
			"has_auth": r.Header.Get("Authorization") != "", "host": r.Header.Get("X-Forwarded-Host"),
		})
	}))
	t.Cleanup(cf.upstream.Close)
	// A limiter stand-in that refuses requests carrying X-Refuse.
	refuse := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Refuse") != "" {
				http.Error(w, "refused", http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	// Tracing on, as in Compose: the traced transport must still feed the tap.
	p := proxy.New(&config.Config{Routes: []config.Route{
		{Match: config.Match{PathPrefix: "/orders"}, Upstream: cf.upstream.URL},
	}}, proxy.Options{Tracing: true, Stages: proxy.Stages{Limiter: refuse, Capture: proxy.Capture(cf.captures, 1024)}})
	t.Cleanup(p.CloseIdleConnections)
	cf.front = httptest.NewServer(p)
	t.Cleanup(cf.front.Close)
	opts.Captures, opts.Replay = cf.captures, p
	cf.fixture = newFixture(t, opts)
	return cf
}

// send makes a request through the proxy and returns the new entry's ID.
func (cf *captureFixture) send(t *testing.T, method, path, body string, header map[string]string) string {
	t.Helper()
	before := cf.captures.Len()
	req, _ := http.NewRequest(method, cf.front.URL+path, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := cf.front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if cf.captures.Len() != before+1 {
		t.Fatalf("captures %d, want %d", cf.captures.Len(), before+1)
	}
	list := cf.captures.List(capture.Filter{}, 1, "")
	if len(list) != 1 {
		t.Fatal("no capture listed")
	}
	return list[0].ID
}

func (cf *captureFixture) seenCount() int {
	cf.mu.Lock()
	defer cf.mu.Unlock()
	return len(cf.seen)
}

func (cf *captureFixture) lastSeen() *http.Request {
	cf.mu.Lock()
	defer cf.mu.Unlock()
	return cf.seen[len(cf.seen)-1]
}

type replayAnswer struct {
	Entry struct {
		ID       string `json:"id"`
		Status   int    `json:"status"`
		Route    string `json:"route"`
		ReplayOf string `json:"replay_of"`
	} `json:"entry"`
	ReplayOf       string       `json:"replay_of"`
	DroppedHeaders []string     `json:"dropped_headers"`
	Diff           responseDiff `json:"diff"`
}

func TestCapturesDisabled(t *testing.T) {
	f := newFixture(t, Options{})
	for _, c := range []call{
		{method: http.MethodGet, path: "/captures"},
		{method: http.MethodGet, path: "/captures/x"},
		{method: http.MethodDelete, path: "/captures"},
		{method: http.MethodPost, path: "/captures/x/replay"},
		{method: http.MethodGet, path: "/captures/a/diff/b"},
	} {
		resp, body := f.do(t, c)
		expect(t, resp, body, http.StatusNotFound)
		if !strings.Contains(string(body), "capture is disabled") {
			t.Errorf("%s %s: %s", c.method, c.path, body)
		}
	}
}

func TestCaptureListGetAndClear(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodPost, "/orders/7?x=1", `{"qty":2}`, map[string]string{"Content-Type": "application/json"})

	resp, body := cf.do(t, call{method: http.MethodGet, path: "/captures?limit=10"})
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"id":"`+id+`"`) {
		t.Fatalf("list does not name %s: %s", id, body)
	}

	resp, body = cf.do(t, call{method: http.MethodGet, path: "/captures/" + id})
	expect(t, resp, body, http.StatusOK)
	var e capture.Entry
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatal(err)
	}
	if e.Method != http.MethodPost || e.Path != "/orders/7" || e.Query != "x=1" || e.Status != http.StatusOK || e.Route != "/orders" {
		t.Errorf("entry %+v", e.Summary())
	}
	if string(e.ReqBody) != `{"qty":2}` || !strings.Contains(string(e.RespBody), `"echo":{"qty":2}`) {
		t.Errorf("bodies %q / %q", e.ReqBody, e.RespBody)
	}

	for _, bad := range []string{"/captures?limit=0", "/captures?limit=x", "/captures?limit=100000"} {
		resp, body = cf.do(t, call{method: http.MethodGet, path: bad})
		expect(t, resp, body, http.StatusBadRequest)
	}
	resp, body = cf.do(t, call{method: http.MethodGet, path: "/captures/nope"})
	expect(t, resp, body, http.StatusNotFound)

	resp, body = cf.do(t, call{method: http.MethodDelete, path: "/captures"})
	expect(t, resp, body, http.StatusOK)
	if cf.captures.Len() != 0 {
		t.Errorf("%d captures left after clear", cf.captures.Len())
	}
}

func TestReplayWithEditsShowsDiff(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodPost, "/orders/1", `{"item":"widget","qty":2}`, map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer secret-token", "X-Keep": "yes",
	})

	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		body: `{"body":{"item":"widget","qty":5},"query":"?v=2","headers":{"remove":["X-Keep"],"set":{"X-New":"1"}}}`})
	expect(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), "secret-token") {
		t.Fatalf("answer echoes a redacted value: %s", body)
	}
	ans := decode[replayAnswer](t, body)
	if ans.ReplayOf != id || ans.Entry.ReplayOf != id || ans.Entry.ID == "" || ans.Entry.ID == id || ans.Entry.Route != "/orders" {
		t.Fatalf("answer %+v", ans)
	}
	if len(ans.DroppedHeaders) != 1 || ans.DroppedHeaders[0] != "Authorization" {
		t.Errorf("dropped headers %v", ans.DroppedHeaders)
	}
	if ans.Diff.Equal || ans.Diff.Body.Kind != jsondiff.KindJSON {
		t.Fatalf("diff %+v", ans.Diff)
	}
	paths := map[string]bool{}
	for _, c := range ans.Diff.Body.Changes {
		paths[c.Path] = true
	}
	if !paths["/echo/qty"] || !paths["/query"] || !paths["/has_auth"] {
		t.Errorf("diff paths %v", paths)
	}

	// The replay's request body is captured, also through the tracing transport.
	if e, ok := cf.captures.Get(ans.Entry.ID); !ok || string(e.ReqBody) != `{"item":"widget","qty":5}` {
		t.Errorf("replay entry request body %q", e.ReqBody)
	}

	up := cf.lastSeen()
	switch {
	case up.Header.Get("X-Keep") != "" || up.Header.Get("X-New") != "1":
		t.Errorf("header edits not applied: %v", up.Header)
	case up.Header.Get("Authorization") != "":
		t.Errorf("redacted placeholder was sent upstream: %q", up.Header.Get("Authorization"))
	case up.URL.RawQuery != "v=2" || up.Header.Get("X-Forwarded-Host") == "":
		t.Errorf("query %q forwarded host %q", up.URL.RawQuery, up.Header.Get("X-Forwarded-Host"))
	}

	// The diff endpoint agrees, and a supplied credential reaches the upstream.
	resp, body = cf.do(t, call{method: http.MethodGet, path: "/captures/" + id + "/diff/" + ans.Entry.ID})
	expect(t, resp, body, http.StatusOK)
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		body: `{"headers":{"set":{"Authorization":"Bearer fresh"}}}`})
	expect(t, resp, body, http.StatusOK)
	if got := cf.lastSeen().Header.Get("Authorization"); got != "Bearer fresh" {
		t.Errorf("supplied Authorization = %q", got)
	}
	if ans := decode[replayAnswer](t, body); len(ans.DroppedHeaders) != 0 || strings.Contains(string(body), "fresh") {
		t.Errorf("dropped %v; body %s", ans.DroppedHeaders, body)
	}
}

func TestReplayUnchangedIsEqual(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodGet, "/orders/1", "", nil)
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay"})
	expect(t, resp, body, http.StatusOK)
	if ans := decode[replayAnswer](t, body); !ans.Diff.Equal {
		t.Errorf("unchanged replay differs: %+v", ans.Diff)
	}
}

func TestReplayRefusesForeignTargets(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodGet, "/orders/1", "", nil)
	before := cf.seenCount()
	for _, edits := range []string{
		`{"path":"http://169.254.169.254/latest"}`,
		`{"path":"//evil.example/x"}`,
		`{"path":"orders"}`,
		`{"path":"/orders?x=1"}`,
		`{"path":"/orders\r\nX: y"}`,
		`{"query":"a#b"}`,
		`{"method":"CONNECT"}`,
		`{"method":"GET /"}`,
		`{"headers":{"set":{"Host":"evil.example"}}}`,
		`{"headers":{"set":{"Upgrade":"websocket"}}}`,
		`{"headers":{"set":{"Bad Name":"x"}}}`,
		`{"headers":{"set":{"X-A":"a\r\nb"}}}`,
		`{"headers":{"set":{"X-A":"1","x-a":"2"}}}`,
		`{"headers":{"set":{"X-Forwarded-For":"6.6.6.6"}}}`,
		`{"headers":{"set":{"Forwarded":"for=6.6.6.6"}}}`,
		`{"headers":{"set":{"Expect":"100-continue"}}}`,
	} {
		resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay", body: edits})
		expect(t, resp, body, http.StatusUnprocessableEntity)
	}
	for _, edits := range []string{`{"target":"http://x"}`, `{"path":`, `[]`} {
		resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay", body: edits})
		expect(t, resp, body, http.StatusBadRequest)
	}
	if n := cf.seenCount(); n != before {
		t.Errorf("%d refused replays reached the upstream", n-before)
	}
	// Dot segments are refused by route match, as for live traffic.
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay", body: `{"path":"/orders/../admin"}`})
	expect(t, resp, body, http.StatusOK)
	if ans := decode[replayAnswer](t, body); ans.Entry.Status != http.StatusBadRequest {
		t.Errorf("dot-segment replay status %d", ans.Entry.Status)
	}
}

func TestReplayRefusedEarlyIsStillRecorded(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodGet, "/orders/1", "", nil)
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		body: `{"headers":{"set":{"X-Refuse":"1"}}}`})
	expect(t, resp, body, http.StatusOK)
	ans := decode[replayAnswer](t, body)
	if ans.Entry.Status != http.StatusTooManyRequests || ans.Entry.ReplayOf != id || ans.Entry.Route != "/orders" {
		t.Errorf("entry %+v", ans.Entry)
	}
	if ans.Diff.Status == nil || ans.Diff.Status.To != http.StatusTooManyRequests {
		t.Errorf("status diff %+v", ans.Diff.Status)
	}
}

func TestReplayTruncatedBodyNeedsBody(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodPost, "/orders/1", strings.Repeat("x", 3000), nil)
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay"})
	expect(t, resp, body, http.StatusUnprocessableEntity)
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay", body: `{"body":"short"}`})
	expect(t, resp, body, http.StatusOK)
}

func TestReplayLimits(t *testing.T) {
	cf := newCaptureFixture(t, Options{MaxEditBody: 64, MaxReplays: 1})
	id := cf.send(t, http.MethodGet, "/orders/1", "", nil)
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		body: `{"body":"` + strings.Repeat("x", 100) + `"}`})
	expect(t, resp, body, http.StatusRequestEntityTooLarge)

	cf.api.replays <- struct{}{} // one replay is running
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay"})
	<-cf.api.replays
	expect(t, resp, body, http.StatusTooManyRequests)
	if resp.Header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
}

func TestCaptureEndpointsAreProtected(t *testing.T) {
	cf := newCaptureFixture(t, Options{Token: "tok"})
	id := cf.send(t, http.MethodGet, "/orders/1", "", nil)
	resp, body := cf.do(t, call{method: http.MethodGet, path: "/captures"})
	expect(t, resp, body, http.StatusUnauthorized)
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		header: map[string]string{"Authorization": "Bearer tok", "Host": "evil.example"}})
	expect(t, resp, body, http.StatusForbidden)
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		header: map[string]string{"Authorization": "Bearer tok", "Origin": "http://evil.example"}})
	expect(t, resp, body, http.StatusForbidden)
	resp, body = cf.do(t, call{method: http.MethodDelete, path: "/captures",
		header: map[string]string{"Authorization": "Bearer tok", "Origin": "http://evil.example"}})
	expect(t, resp, body, http.StatusForbidden)
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay",
		header: map[string]string{"Authorization": "Bearer tok"}})
	expect(t, resp, body, http.StatusOK)
}

func TestReplayBodyNullKeepsOriginal(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodPost, "/orders/1", `{"a":1}`, map[string]string{"Content-Type": "application/json"})
	for _, tc := range []struct{ edits, want string }{
		{`{"body":null}`, `{"a":1}`},
		{`{}`, `{"a":1}`},
		{`{"body":""}`, ``},
		{`{"body":"raw text"}`, `raw text`},
	} {
		resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay", body: tc.edits})
		expect(t, resp, body, http.StatusOK)
		e, _ := cf.captures.Get(decode[replayAnswer](t, body).Entry.ID)
		if string(e.ReqBody) != tc.want {
			t.Errorf("%s: sent %q, want %q", tc.edits, e.ReqBody, tc.want)
		}
	}
}

func TestReplayStripsConnectionAndForwardingHeaders(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodGet, "/orders/1", "", map[string]string{
		"X-Forwarded-For": "1.2.3.4", "Forwarded": "for=1.2.3.4", "Expect": "100-continue",
	})
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay"})
	expect(t, resp, body, http.StatusOK)
	up := cf.lastSeen()
	if xff := up.Header.Get("X-Forwarded-For"); xff == "" || strings.Contains(xff, "1.2.3.4") {
		t.Errorf("X-Forwarded-For = %q: the captured value was replayed", xff)
	}
	if up.Header.Get("Forwarded") != "" || up.Header.Get("Expect") != "" {
		t.Errorf("Forwarded %q Expect %q replayed", up.Header.Get("Forwarded"), up.Header.Get("Expect"))
	}
}

func TestReplayDropsRedactedQueryParams(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodGet, "/orders/1?token=abc&x=1", "", nil)
	if e, _ := cf.captures.Get(id); strings.Contains(e.Query, "abc") {
		t.Fatalf("query stored with its token: %q", e.Query)
	}
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay"})
	expect(t, resp, body, http.StatusOK)
	var ans struct {
		DroppedQuery []string `json:"dropped_query"`
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		t.Fatal(err)
	}
	if q := cf.lastSeen().URL.RawQuery; q != "x=1" || len(ans.DroppedQuery) != 1 || ans.DroppedQuery[0] != "token" {
		t.Errorf("sent query %q, dropped %v", q, ans.DroppedQuery)
	}
	// Supplying the query replaces it.
	resp, body = cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay", body: `{"query":"token=fresh&x=1"}`})
	expect(t, resp, body, http.StatusOK)
	if q := cf.lastSeen().URL.RawQuery; q != "token=fresh&x=1" {
		t.Errorf("supplied query sent as %q", q)
	}
}

func TestReplayRefusesCutRequestLine(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	id := cf.send(t, http.MethodGet, "/orders/"+strings.Repeat("p", 300), "", nil)
	resp, body := cf.do(t, call{method: http.MethodPost, path: "/captures/" + id + "/replay"})
	expect(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), "header budget") {
		t.Errorf("reason: %s", body)
	}
}

func TestCaptureListReportsStoreStats(t *testing.T) {
	cf := newCaptureFixture(t, Options{})
	cf.send(t, http.MethodGet, "/orders/1", "", nil)
	resp, body := cf.do(t, call{method: http.MethodGet, path: "/captures?q=" + "nomatch"})
	expect(t, resp, body, http.StatusOK)
	var ans struct {
		Count int `json:"count"`
		Store struct {
			Len      int `json:"len"`
			Capacity int `json:"capacity"`
		} `json:"store"`
		Partial bool `json:"partial"`
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		t.Fatal(err)
	}
	if ans.Count != 0 || ans.Store.Len != 1 || ans.Store.Capacity != 100 || ans.Partial {
		t.Errorf("answer %+v", ans)
	}
}

// TestCaptureListBudgetIsApplied: the admin listing passes its time budget
// to the store and reports a partial page.
func TestCaptureListBudgetIsApplied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the monotonic clock is too coarse to expire a 1 ns budget")
	}
	cf := newCaptureFixture(t, Options{ListBudget: time.Nanosecond})
	for range 20 {
		cf.send(t, http.MethodGet, "/orders/1", "", nil)
	}
	resp, body := cf.do(t, call{method: http.MethodGet, path: "/captures?q=nomatch"})
	expect(t, resp, body, http.StatusOK)
	var ans struct {
		Partial    bool   `json:"partial"`
		NextBefore string `json:"next_before"`
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		t.Fatal(err)
	}
	if !ans.Partial || ans.NextBefore == "" {
		t.Fatalf("answer %s", body)
	}
}
