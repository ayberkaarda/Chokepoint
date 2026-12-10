package proxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// sink collects captured entries.
type sink struct {
	mu      sync.Mutex
	entries []capture.Entry
	added   chan struct{}
}

func newSink() *sink { return &sink{added: make(chan struct{}, 64)} }

func (s *sink) Add(e capture.Entry) string {
	s.mu.Lock()
	e.ID = "e" + string(rune('0'+len(s.entries)))
	s.entries = append(s.entries, e)
	s.mu.Unlock()
	s.added <- struct{}{}
	return e.ID
}

// first returns the first entry once it has been added.
func (s *sink) first(t *testing.T) capture.Entry {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		if len(s.entries) > 0 {
			e := s.entries[0]
			s.mu.Unlock()
			return e
		}
		s.mu.Unlock()
		select {
		case <-s.added:
		case <-deadline:
			t.Fatal("nothing was captured")
		}
	}
}

func (s *sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func TestCaptureRecordsExchange(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"got":`+string(b)+`}`)
	}))
	defer up.Close()
	s := newSink()
	target := strings.Replace(up.URL, "http://", "http://user:secret@", 1)
	p := routeProxy(t, target, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/orders/1?x=y", strings.NewReader(`{"qty":2}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	e := s.first(t)
	switch {
	case e.Method != http.MethodPost || e.Path != "/orders/1" || e.Query != "x=y" || e.Route != "/":
		t.Errorf("request line: %s %s ? %s route %s", e.Method, e.Path, e.Query, e.Route)
	case string(e.ReqBody) != `{"qty":2}` || e.ReqSize != 9 || e.ReqTruncated:
		t.Errorf("request body %q size %d truncated %v", e.ReqBody, e.ReqSize, e.ReqTruncated)
	case e.Status != http.StatusCreated || string(e.RespBody) != `{"got":{"qty":2}}` || e.RespTruncated:
		t.Errorf("response %d %q", e.Status, e.RespBody)
	case e.ReqHeader.Get("Content-Type") != "application/json" || e.RespHeader.Get("Content-Type") != "application/json":
		t.Errorf("headers %v / %v", e.ReqHeader, e.RespHeader)
	case e.Upstream != up.URL || strings.Contains(e.Upstream, "secret"):
		// A literal upstream URL is labelled by scheme and host only.
		t.Errorf("upstream %q, want %q without user information", e.Upstream, up.URL)
	case e.Duration <= 0 || e.Time.IsZero() || e.Error != "":
		t.Errorf("duration %s time %s error %q", e.Duration, e.Time, e.Error)
	}
}

func TestCaptureCapsBodiesButForwardsThemWhole(t *testing.T) {
	var upstreamGot int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamGot = len(b)
		_, _ = io.WriteString(w, strings.Repeat("r", 5000))
	}))
	defer up.Close()
	s := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 100)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	resp, err := front.Client().Post(front.URL+"/big", "text/plain", strings.NewReader(strings.Repeat("q", 3000)))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(got) != 5000 || upstreamGot != 3000 {
		t.Fatalf("client got %d bytes, upstream got %d", len(got), upstreamGot)
	}
	e := s.first(t)
	if len(e.ReqBody) != 100 || !e.ReqTruncated || e.ReqSize != 3000 {
		t.Errorf("request body kept %d, truncated %v, size %d", len(e.ReqBody), e.ReqTruncated, e.ReqSize)
	}
	if len(e.RespBody) != 100 || !e.RespTruncated || e.RespSize != 5000 {
		t.Errorf("response body kept %d, truncated %v, size %d", len(e.RespBody), e.RespTruncated, e.RespSize)
	}
}

func TestCaptureKeepsStreamingFlushes(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: second\n\n")
	}))
	defer up.Close()
	s := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	client := front.Client()
	defer client.CloseIdleConnections()

	resp, err := client.Get(front.URL + "/events")
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	first := make(chan string, 1)
	go func() {
		line, _ := br.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "data: first\n" {
			t.Errorf("first line = %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Error("first event did not arrive before the upstream finished the body")
	}
	if s.count() != 0 {
		t.Error("entry recorded before the stream ended")
	}
	close(release)
	_, _ = io.Copy(io.Discard, br)
	_ = resp.Body.Close()
	e := s.first(t)
	if string(e.RespBody) != "data: first\n\ndata: second\n\n" {
		t.Errorf("captured stream %q", e.RespBody)
	}
}

func TestCaptureUpgradeIsOneEntryWithoutTunnelBytes(t *testing.T) {
	up := echoUpgradeServer(t)
	s := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	conn, br := dialUpgrade(t, front.Listener.Addr().String())
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// Recorded at the 101, while the tunnel is still open.
	e := s.first(t)
	_, _ = io.WriteString(conn, "tunnel-secret\n")
	if got, err := br.ReadString('\n'); err != nil || got != "tunnel-secret\n" {
		t.Fatalf("echo = %q, %v", got, err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = conn.Close()
	if e.Duration >= 100*time.Millisecond {
		t.Errorf("duration %s includes the tunnel's lifetime", e.Duration)
	}
	if e.Status != http.StatusSwitchingProtocols || e.Path != "/ws" {
		t.Errorf("entry %d %s", e.Status, e.Path)
	}
	if len(e.ReqBody)+len(e.RespBody) != 0 {
		t.Errorf("tunnel bytes captured: %q / %q", e.ReqBody, e.RespBody)
	}
	if !strings.EqualFold(e.RespHeader.Get("Upgrade"), "echo") {
		t.Errorf("101 headers not recorded: %v", e.RespHeader)
	}
	time.Sleep(50 * time.Millisecond)
	if n := s.count(); n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
}

func TestCaptureRecordsUpstreamError(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	addr := up.URL
	up.Close() // nothing listens there any more
	s := newSink()
	p := routeProxy(t, addr, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	e := s.first(t)
	if rec.Code != http.StatusBadGateway || e.Status != http.StatusBadGateway || e.Error == "" {
		t.Errorf("client %d, entry %d error %q", rec.Code, e.Status, e.Error)
	}
}

func TestCaptureMarksReplays(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer up.Close()
	s := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	ctx, rp := WithReplay(context.Background(), "orig")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx))
	e := s.first(t)
	if e.ReplayOf != "orig" || rp.ID != e.ID || rp.Route != "/" {
		t.Errorf("replay_of %q, id %q (entry %q), route %q", e.ReplayOf, rp.ID, e.ID, rp.Route)
	}
}

// TestCaptureSealsBodyTheUpstreamDidNotRead: the upstream answers before it
// has read the request body, so the transport is still sending the body when
// the handler finishes. The entry must be built from a sealed snapshot (no
// data race) and flagged truncated, so it is never replayed as a whole body.
func TestCaptureSealsBodyTheUpstreamDidNotRead(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "early")
	}))
	defer up.Close()
	s := newSink()
	// A limit far above the upload, so only the end-of-body check can flag
	// the entry: the buffer itself never overflows.
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 4<<20)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	pr, pw := io.Pipe()
	go func() {
		chunk := bytes.Repeat([]byte("x"), 16<<10)
		for range 100 {
			if _, err := pw.Write(chunk); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
		_ = pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPost, front.URL+"/upload", pr)
	req.ContentLength = 100 * 16 << 10
	resp, err := front.Client().Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	_ = pr.CloseWithError(io.ErrClosedPipe)
	e := s.first(t)
	if !e.ReqTruncated {
		t.Errorf("a body the upstream did not read is not flagged: size %d kept %d", e.ReqSize, len(e.ReqBody))
	}
	if int64(len(e.ReqBody)) != e.ReqSize || e.ReqSize >= 100*16<<10 {
		t.Errorf("inconsistent snapshot: kept %d of %d", len(e.ReqBody), e.ReqSize)
	}
}

// TestCaptureClientGoneIs499: the client leaves during a streamed response.
func TestCaptureClientGoneIs499(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := io.WriteString(w, "data: x\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}))
	defer up.Close()
	s := newSink()
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()
	client := front.Client()
	defer client.CloseIdleConnections()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, front.URL+"/stream", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bufio.NewReader(resp.Body).ReadString('\n')
	cancel()
	_ = resp.Body.Close()
	if e := s.first(t); e.Status != StatusClientClosedRequest {
		t.Errorf("status %d, want %d", e.Status, StatusClientClosedRequest)
	}
}
