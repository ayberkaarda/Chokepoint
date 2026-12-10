package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// TestHedgeNotForDeleteOrPut: a hedged DELETE could return the second
// copy's 404 although the first copy deleted; only safe methods are hedged.
func TestHedgeNotForDeleteOrPut(t *testing.T) {
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			time.Sleep(150 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "10ms", BudgetRatio: 1}}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	req, _ := http.NewRequest(http.MethodDelete, front.URL+"/item/1", nil)
	if resp, _ := do(t, front.Client(), req); resp.StatusCode != http.StatusNoContent || up.hits.Load() != 1 {
		t.Errorf("DELETE: status %d after %d upstream requests, want 204 after 1", resp.StatusCode, up.hits.Load())
	}
	up.hits.Store(0)
	req, _ = http.NewRequest(http.MethodPut, front.URL+"/item/1", nil)
	if do(t, front.Client(), req); up.hits.Load() != 1 {
		t.Errorf("PUT without a body was hedged: %d upstream requests", up.hits.Load())
	}
}

// TestUpgradeStripsProxyMarkers: an upstream cannot forge the markers on a
// 101 either.
func TestUpgradeStripsProxyMarkers(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n"+
			AttemptsHeader+": 99\r\n"+FaultHeader+": forged\r\n\r\n")
		_ = brw.Flush()
		_, _ = io.Copy(conn, brw)
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if v := resp.Header.Values(AttemptsHeader); len(v) != 0 {
		t.Errorf("%s leaked: %v", AttemptsHeader, v)
	}
	if v := resp.Header.Values(FaultHeader); len(v) != 0 {
		t.Errorf("%s leaked: %v", FaultHeader, v)
	}
}

// TestPOSTNotRetriedAfterReset: the upstream read the POST and then reset
// the connection. That is not a connect error: replaying it could create a
// duplicate order.
func TestPOSTNotRetriedAfterReset(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0) // close with RST
		}
		_ = conn.Close()
	})
	rule := config.Route{Retry: &config.Retry{Attempts: 3, BudgetRatio: 1, MinPerSecond: 100, On: []string{"connect_error", "502"}, Backoff: time.Millisecond}}
	p, _ := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	req, _ := http.NewRequest(http.MethodPost, front.URL+"/orders", strings.NewReader("order"))
	resp, _ := do(t, front.Client(), req)
	if resp.StatusCode != http.StatusBadGateway || up.hits.Load() != 1 {
		t.Errorf("status %d after %d upstream requests, want 502 after 1", resp.StatusCode, up.hits.Load())
	}
	// The same failure on an idempotent request is retried.
	up.hits.Store(0)
	req, _ = http.NewRequest(http.MethodPut, front.URL+"/orders/1", strings.NewReader("order"))
	if do(t, front.Client(), req); up.hits.Load() != 3 {
		t.Errorf("PUT: %d upstream requests, want 3", up.hits.Load())
	}
}

// TestForgedAttemptsHeaderOnFirstAttempt: with no retry the client must see
// no attempts header at all, not the upstream's.
func TestForgedAttemptsHeaderOnFirstAttempt(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(AttemptsHeader, "99")
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Retry: retry503}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	if resp, _ := get(t, front, "/"); len(resp.Header.Values(AttemptsHeader)) != 0 {
		t.Errorf("%s = %v", AttemptsHeader, resp.Header.Values(AttemptsHeader))
	}
}

// TestHedgeLoserCancelledWhileWinnerStreams: the losing attempt is
// cancelled at the upstream as soon as the winner is chosen, not when the
// winner's (long) body ends.
func TestHedgeLoserCancelledWhileWinnerStreams(t *testing.T) {
	loserGone := make(chan time.Time, 1)
	up := countedUpstream(t, func(n int64, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			<-r.Context().Done()
			loserGone <- time.Now()
			return
		}
		w.WriteHeader(http.StatusOK)
		for range 4 {
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, "x")
		}
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "20ms", BudgetRatio: 1}}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	resp, body := get(t, front, "/stream")
	bodyDone := time.Now()
	if resp.StatusCode != http.StatusOK || body != "xxxx" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	select {
	case gone := <-loserGone:
		if bodyDone.Sub(gone) < 200*time.Millisecond {
			t.Errorf("loser cancelled %v before the winner's body ended; want it cancelled when the winner was chosen", bodyDone.Sub(gone))
		}
	case <-time.After(2 * time.Second):
		t.Error("loser never cancelled")
	}
}

type trackedBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackedBody) Close() error { b.closed.Store(true); return nil }

// TestRaceReleasesBufferedLoser: an answer that arrived while the race was
// deciding (already buffered) is released by the race.
func TestRaceReleasesBufferedLoser(t *testing.T) {
	var bodies [2]*trackedBody
	var calls atomic.Int64
	secondCalled := make(chan struct{})
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		i := calls.Add(1) - 1
		if i == 0 {
			select { // answer only once the hedge has been sent
			case <-secondCalled:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		} else {
			close(secondCalled)
		}
		b := &trackedBody{Reader: strings.NewReader("ok")}
		bodies[i] = b
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: b, ContentLength: 2, Request: req}, nil
	})
	testHookRaceResult = func(buffered func() int) {
		deadline := time.Now().Add(2 * time.Second)
		for buffered() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	t.Cleanup(func() { testHookRaceResult = nil })
	rule := config.Route{Match: config.Match{PathPrefix: "/"}, Upstream: "http://a.invalid",
		Hedge: &config.Hedge{After: "5ms", BudgetRatio: 1}}
	p := New(&config.Config{Routes: []config.Route{rule}}, Options{Transport: tr})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("status %d after %d attempts", rec.Code, calls.Load())
	}
	for i, b := range bodies {
		if b == nil || !b.closed.Load() {
			t.Errorf("attempt %d: body not closed", i)
		}
	}
}

func TestPoolNextExcept(t *testing.T) {
	var eps []*url.URL
	for i := range 3 {
		u, _ := url.Parse("http://e" + strconv.Itoa(i))
		eps = append(eps, u)
	}
	p := NewPool("p", eps)
	for start := range 6 {
		p.next.Store(uint64(start))
		plain := eps[start%3] // what Next would return
		if got := p.NextExcept([]*url.URL{plain}); got == plain {
			t.Errorf("start %d: got the avoided endpoint %s", start, got.Host)
		}
		p.next.Store(uint64(start))
		if got := p.NextExcept([]*url.URL{eps[0], eps[1]}); got != eps[2] {
			t.Errorf("start %d: got %s, want e2 (the only one not avoided)", start, got.Host)
		}
	}
	if got := p.NextExcept(eps); got == nil {
		t.Error("every endpoint avoided: want some endpoint, got nil")
	}
}

// TestExpectContinueNotBuffered: a body sent with Expect: 100-continue is
// not read by the proxy first, so the upstream can still refuse it before
// the upload (and such requests are not retried).
func TestExpectContinueNotBuffered(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge) // without reading the body
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Retry: retry503}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "PUT /up HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || up.hits.Load() != 1 {
		t.Errorf("got %d (upstream requests %d), want the upstream's 413 before any upload", resp.StatusCode, up.hits.Load())
	}
}

// TestReplayBufferCap: when the replay buffer budget is spent, a body is
// streamed and not retried; the budget is given back after each request.
func TestReplayBufferCap(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Retry: retry503}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	put := func() {
		req, _ := http.NewRequest(http.MethodPut, front.URL+"/", strings.NewReader(strings.Repeat("b", 1000)))
		do(t, front.Client(), req)
	}
	p.replayBytes.Store(MaxReplayBuffered - 999)
	put()
	if up.hits.Load() != 1 {
		t.Errorf("buffer budget spent: %d upstream requests, want 1 (streamed, not retried)", up.hits.Load())
	}
	p.replayBytes.Store(0)
	up.hits.Store(0)
	put()
	if up.hits.Load() != 3 || p.replayBytes.Load() != 0 {
		t.Errorf("%d upstream requests (want 3), %d bytes still reserved (want 0)", up.hits.Load(), p.replayBytes.Load())
	}
}

// TestAttemptsBound: hedges are sent in the first round only, so a request
// costs at most attempts + max_extra upstream requests.
func TestAttemptsBound(t *testing.T) {
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, _ *http.Request) {
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	rule := config.Route{
		Retry: &config.Retry{Attempts: 3, BudgetRatio: 1, MinPerSecond: 100, On: []string{"503"}, Backoff: time.Millisecond},
		Hedge: &config.Hedge{After: "5ms", MaxExtra: 2, BudgetRatio: 1},
	}
	p, _ := resProxy(t, []string{up.URL}, rule, Options{})
	// A warm hedge budget, so that only the first-round rule limits hedges
	// (each retry round would otherwise add max_extra more).
	for range 50 {
		p.Table().Routes()[0].res.hedgeBudget.Deposit()
	}
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	resp, _ := get(t, front, "/")
	if got := up.hits.Load(); got != 3+2 || resp.Header.Get(AttemptsHeader) != "5" {
		t.Errorf("%d upstream requests, attempts header %q; want 5 = attempts 3 + max_extra 2", got, resp.Header.Get(AttemptsHeader))
	}
}

// TestHedgeDelaySourceIsUpstreamAnswers: the percentile a hedge delay
// follows counts the route's upstream answers only, not requests an earlier
// stage answered (here a limiter's 429s).
func TestHedgeDelaySourceIsUpstreamAnswers(t *testing.T) {
	up := countedUpstream(t, func(int64, http.ResponseWriter, *http.Request) { time.Sleep(15 * time.Millisecond) })
	var n atomic.Int64
	limiter := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1)%2 == 0 {
				http.Error(w, "limited", http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	p, _ := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "p95", BudgetRatio: 0.01}},
		Options{Stages: Stages{Limiter: limiter}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for range 20 {
		get(t, front, "/")
	}
	time.Sleep(1100 * time.Millisecond) // the engine answers complete seconds
	id := p.Table().Routes()[0].ID()
	q, count := p.upstreamLatency.Quantile(id, hedgeWindow, 0.5)
	if count != up.hits.Load() || count != 10 || q < 14*time.Millisecond {
		t.Errorf("source: %d samples (upstream answered %d), p50 %v; want 10 samples of about 15ms", count, up.hits.Load(), q)
	}
}

// TestCancelledLoserFeedsHedgeDelay: a loser cancelled in flight is recorded
// with the time it had waited, so slow answers stay in the percentile.
func TestCancelledLoserFeedsHedgeDelay(t *testing.T) {
	up := countedUpstream(t, func(n int64, _ http.ResponseWriter, r *http.Request) {
		if n == 1 {
			<-r.Context().Done()
		}
	})
	p, _ := resProxy(t, []string{up.URL}, config.Route{Hedge: &config.Hedge{After: "40ms", BudgetRatio: 1}}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	if resp, _ := get(t, front, "/"); resp.Header.Get(AttemptsHeader) != "2" {
		t.Fatalf("attempts %q, want a hedged race", resp.Header.Get(AttemptsHeader))
	}
	time.Sleep(1100 * time.Millisecond) // the engine answers complete seconds
	q, n := p.upstreamLatency.Quantile(p.Table().Routes()[0].ID(), hedgeWindow, 1)
	if n != 2 || q < 35*time.Millisecond {
		t.Errorf("source: %d samples, max %v; want 2 (winner and cancelled loser), the loser at >= 40ms", n, q)
	}
}

// TestNoLatencyRecordedForRemovedRoute: an attempt that finishes after a
// reload removed its route does not bring the forgotten entry back.
func TestNoLatencyRecordedForRemovedRoute(t *testing.T) {
	cfg := func(prefix string) *config.Config {
		return &config.Config{Routes: []config.Route{{Match: config.Match{PathPrefix: prefix}, Upstream: "http://a:1",
			Hedge: &config.Hedge{After: "p95"}}}}
	}
	p := New(cfg("/a"), Options{})
	old := p.Table().Routes()[0]
	p.recordLatency(old, 200, time.Millisecond)
	p.SetConfig(cfg("/b"))
	p.recordLatency(old, 200, time.Millisecond) // a late attempt of the removed route
	for _, r := range p.upstreamLatency.Routes() {
		if r == old.ID() {
			t.Errorf("removed route %q is back in the hedge latency source", r)
		}
	}
}

// An Idempotency-Key named in Connection is hop-by-hop and never reaches the
// upstream, so it does not make a POST retryable: the upstream must see the
// POST once. A key that is forwarded still allows the retry.
func TestIdempotencyKeyInConnectionNotRetried(t *testing.T) {
	keys := make(chan string, 8)
	up := countedUpstream(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		keys <- r.Header.Get("Idempotency-Key") + "|" + r.Header.Get("X-Idempotency-Key")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	rule := config.Route{Retry: &config.Retry{Attempts: 3, BudgetRatio: 1, MinPerSecond: 100, On: []string{"connect_error", "503"}, Backoff: time.Millisecond}}
	p, _ := resProxy(t, []string{up.URL}, rule, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	for _, c := range []struct {
		name, key, connection string
		want                  int64
	}{
		{"stripped", "Idempotency-Key", "Idempotency-Key", 1},
		{"stripped x-key", "X-Idempotency-Key", "keep-alive, x-idempotency-key", 1},
		{"forwarded", "Idempotency-Key", "", 3},
	} {
		up.hits.Store(0)
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/redeem", strings.NewReader("code"))
		req.Header.Set(c.key, "k1")
		if c.connection != "" {
			req.Header.Set("Connection", c.connection)
		}
		resp, _ := do(t, front.Client(), req)
		if resp.StatusCode != http.StatusServiceUnavailable || up.hits.Load() != c.want {
			t.Errorf("%s: status %d after %d upstream requests, want 503 after %d", c.name, resp.StatusCode, up.hits.Load(), c.want)
		}
		for n := up.hits.Load(); n > 0; n-- {
			if k := <-keys; c.connection != "" && k != "|" {
				t.Errorf("%s: upstream saw key %q", c.name, k)
			}
		}
	}
}
