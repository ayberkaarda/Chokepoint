package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/rules"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// applier records the rule sets swapped in.
type applier struct {
	mu   sync.Mutex
	cfgs []*config.Config
}

func (a *applier) SetConfig(cfg *config.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfgs = append(a.cfgs, cfg)
}

func (a *applier) last() *config.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfgs[len(a.cfgs)-1]
}

const rulesV1 = `
version: 1
upstreams:
  orders: { url: "http://orders.internal:9001" }
routes:
  - match: { path_prefix: /orders }
    upstream: orders
    timeout: 250ms
`

const rulesV2 = `
upstreams:
  orders: { url: "http://orders.internal:9001" }
routes:
  - match: { path_prefix: /orders }
    upstream: orders
  - match: { path_prefix: /search }
    upstream: orders
    rate_limit: { algo: token_bucket, limit: 10, window: 1s }
`

// clock is a settable time source for the stats engine.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	clock *clock
	srv   *httptest.Server
	api   *API
	store *rules.Store
	stats *stats.Engine
	apply *applier
}

func newFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	cfg, err := rules.Parse([]byte(rulesV1))
	if err != nil {
		t.Fatal(err)
	}
	ap := &applier{}
	store, err := rules.New(ap, cfg, rules.SourceFile, rules.Options{History: 3})
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Now()}
	st := stats.New(stats.WithClock(clk.Now))
	if opts.Unmatched == "" {
		opts.Unmatched = "unmatched"
	}
	api := New(store, st, opts)
	srv := httptest.NewServer(api)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := api.Drain(ctx); err != nil {
			t.Errorf("drain: %v", err)
		}
		srv.Close()
	})
	return &fixture{clock: clk, srv: srv, api: api, store: store, stats: st, apply: ap}
}

type call struct {
	method, path, body string
	header             map[string]string
}

func (f *fixture) do(t *testing.T, c call) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader = http.NoBody
	if c.body != "" {
		body = strings.NewReader(c.body)
	}
	req, err := http.NewRequest(c.method, f.srv.URL+c.path, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range c.header {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := f.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

func expect(t *testing.T, resp *http.Response, body []byte, code int) {
	t.Helper()
	if resp.StatusCode != code {
		t.Fatalf("status %d, want %d: %s", resp.StatusCode, code, body)
	}
	if code >= 400 {
		e := decode[errorBody](t, body)
		if e.Error == "" {
			t.Errorf("error body without message: %s", body)
		}
	}
}

func TestHealthz(t *testing.T) {
	f := newFixture(t, Options{Token: "secret"})
	resp, body := f.do(t, call{method: "GET", path: "/healthz"})
	expect(t, resp, body, http.StatusOK)
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type = %q", ct)
	}
	if decode[map[string]string](t, body)["status"] != "ok" {
		t.Errorf("body = %s", body)
	}
}

func TestGetRules(t *testing.T) {
	f := newFixture(t, Options{})
	resp, body := f.do(t, call{method: "GET", path: "/rules"})
	expect(t, resp, body, http.StatusOK)
	if et := resp.Header.Get("ETag"); et != `"1"` {
		t.Errorf("ETag = %q", et)
	}
	d := decode[struct {
		Version int    `json:"version"`
		Source  string `json:"source"`
		Current bool   `json:"current"`
		Rules   struct {
			Version int `json:"version"`
			Routes  []struct {
				Timeout string `json:"timeout"`
			} `json:"routes"`
		} `json:"rules"`
	}](t, body)
	if d.Version != 1 || d.Source != rules.SourceFile || !d.Current || d.Rules.Version != 1 {
		t.Errorf("doc = %+v", d)
	}
	if len(d.Rules.Routes) != 1 || d.Rules.Routes[0].Timeout != "250ms" {
		t.Errorf("routes = %+v, want the timeout as a duration string", d.Rules.Routes)
	}

	// The JSON document round-trips through PUT unchanged.
	raw := decode[map[string]json.RawMessage](t, body)["rules"]
	resp, b := f.do(t, call{method: "PUT", path: "/rules", body: string(raw), header: map[string]string{"If-Match": `"1"`}})
	expect(t, resp, b, http.StatusOK)
	if got := f.apply.last().Routes[0].Timeout; got != 250*time.Millisecond {
		t.Errorf("round-tripped timeout = %v", got)
	}

	resp, body = f.do(t, call{method: "GET", path: "/rules?format=yaml"})
	expect(t, resp, body, http.StatusOK)
	if ct := resp.Header.Get("Content-Type"); ct != "application/yaml" || !strings.Contains(string(body), "version: 2") {
		t.Errorf("yaml (%s): %s", ct, body)
	}

	resp, _ = f.do(t, call{method: "GET", path: "/rules", header: map[string]string{"If-None-Match": `"2"`}})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match current: status %d, want 304", resp.StatusCode)
	}
}

func TestPutRules(t *testing.T) {
	f := newFixture(t, Options{})
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: rulesV2})
	expect(t, resp, body, http.StatusPreconditionRequired)

	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: rulesV2, header: map[string]string{"If-Match": `"1"`, NoteHeader: "add search"}})
	expect(t, resp, body, http.StatusOK)
	if resp.Header.Get("ETag") != `"2"` {
		t.Errorf("ETag = %q", resp.Header.Get("ETag"))
	}
	d := decode[versionDoc](t, body)
	if d.Version != 2 || d.Source != rules.SourceAPI || d.Note != "add search" || d.Routes != 2 {
		t.Errorf("doc = %+v", d)
	}
	if got := f.apply.last(); got.Version != 2 || len(got.Routes) != 2 {
		t.Errorf("applied %+v", got)
	}

	// Stale base version: 409 with the current version in ETag and details.
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: rulesV1, header: map[string]string{"If-Match": `"1"`}})
	expect(t, resp, body, http.StatusConflict)
	if resp.Header.Get("ETag") != `"2"` || len(decode[errorBody](t, body).Details) == 0 {
		t.Errorf("conflict: ETag %q, body %s", resp.Header.Get("ETag"), body)
	}

	// base_version in the body works too (JSON body).
	resp, body = f.do(t, call{method: "PUT", path: "/rules", header: map[string]string{"Content-Type": "application/json"},
		body: `{"base_version": 2, "routes": [{"match": {"path_prefix": "/x"}, "upstream": "http://x.internal:1"}]}`})
	expect(t, resp, body, http.StatusOK)
	if f.store.Current().Number != 3 {
		t.Errorf("current = %d", f.store.Current().Number)
	}

	for name, c := range map[string]struct {
		c    call
		code int
	}{
		"bad If-Match":     {call{method: "PUT", path: "/rules", body: rulesV1, header: map[string]string{"If-Match": "*"}}, http.StatusBadRequest},
		"bad base_version": {call{method: "PUT", path: "/rules", body: "base_version: x\nroutes: []"}, http.StatusBadRequest},
		"undecodable":      {call{method: "PUT", path: "/rules", body: "routes: [", header: map[string]string{"If-Match": `"3"`}}, http.StatusBadRequest},
		"invalid":          {call{method: "PUT", path: "/rules", body: "routes: [{match: {path_prefix: x}}]", header: map[string]string{"If-Match": `"3"`}}, http.StatusUnprocessableEntity},
		"too large":        {call{method: "PUT", path: "/rules", body: strings.Repeat("#", DefaultMaxBody+1), header: map[string]string{"If-Match": `"3"`}}, http.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := f.do(t, c.c)
			expect(t, resp, body, c.code)
		})
	}
	if f.store.Current().Number != 3 {
		t.Errorf("a refused write changed the rules: current = %d", f.store.Current().Number)
	}
}

func TestValidateRules(t *testing.T) {
	f := newFixture(t, Options{})
	resp, body := f.do(t, call{method: "POST", path: "/rules/validate", body: rulesV2})
	expect(t, resp, body, http.StatusOK)
	if v := decode[map[string]any](t, body); v["valid"] != true || v["routes"] != float64(2) {
		t.Errorf("validate = %s", body)
	}
	resp, body = f.do(t, call{method: "POST", path: "/rules/validate",
		body: "routes: [{match: {path_prefix: x}, upstream: ''}, {match: {path_prefix: /y}, upstream: 'http://y:1', rate_limit: {algo: nope, limit: 0, window: 1s}}]"})
	expect(t, resp, body, http.StatusUnprocessableEntity)
	if d := decode[errorBody](t, body).Details; len(d) < 4 {
		t.Errorf("want every problem listed, got %q", d)
	}
	if f.store.Current().Number != 1 {
		t.Error("validate applied the rules")
	}
}

func TestVersionsAndRollback(t *testing.T) {
	f := newFixture(t, Options{})
	for i := 1; i <= 3; i++ {
		doc := rulesV1
		if i%2 == 1 {
			doc = rulesV2
		}
		resp, body := f.do(t, call{method: "PUT", path: "/rules", body: doc, header: map[string]string{"If-Match": etag(i)}})
		expect(t, resp, body, http.StatusOK)
	}
	// History keeps 3: versions 4, 3, 2.
	resp, body := f.do(t, call{method: "GET", path: "/rules/versions"})
	expect(t, resp, body, http.StatusOK)
	list := decode[struct {
		Current  int          `json:"current"`
		Versions []versionDoc `json:"versions"`
	}](t, body)
	if list.Current != 4 || len(list.Versions) != 3 || list.Versions[0].Version != 4 || list.Versions[2].Version != 2 || list.Versions[0].Rules != nil {
		t.Fatalf("versions = %s", body)
	}

	resp, body = f.do(t, call{method: "GET", path: "/rules/versions/3"})
	expect(t, resp, body, http.StatusOK)
	if d := decode[versionDoc](t, body); d.Version != 3 || d.Current || d.Rules == nil || d.Routes != 1 {
		t.Errorf("version 3 = %s", body)
	}
	resp, body = f.do(t, call{method: "GET", path: "/rules/versions/1"})
	expect(t, resp, body, http.StatusNotFound)
	resp, body = f.do(t, call{method: "GET", path: "/rules/versions/x"})
	expect(t, resp, body, http.StatusBadRequest)

	// Rollback needs If-Match (a cross-site form cannot send it).
	resp, body = f.do(t, call{method: "POST", path: "/rules/rollback/3"})
	expect(t, resp, body, http.StatusPreconditionRequired)
	resp, body = f.do(t, call{method: "POST", path: "/rules/rollback/3", header: map[string]string{"If-Match": `"3"`}})
	expect(t, resp, body, http.StatusConflict)
	resp, body = f.do(t, call{method: "POST", path: "/rules/rollback/1", header: map[string]string{"If-Match": `"4"`}})
	expect(t, resp, body, http.StatusNotFound)
	resp, body = f.do(t, call{method: "POST", path: "/rules/rollback/3", header: map[string]string{"If-Match": `"4"`}})
	expect(t, resp, body, http.StatusOK)
	d := decode[versionDoc](t, body)
	if d.Version != 5 || d.Source != rules.SourceRollback || d.Routes != 1 || !strings.Contains(d.Note, "3") {
		t.Errorf("rollback = %s", body)
	}
	if got := f.apply.last(); got.Version != 5 || len(got.Routes) != 1 || got.Routes[0].Timeout != 250*time.Millisecond {
		t.Errorf("rolled back to %+v", got)
	}
}

func TestAuth(t *testing.T) {
	f := newFixture(t, Options{Token: "s3cret"})
	for _, c := range []call{
		{method: "PUT", path: "/rules", body: rulesV2, header: map[string]string{"If-Match": `"1"`}},
		{method: "PUT", path: "/rules", body: rulesV2, header: map[string]string{"If-Match": `"1"`, "Authorization": "Bearer wrong"}},
		{method: "PUT", path: "/rules", body: rulesV2, header: map[string]string{"If-Match": `"1"`, "Authorization": "Basic s3cret"}},
		{method: "POST", path: "/rules/validate", body: rulesV2},
		{method: "POST", path: "/rules/rollback/1", header: map[string]string{"If-Match": `"1"`}},
		{method: "GET", path: "/ws"},
	} {
		resp, body := f.do(t, c)
		expect(t, resp, body, http.StatusUnauthorized)
		if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s %s: WWW-Authenticate = %q", c.method, c.path, resp.Header.Get("WWW-Authenticate"))
		}
	}
	// With a token, reads need it too; only /healthz stays open.
	for _, p := range []string{"/rules", "/rules/versions", "/rules/versions/1", "/stats", "/stats/routes/orders", "/stats/routes/orders/series"} {
		resp, body := f.do(t, call{method: "GET", path: p})
		expect(t, resp, body, http.StatusUnauthorized)
		resp, body = f.do(t, call{method: "GET", path: p, header: map[string]string{"Authorization": "Bearer s3cret"}})
		expect(t, resp, body, http.StatusOK)
	}
	resp, body := f.do(t, call{method: "GET", path: "/healthz"})
	expect(t, resp, body, http.StatusOK)
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: rulesV2,
		header: map[string]string{"If-Match": `"1"`, "Authorization": "bearer s3cret"}})
	expect(t, resp, body, http.StatusOK)
}

func TestForeignOriginRefused(t *testing.T) {
	f := newFixture(t, Options{OriginPatterns: []string{"*.example.com"}})
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: rulesV2,
		header: map[string]string{"If-Match": `"1"`, "Origin": "http://evil.test"}})
	expect(t, resp, body, http.StatusForbidden)
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: rulesV2,
		header: map[string]string{"If-Match": `"1"`, "Origin": "https://dash.example.com"}})
	expect(t, resp, body, http.StatusOK)
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: rulesV1,
		header: map[string]string{"If-Match": `"2"`, "Origin": f.srv.URL}})
	expect(t, resp, body, http.StatusOK)
}

func TestStats(t *testing.T) {
	f := newFixture(t, Options{})
	for range 9 {
		f.stats.Record("/orders", http.StatusOK, 10*time.Millisecond)
	}
	f.stats.Record("/orders", http.StatusBadGateway, 30*time.Millisecond)
	f.stats.Record("/gone", http.StatusOK, time.Millisecond) // a route no longer in force
	f.clock.Advance(time.Second)                             // windows hold complete seconds

	resp, body := f.do(t, call{method: "GET", path: "/stats?window=10s"})
	expect(t, resp, body, http.StatusOK)
	all := decode[struct {
		RulesVersion int     `json:"rules_version"`
		WindowS      float64 `json:"window_s"`
		Routes       []struct {
			Route  string `json:"route"`
			Count  int64  `json:"count"`
			Errors int64  `json:"errors"`
		} `json:"routes"`
	}](t, body)
	if all.RulesVersion != 1 || all.WindowS != 10 || len(all.Routes) != 1 || all.Routes[0].Route != "/orders" ||
		all.Routes[0].Count != 10 || all.Routes[0].Errors != 1 {
		t.Errorf("stats = %s", body)
	}

	// Unmatched traffic is listed once it has data.
	f.stats.Record("unmatched", http.StatusNotFound, time.Millisecond)
	f.clock.Advance(time.Second)
	resp, body = f.do(t, call{method: "GET", path: "/stats"})
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"route":"unmatched"`) {
		t.Errorf("unmatched missing: %s", body)
	}

	for _, p := range []string{"/stats/routes/%2Forders?window=1m", "/stats/routes/orders"} {
		resp, body = f.do(t, call{method: "GET", path: p})
		expect(t, resp, body, http.StatusOK)
		if s := decode[map[string]any](t, body); s["route"] != "/orders" || s["count"] != float64(10) {
			t.Errorf("%s = %s", p, body)
		}
	}
	resp, body = f.do(t, call{method: "GET", path: "/stats/routes/%2Forders/series?seconds=10"})
	expect(t, resp, body, http.StatusOK)
	series := decode[struct {
		Route  string           `json:"route"`
		Points []map[string]any `json:"points"`
	}](t, body)
	if series.Route != "/orders" || len(series.Points) != 10 {
		t.Errorf("series = %s", body)
	}
	resp, body = f.do(t, call{method: "GET", path: "/stats/routes/orders/series"})
	expect(t, resp, body, http.StatusOK)
	if n := len(decode[struct {
		Points []any `json:"points"`
	}](t, body).Points); n != 60 {
		t.Errorf("default series has %d points, want 60", n)
	}

	for p, code := range map[string]int{
		"/stats?window=1h":                         http.StatusBadRequest,
		"/stats?window=500ms":                      http.StatusBadRequest,
		"/stats?window=abc":                        http.StatusBadRequest,
		"/stats/routes/%2Fgone":                    http.StatusNotFound,
		"/stats/routes/%2Forders?window=0s":        http.StatusBadRequest,
		"/stats/routes/%2Forders/series?seconds=0": http.StatusBadRequest,
		"/stats/routes/%2Forders/series?seconds=x": http.StatusBadRequest,
		"/nope": http.StatusNotFound,
	} {
		resp, body := f.do(t, call{method: "GET", path: p})
		if resp.StatusCode != code {
			t.Errorf("%s: status %d, want %d: %s", p, resp.StatusCode, code, body)
		}
	}
}

func dialWS(t *testing.T, ctx context.Context, f *fixture, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: header})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	return c, resp, err
}

func TestWebSocketFrames(t *testing.T) {
	f := newFixture(t, Options{Token: "tok", Interval: 50 * time.Millisecond, MaxClients: 1})
	f.stats.Record("/orders", http.StatusOK, 5*time.Millisecond)
	f.clock.Advance(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth := http.Header{"Authorization": {"Bearer tok"}}

	c, _, err := dialWS(t, ctx, f, auth)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()

	// The client limit applies while the first client is connected.
	_, resp, err := dialWS(t, ctx, f, auth)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("second client: err %v, resp %v; want 503", err, resp)
	}
	// So does the origin check.
	_, resp, err = dialWS(t, ctx, f, http.Header{"Authorization": {"Bearer tok"}, "Origin": {"http://evil.test"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign origin: err %v, resp %v; want 403", err, resp)
	}

	versions := map[int]bool{}
	for i := 0; i < 4; i++ {
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var fr struct {
			Type         string `json:"type"`
			RulesVersion int    `json:"rules_version"`
			Routes       []struct {
				Route string `json:"route"`
			} `json:"routes"`
		}
		if err := json.Unmarshal(msg, &fr); err != nil {
			t.Fatal(err)
		}
		if fr.Type != "stats" || len(fr.Routes) != 1 || fr.Routes[0].Route != "/orders" {
			t.Fatalf("frame = %s", msg)
		}
		if !strings.Contains(string(msg), `"minute":{"route":"/orders"`) || !strings.Contains(string(msg), `"count":1`) {
			t.Errorf("frame misses the minute snapshot: %s", msg)
		}
		versions[fr.RulesVersion] = true
		if i == 1 {
			if _, err := f.store.Apply(f.store.Current().Rules, rules.Any, rules.SourceAPI, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !versions[2] {
		t.Errorf("rule change not seen in frames: %v", versions)
	}

	// Drain closes the client with 1001 and refuses new ones.
	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dcancel()
	go func() { _ = f.api.Drain(dctx) }()
	for {
		if _, _, err = c.Read(ctx); err != nil {
			break
		}
	}
	if websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Errorf("close = %v, want going away", err)
	}
	_, resp, err = dialWS(t, ctx, f, auth)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("after drain: err %v, resp %v; want 503", err, resp)
	}
}

func TestHubDropsSlowClient(t *testing.T) {
	frames := 0
	h := newHub(4, 5*time.Millisecond, func() ([]byte, error) { frames++; return []byte("{}"), nil }, nil)
	cl, err := h.join()
	if err != nil {
		t.Fatal(err)
	}
	h.start(cl) // never reads: the buffer fills and the client is kicked
	select {
	case k := <-cl.kicked:
		if k.code != websocket.StatusPolicyViolation {
			t.Errorf("kick = %+v", k)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow client was not dropped")
	}
	h.leave(cl)
	if err := h.shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if frames < sendBuffer {
		t.Errorf("only %d frames built", frames)
	}
}

func TestHostAllowlist(t *testing.T) {
	f := newFixture(t, Options{})
	// DNS rebinding: the page's origin and the Host header are the same
	// attacker name, so only the Host allowlist stops it.
	rebind := map[string]string{"Host": "attacker.example:8081", "Origin": "http://attacker.example:8081", "If-Match": `"1"`}
	for _, c := range []call{
		{method: "PUT", path: "/rules", body: rulesV2, header: rebind},
		{method: "GET", path: "/rules", header: rebind},
		{method: "GET", path: "/stats", header: rebind},
		{method: "GET", path: "/ws", header: rebind},
	} {
		resp, body := f.do(t, c)
		expect(t, resp, body, http.StatusForbidden)
	}
	if f.store.Current().Number != 1 {
		t.Fatal("rebinding request changed the rules")
	}
	resp, body := f.do(t, call{method: "GET", path: "/healthz", header: rebind})
	expect(t, resp, body, http.StatusOK)
	for _, host := range []string{"localhost:8081", "127.0.0.1", "[::1]:8081", "proxy:8081", "LOCALHOST"} {
		resp, body := f.do(t, call{method: "GET", path: "/rules", header: map[string]string{"Host": host}})
		expect(t, resp, body, http.StatusOK)
	}

	custom := newFixture(t, Options{Hosts: []string{"admin.internal", "*.ops.example"}})
	for host, code := range map[string]int{
		"admin.internal:8081": http.StatusOK, "a.ops.example": http.StatusOK,
		"localhost": http.StatusForbidden, "admin.internal.evil": http.StatusForbidden,
	} {
		resp, body := custom.do(t, call{method: "GET", path: "/rules", header: map[string]string{"Host": host}})
		expect(t, resp, body, code)
	}
}

func TestRulesOutputRedactsCredentials(t *testing.T) {
	f := newFixture(t, Options{})
	doc := `
upstreams:
  orders: { url: "http://svc:hunter2@orders.internal:9001" }
  pool: { endpoints: ["http://tokenuser@a.internal:1", "http://b.internal:1"] }
routes:
  - { match: { path_prefix: /orders }, upstream: orders }
  - { match: { path_prefix: /raw }, upstream: "http://raw:s3cr3t@raw.internal:2" }
`
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: doc, header: map[string]string{"If-Match": `"1"`}})
	for _, p := range []string{"", "/rules", "/rules?format=yaml", "/rules/versions/2", "/rules/versions/2?format=yaml"} {
		if p != "" {
			resp, body = f.do(t, call{method: "GET", path: p})
		}
		expect(t, resp, body, http.StatusOK)
		for _, secret := range []string{"hunter2", "svc", "tokenuser", "s3cr3t", "raw:"} {
			if strings.Contains(string(body), secret) {
				t.Errorf("%q leaks %q: %s", p, secret, body)
			}
		}
		if !strings.Contains(string(body), "xxxxx@orders.internal:9001") {
			t.Errorf("%q: redacted URL missing: %s", p, body)
		}
	}
	// The rules in force keep the credentials.
	if got := f.apply.last().Upstreams["orders"].URL; got != "http://svc:hunter2@orders.internal:9001" {
		t.Errorf("applied upstream = %q", got)
	}
}

func TestIfMatchStrict(t *testing.T) {
	f := newFixture(t, Options{})
	for _, tag := range []string{`W/"1"`, `"1`, `1"`, `""1""`, `"1", "2"`, `*`, `"-1"`, `"+1"`, `" 1"`} {
		resp, body := f.do(t, call{method: "PUT", path: "/rules", body: rulesV2, header: map[string]string{"If-Match": tag}})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("If-Match %s: status %d, want 400: %s", tag, resp.StatusCode, body)
		}
	}
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: rulesV2, header: map[string]string{"If-Match": "1"}})
	expect(t, resp, body, http.StatusOK)
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: rulesV1, header: map[string]string{"If-Match": `"2"`}})
	expect(t, resp, body, http.StatusOK)
}

// aliasFanout is the reviewer's 16 KB document: one anchored list of 1000
// endpoints referenced by 680 aliases, about 681k endpoints once expanded.
func aliasFanout() string {
	var b strings.Builder
	b.WriteString("upstreams:\n  u0: &a [")
	for i := range 1000 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"http://a"`)
	}
	b.WriteString("]\n")
	for i := 1; i <= 680; i++ {
		fmt.Fprintf(&b, "  u%d: *a\n", i)
	}
	b.WriteString("routes: []\n")
	return b.String()
}

func TestAliasFanoutRefusedCheaply(t *testing.T) {
	f := newFixture(t, Options{})
	doc := aliasFanout()
	if len(doc) > 20<<10 {
		t.Fatalf("payload is %d bytes", len(doc))
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	for _, c := range []call{
		{method: "POST", path: "/rules/validate", body: doc},
		{method: "PUT", path: "/rules", body: doc, header: map[string]string{"If-Match": `"1"`}},
	} {
		resp, body := f.do(t, c)
		expect(t, resp, body, http.StatusBadRequest)
		if d := decode[errorBody](t, body).Details; len(d) != 1 || !strings.Contains(d[0], "aliases are not allowed") {
			t.Errorf("details = %q", d)
		}
	}
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 32<<20 {
		t.Errorf("refusing the alias document allocated %d MB", alloc>>20)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("refusing the alias document took %v", d)
	}
	if f.store.Current().Number != 1 {
		t.Error("alias document applied")
	}
}

func TestUnknownFieldRefused(t *testing.T) {
	f := newFixture(t, Options{})
	typo := strings.Replace(rulesV2, "rate_limit:", "rate_limt:", 1)
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: typo, header: map[string]string{"If-Match": `"1"`}})
	expect(t, resp, body, http.StatusBadRequest)
	if !strings.Contains(string(body), "rate_limt") {
		t.Errorf("error does not name the field: %s", body)
	}
	resp, body = f.do(t, call{method: "PUT", path: "/rules", header: map[string]string{"If-Match": `"1"`},
		body: `{"routes": [{"match": {"path_prefix": "/x"}, "upstream": "http://x:1", "timeout_ms": 5}]}`})
	expect(t, resp, body, http.StatusBadRequest)
}

func TestValidationProblemsCapped(t *testing.T) {
	f := newFixture(t, Options{})
	var b strings.Builder
	b.WriteString("routes:\n")
	for i := range 100 {
		fmt.Fprintf(&b, "  - { match: { path_prefix: p%d }, upstream: '' }\n", i)
	}
	resp, body := f.do(t, call{method: "POST", path: "/rules/validate", body: b.String()})
	expect(t, resp, body, http.StatusUnprocessableEntity)
	d := decode[errorBody](t, body).Details
	if len(d) != 51 || d[50] != "…and 150 more problems" {
		t.Errorf("%d details, last %q", len(d), d[len(d)-1])
	}
}

func TestOriginPatternPort(t *testing.T) {
	f := newFixture(t, Options{OriginPatterns: []string{"dash.example.com", "pinned.example.com:4000"}})
	for origin, code := range map[string]int{
		"http://dash.example.com:3000":   http.StatusOK,
		"https://dash.example.com":       http.StatusOK,
		"http://pinned.example.com:4000": http.StatusOK,
		"http://pinned.example.com:3000": http.StatusForbidden,
		"http://evil.dash.example.com":   http.StatusForbidden,
	} {
		resp, body := f.do(t, call{method: "POST", path: "/rules/validate", body: rulesV2, header: map[string]string{"Origin": origin}})
		if resp.StatusCode != code {
			t.Errorf("origin %s: status %d, want %d: %s", origin, resp.StatusCode, code, body)
		}
	}
}

func TestSlowClientClosedWithPolicyViolation(t *testing.T) {
	f := newFixture(t, Options{Interval: time.Hour})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := dialWS(t, ctx, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	if _, _, err := c.Read(ctx); err != nil { // the frame sent on connect
		t.Fatal(err)
	}
	// What the broadcaster does to a client whose buffer is full.
	f.api.hub.mu.Lock()
	for cl := range f.api.hub.clients {
		cl.kick(kick{websocket.StatusPolicyViolation, "client too slow"})
	}
	f.api.hub.mu.Unlock()
	_, _, err = c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("close = %v, want 1008", err)
	}
}

func TestClientStartingDuringShutdownIsKicked(t *testing.T) {
	h := newHub(4, time.Hour, func() ([]byte, error) { return []byte("{}"), nil }, nil)
	cl, err := h.join() // reserved, not yet upgraded
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.shutdown(context.Background()) }()
	for {
		h.mu.Lock()
		closed := h.closed
		h.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	h.start(cl) // the upgrade completes after shutdown began
	select {
	case k := <-cl.kicked:
		if k.code != websocket.StatusGoingAway {
			t.Errorf("kick = %+v, want going away", k)
		}
	case <-time.After(time.Second):
		t.Fatal("client that started during shutdown was not told to go away")
	}
	h.leave(cl)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNextTickAlignsToSeconds(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 300_000_000, time.UTC)
	if got := nextTick(now, time.Second); got != 750*time.Millisecond {
		t.Errorf("nextTick = %v, want 750ms (just after the next second starts)", got)
	}
	if got := nextTick(now.Add(750*time.Millisecond), time.Second); got != time.Second {
		t.Errorf("nextTick at the offset = %v, want 1s", got)
	}
}

func TestFlatListRefusedCheaply(t *testing.T) {
	f := newFixture(t, Options{})
	// The largest flat list that fits the body cap: about 130k endpoints.
	var b strings.Builder
	b.WriteString("upstreams: {u: [x")
	for b.Len() < DefaultMaxBody-8 {
		b.WriteString(",x")
	}
	b.WriteString("]}\n")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: b.String(), header: map[string]string{"If-Match": `"1"`}})
	runtime.ReadMemStats(&after)
	expect(t, resp, body, http.StatusBadRequest)
	if !strings.Contains(string(body), "longer than") {
		t.Errorf("body = %s", body)
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	if alloc > 64<<20 {
		t.Errorf("refusing a flat %d KiB list allocated %d MB", b.Len()>>10, alloc>>20)
	}
	t.Logf("flat %d KiB list refused after %d MB allocated", b.Len()>>10, alloc>>20)
}

const credRules = `
upstreams:
  orders: { url: "http://svc:hunter2@orders.internal:9001" }
  pool: { endpoints: ["http://b.internal:1", "http://tok@a.internal:1"] }
routes:
  - { match: { path_prefix: /orders }, upstream: orders }
  - { match: { path_prefix: /pool }, upstream: pool }
  - { match: { path_prefix: /raw }, upstream: "http://raw:s3cr3t@raw.internal:2" }
`

func TestRedactedRoundTripKeepsCredentials(t *testing.T) {
	f := newFixture(t, Options{})
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: credRules, header: map[string]string{"If-Match": `"1"`}})
	expect(t, resp, body, http.StatusOK)
	want := func(version int) {
		t.Helper()
		cfg := f.apply.last()
		if cfg.Version != version || cfg.Upstreams["orders"].URL != "http://svc:hunter2@orders.internal:9001" ||
			cfg.Upstreams["pool"].Endpoints[1] != "http://tok@a.internal:1" || cfg.Routes[2].Upstream != "http://raw:s3cr3t@raw.internal:2" {
			t.Fatalf("credentials lost in version %d: %+v", version, cfg)
		}
	}
	// YAML round trip.
	resp, yamlDoc := f.do(t, call{method: "GET", path: "/rules?format=yaml"})
	expect(t, resp, yamlDoc, http.StatusOK)
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: string(yamlDoc), header: map[string]string{"If-Match": `"2"`}})
	expect(t, resp, body, http.StatusOK)
	want(3)
	// JSON round trip of the "rules" object.
	_, body = f.do(t, call{method: "GET", path: "/rules"})
	raw := decode[map[string]json.RawMessage](t, body)["rules"]
	resp, body = f.do(t, call{method: "PUT", path: "/rules", body: string(raw), header: map[string]string{"If-Match": `"3"`}})
	expect(t, resp, body, http.StatusOK)
	want(4)
	// validate accepts the placeholder for stored URLs too.
	resp, body = f.do(t, call{method: "POST", path: "/rules/validate", body: string(raw)})
	expect(t, resp, body, http.StatusOK)

	// A placeholder that matches no stored URL (a new host, or a new
	// upstream) is refused, never applied as a credential.
	for _, doc := range []string{
		strings.Replace(string(yamlDoc), "orders.internal:9001", "other.internal:9001", 1),
		"upstreams: {new: {url: 'http://xxxxx@new.internal:1'}}\nroutes: []",
		"routes: [{match: {path_prefix: /n}, upstream: 'http://xxxxx@n.internal:1'}]",
	} {
		resp, body = f.do(t, call{method: "PUT", path: "/rules", body: doc, header: map[string]string{"If-Match": `"4"`}})
		expect(t, resp, body, http.StatusBadRequest)
		if !strings.Contains(string(body), "placeholder") {
			t.Errorf("body = %s", body)
		}
	}
	if f.store.Current().Number != 4 {
		t.Error("a refused placeholder changed the rules")
	}
}

func TestPutWithoutRoutesRefused(t *testing.T) {
	f := newFixture(t, Options{})
	for _, doc := range []string{"", "   \n", "# nothing\n", "version: 3\n", "{}"} {
		resp, body := f.do(t, call{method: "PUT", path: "/rules", body: doc, header: map[string]string{"If-Match": `"1"`}})
		expect(t, resp, body, http.StatusBadRequest)
	}
	// An explicit empty list removes every route on purpose.
	resp, body := f.do(t, call{method: "PUT", path: "/rules", body: "routes: []", header: map[string]string{"If-Match": `"1"`}})
	expect(t, resp, body, http.StatusOK)
	if len(f.apply.last().Routes) != 0 {
		t.Error("routes: [] did not remove the routes")
	}
}
