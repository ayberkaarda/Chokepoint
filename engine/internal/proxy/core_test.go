package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/server"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// routeProxy serves everything under / from target with the given route settings.
func routeProxy(t *testing.T, target string, rule config.Route, opts Options) *Proxy {
	t.Helper()
	rule.Match = config.Match{PathPrefix: "/"}
	rule.Upstream = target
	p := New(&config.Config{Routes: []config.Route{rule}}, opts)
	t.Cleanup(p.CloseIdleConnections)
	return p
}

func TestRouteTimeoutIs504(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)

	p := routeProxy(t, up.URL, config.Route{Timeout: 50 * time.Millisecond}, Options{})
	start := time.Now()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slow", nil))
	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", rec.Code)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v, the route timeout is 50ms", d)
	}
}

func TestRouteTimeoutDoesNotCutStreams(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond) // body outlives the 50ms header timeout
		_, _ = io.WriteString(w, "late")
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{Timeout: 50 * time.Millisecond}, Options{})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "late" {
		t.Errorf("got %d %q, want 200 late", rec.Code, rec.Body.String())
	}
}

func TestRequestBodyTimeoutIs408(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{BodyTimeout: 100 * time.Millisecond}, Options{})
	front := httptest.NewServer(p)
	defer front.Close()

	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// Promise 10 bytes, send 3, then stall.
	_, _ = io.WriteString(conn, "POST /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Errorf("status = %d, want 408", resp.StatusCode)
	}
}

func TestBodyDeadlineNotLeftAfterBody(t *testing.T) {
	// After the body has been read the idle deadline must not be re-armed (at
	// EOF or later): a deadline left on the connection fires during the long
	// response below, the server takes it for a dead client and cancels the
	// request. net/http clears the deadline itself when the body hits EOF, so
	// this guards the proxy against re-arming after that point.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write(b)
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{BodyTimeout: 100 * time.Millisecond}, Options{})
	front := httptest.NewServer(p)
	defer front.Close()

	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 7\r\n\r\npay")
	time.Sleep(60 * time.Millisecond) // past idle/4: the final read would re-arm
	_, _ = io.WriteString(conn, "load")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "payload" {
		t.Errorf("body %q, err %v; want the full delayed response", body, err)
	}
}

// closedAfterEOF behaves like a server request body that net/http closed
// once the response headers were written: reads after the end fail.
type closedAfterEOF struct {
	io.Reader
	ended bool
}

func (c *closedAfterEOF) Read(p []byte) (int, error) {
	if c.ended {
		return 0, http.ErrBodyReadAfterClose
	}
	n, err := c.Reader.Read(p)
	if err == io.EOF {
		c.ended = true
	}
	return n, err
}

func (c *closedAfterEOF) Close() error { return nil }

func TestClientBodyEOFIsSticky(t *testing.T) {
	// The transport reads once more after a body of declared length; by then
	// the server may have closed the body. That read must report EOF, or the
	// transport drops the upstream connection mid-response.
	b := newClientBody(nil, &closedAfterEOF{Reader: strings.NewReader("payload")}, 0, func() {})
	if got, err := io.ReadAll(b); err != nil || string(got) != "payload" {
		t.Fatalf("read %q, %v", got, err)
	}
	if n, err := b.Read(make([]byte, 8)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read after the end = %d, %v; want 0, io.EOF", n, err)
	}
	if b.failed.Load() || b.timedOut.Load() {
		t.Error("a read after the end was counted as a body failure")
	}
}

// slowBody streams n chunks gap apart through the proxy and returns the
// status and the body the upstream echoed.
func slowBody(t *testing.T, rule config.Route, n int, gap time.Duration) (int, string) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(b)
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, rule, Options{})
	front := httptest.NewServer(p)
	defer front.Close()
	client := front.Client()
	defer client.CloseIdleConnections()

	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < n; i++ {
			time.Sleep(gap)
			if _, err := io.WriteString(pw, "x"); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()
	resp, err := client.Post(front.URL+"/upload", "text/plain", pr)
	if err != nil {
		_ = pr.CloseWithError(err)
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = pr.Close()
	return resp.StatusCode, string(body)
}

func TestBodyTimeoutIsIdleTimeout(t *testing.T) {
	// 6 chunks 80ms apart: about 480ms in total, never idle for 200ms.
	code, body := slowBody(t, config.Route{BodyTimeout: 200 * time.Millisecond}, 6, 80*time.Millisecond)
	if code != http.StatusOK || body != "xxxxxx" {
		t.Errorf("got %d %q, want 200 xxxxxx", code, body)
	}
}

func TestRouteTimeoutRestartedByUpload(t *testing.T) {
	// The upload outlasts the 150ms route timeout, but the upstream answers
	// right after it: that is a slow client, not a slow upstream.
	code, body := slowBody(t, config.Route{Timeout: 150 * time.Millisecond, BodyTimeout: 5 * time.Second}, 6, 80*time.Millisecond)
	if code != http.StatusOK || body != "xxxxxx" {
		t.Errorf("got %d %q, want 200 xxxxxx", code, body)
	}
}

func TestMalformedBodyIs400(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	reader, m := recordingProxyMetrics(t)
	p := routeProxy(t, up.URL, config.Route{}, Options{Metrics: m})
	front := httptest.NewServer(p)
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "POST /x HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\nZZ\r\nabc\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if codes := recordedCodes(t, reader); codes["400"] != 1 || codes["502"] != 0 {
		t.Errorf("recorded codes = %v, want one 400 and no 502", codes)
	}
}

func TestDotSegmentsRefused(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.EscapedPath())
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	front := httptest.NewServer(p)
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	for _, c := range []struct {
		path string
		code int
	}{
		{"/public/../admin", http.StatusBadRequest},
		{"/public/./x", http.StatusBadRequest},
		{"/public/%2e%2e/admin", http.StatusBadRequest},
		{"/public/..", http.StatusBadRequest},
		{"/files/a%2F..%2Fb", http.StatusBadRequest}, // an encoded slash must not hide a ".." segment
		{"/search%2f..%2f..%2fpayments", http.StatusBadRequest},
		{"/x%2f..%2flimited", http.StatusBadRequest},
		{"/files/a%5C..%5Cb", http.StatusBadRequest},
		{"/files/%252e%252e/b", http.StatusBadRequest},
		{"/files/a%252F..%252Fb", http.StatusBadRequest},
		{"/api/..;/admin", http.StatusBadRequest},
		{"/api/.;x/admin", http.StatusBadRequest},
		{"/api/..%3Bx/admin", http.StatusBadRequest},
		{"/api/..%5C/admin", http.StatusBadRequest},
		{"/public/..%00/admin", http.StatusBadRequest}, // NUL and other control bytes
		{"/files/%00", http.StatusBadRequest},
		{"/files/a%1Fb", http.StatusBadRequest},
		{"/files/a%7Fb", http.StatusBadRequest},
		{"/public/..%09/admin", http.StatusBadRequest},
		{"/public/..%0d/admin", http.StatusBadRequest},
		{"/files/a%2500b", http.StatusOK},                     // the literal text "%00": control bytes count in the first decoding only
		{"/public/%c0%ae%c0%ae/admin", http.StatusBadRequest}, // overlong UTF-8
		{"/files/%c0%af", http.StatusBadRequest},              // overlong "/"
		{"/files/%e0%80%ae", http.StatusBadRequest},           // overlong "." in three bytes
		{"/files/%ff", http.StatusOK},                         // legacy, not UTF-8, cannot form a dot
		{"/caf%E9", http.StatusOK},
		{"/q/%25E9", http.StatusOK},
		{"/files/%25c0%25ae", http.StatusOK},           // the text "%c0%ae"
		{"/public/..%20/admin", http.StatusBadRequest}, // trailing spaces are trimmed by some servers
		{"/files/%C3%A9t%C3%A9", http.StatusOK},
		{"/files/a%20b", http.StatusOK},
		{"/files/a%2Fb", http.StatusOK}, // an encoded slash inside a segment is passed as is
		{"/files/a%252Fb", http.StatusOK},
		{"/files/..x/.y", http.StatusOK},
		{"/files/a;v=1/b", http.StatusOK},
	} {
		_, _ = io.WriteString(conn, "GET "+c.path+" HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d", c.path, resp.StatusCode, c.code)
		}
		if c.code == http.StatusOK && string(body) != c.path {
			t.Errorf("%s: upstream saw %q", c.path, body)
		}
	}
}

func TestH2CUpgradeNotForwarded(t *testing.T) {
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Upgrade") + "|" + r.Header.Get("Connection") + "|" + r.Header.Get("Http2-Settings")
		_, _ = io.WriteString(w, "plain")
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", "AAMAAABkAAQAAP__")
	p.ServeHTTP(rec, req)
	if h := <-got; h != "||" {
		t.Errorf("upstream saw Upgrade|Connection|HTTP2-Settings = %q, want none", h)
	}
	if rec.Code != http.StatusOK || rec.Body.String() != "plain" {
		t.Errorf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestStreamingFlushesBeforeBodyEnds(t *testing.T) {
	for _, ct := range []string{"application/octet-stream", "text/event-stream"} {
		t.Run(ct, func(t *testing.T) {
			release := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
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
			p := routeProxy(t, up.URL, config.Route{}, Options{})
			front := httptest.NewServer(p)
			defer front.Close()
			client := front.Client()
			defer client.CloseIdleConnections()

			resp, err := client.Get(front.URL + "/events")
			if err != nil {
				close(release)
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			first := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(resp.Body).ReadString('\n')
				first <- line
			}()
			select {
			case line := <-first:
				if line != "data: first\n" {
					t.Errorf("first line = %q", line)
				}
			case <-time.After(3 * time.Second):
				t.Error("first chunk did not arrive before the upstream finished the body")
			}
			close(release)
		})
	}
}

func TestRequestBodyStreamsToUpstream(t *testing.T) {
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		line, _ := bufio.NewReader(r.Body).ReadString('\n')
		got <- line
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	front := httptest.NewServer(p)
	defer front.Close()
	client := front.Client()
	defer client.CloseIdleConnections()

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		resp, err := client.Post(front.URL+"/up", "text/plain", pr)
		if err == nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	_, _ = io.WriteString(pw, "chunk-1\n")
	select {
	case line := <-got:
		if line != "chunk-1\n" {
			t.Errorf("upstream read %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Error("upstream did not see the first chunk while the body was still open")
	}
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// echoUpgradeServer answers "Upgrade: echo" with 101 and then echoes lines.
func echoUpgradeServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "echo") || !headerHasToken(r.Header, "Connection", "upgrade") {
			http.Error(w, "upgrade required", http.StatusUpgradeRequired)
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = brw.Flush()
		for {
			line, err := brw.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = io.WriteString(brw, line)
			_ = brw.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dialUpgrade(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read 101: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), "echo") {
		_ = conn.Close()
		t.Fatalf("got %d upgrade=%q, want 101 echo", resp.StatusCode, resp.Header.Get("Upgrade"))
	}
	return conn, br
}

func TestUpgradePassthrough(t *testing.T) {
	up := echoUpgradeServer(t)
	reader, codes := recordingProxyMetrics(t)
	// A stage that leaves a short read deadline on the client connection, as
	// any exchange-level timeout would. The tunnel must clear it.
	deadline := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			next.ServeHTTP(w, r)
		})
	}
	// Through Handler() with tracing on: the tracing wrapper must keep Hijack.
	p := routeProxy(t, up.URL, config.Route{}, Options{Tracing: true, Metrics: codes, Stages: Stages{Limiter: deadline}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	conn, br := dialUpgrade(t, front.Listener.Addr().String())
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for _, msg := range []string{"ping\n", "pong\n"} {
		time.Sleep(80 * time.Millisecond) // past the stage's deadline
		_, _ = io.WriteString(conn, msg)
		got, err := br.ReadString('\n')
		if err != nil || got != msg {
			t.Fatalf("echo = %q, %v; want %q", got, err, msg)
		}
	}
	_ = conn.Close()

	until := time.Now().Add(3 * time.Second)
	for recordedCodes(t, reader)["101"] != 1 {
		if time.Now().After(until) {
			t.Fatalf("recorded codes = %v, want one 101", recordedCodes(t, reader))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := durationSamples(t, reader); n != 0 {
		t.Errorf("tunnel added %d duration samples, want none", n)
	}
}

func TestUpgradeRefusedWhileDraining(t *testing.T) {
	up := echoUpgradeServer(t)
	reader, m := recordingProxyMetrics(t)
	p := routeProxy(t, up.URL, config.Route{}, Options{Metrics: m})
	if err := p.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
	if codes := recordedCodes(t, reader); codes["503"] != 1 || codes["101"] != 0 {
		t.Errorf("recorded codes = %v, want one 503 and no 101", codes)
	}
}

// TestDrainCoversLateTunnel: the upstream answers 101 only after shutdown has
// begun. Serve must not return while that tunnel is open: the drain waits for
// it and force-closes it when the grace period ends.
func TestDrainCoversLateTunnel(t *testing.T) {
	entered := make(chan struct{})
	upgradeNow := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-upgradeNow
		echoUpgrade(w, r)
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(ln.Addr().String(), p.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(ctx, slog.New(slog.DiscardHandler), 400*time.Millisecond, []*http.Server{srv}, []net.Listener{ln})
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	<-entered
	cancel()
	time.Sleep(100 * time.Millisecond)
	close(upgradeNow) // 101 arrives mid-shutdown

	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	_, _ = io.WriteString(conn, "hi\n")
	if line, err := br.ReadString('\n'); err != nil || line != "hi\n" {
		t.Fatalf("tunnel echo = %q, %v", line, err)
	}
	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) while the tunnel was open", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := <-served; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Serve = %v, want the drain deadline", err)
	}
	if _, err := br.ReadString('\n'); err == nil || isTimeout(err) {
		t.Errorf("tunnel read after Serve = %v, want closed", err)
	}
}

func TestUpgradeRefusedByUpstream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "plain")
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	front := httptest.NewServer(p)
	defer front.Close()
	req, _ := http.NewRequest(http.MethodGet, front.URL+"/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "echo")
	client := front.Client()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "plain" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
}

func TestStagesRunInOrder(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer up.Close()
	var order []string
	stage := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if RouteFrom(r.Context()) == nil {
					t.Errorf("%s: route not set", name)
				}
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	p := routeProxy(t, up.URL, config.Route{}, Options{Stages: Stages{
		Limiter: stage("limiter"), Breaker: stage("breaker"), Capture: stage("capture"), Faults: stage("faults"),
	}})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := strings.Join(order, ","); got != "limiter,breaker,capture,faults" || rec.Body.String() != "ok" {
		t.Errorf("order %q, body %q", got, rec.Body.String())
	}
}

func TestGracefulDrain(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			echoUpgrade(w, r)
			return
		}
		close(entered)
		<-release
		_, _ = io.WriteString(w, "done")
	}))
	defer up.Close()

	p := routeProxy(t, up.URL, config.Route{}, Options{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	srv := server.New(addr, p.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(ctx, slog.New(slog.DiscardHandler), 300*time.Millisecond, []*http.Server{srv}, []net.Listener{ln})
	}()

	// A tunnel that never ends on its own, and one ordinary in-flight request.
	conn, br := dialUpgrade(t, addr)
	defer func() { _ = conn.Close() }()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	got := make(chan string, 1)
	go func() {
		resp, err := client.Get("http://" + addr + "/work")
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		got <- string(b)
	}()
	<-entered

	cancel() // shutdown starts with both in flight
	time.Sleep(50 * time.Millisecond)
	close(release)
	if body := <-got; body != "done" {
		t.Errorf("in-flight request got %q, want done", body)
	}

	// The tunnel outlives the grace period and is closed by the drain.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadString('\n'); err == nil || isTimeout(err) {
		t.Errorf("tunnel read = %v, want it closed by the drain", err)
	}
	err = <-served
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Serve = %v, want a drain deadline error", err)
	}
}

func echoUpgrade(w http.ResponseWriter, _ *http.Request) {
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	_ = brw.Flush()
	_, _ = io.Copy(conn, brw)
}

func recordingProxyMetrics(t *testing.T) (*sdkmetric.ManualReader, *telemetry.RequestMetrics) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := telemetry.NewRequestMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	return reader, m
}

func durationSamples(t *testing.T, reader *sdkmetric.ManualReader) uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if h, ok := md.Data.(metricdata.Histogram[float64]); ok && md.Name == telemetry.DurationMetric {
				for _, dp := range h.DataPoints {
					n += dp.Count
				}
			}
		}
	}
	return n
}

const (
	cutChunked = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n"
	cutLength  = "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhello"
)

// cutUpstream answers every request with raw (a head and part of a body) and
// then closes the connection.
func cutUpstream(t *testing.T, raw string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
					_, _ = io.WriteString(c, raw)
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return "http://" + ln.Addr().String()
}

func TestCutResponseIsAbortedAndRecorded(t *testing.T) {
	for name, raw := range map[string]string{"chunked": cutChunked, "content-length": cutLength} {
		t.Run(name, func(t *testing.T) {
			rec := &fakeRecorder{}
			s := newSink()
			p := routeProxy(t, cutUpstream(t, raw), config.Route{}, Options{Stats: rec, Stages: Stages{Capture: Capture(s, 1024)}})
			watch := &abortWatch{h: p.Handler()}
			front := httptest.NewServer(watch)
			defer front.Close()

			resp, err := front.Client().Get(front.URL + "/x")
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "hello" || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("client got %d %q, %v; want 200 \"hello\" then an unexpected EOF", resp.StatusCode, body, err)
			}
			e := s.first(t)
			if e.Status != http.StatusBadGateway || !strings.Contains(e.Error, "upstream response cut") || string(e.RespBody) != "hello" {
				t.Errorf("captured %d %q, error %q; want 502 \"hello\" with the cut", e.Status, e.RespBody, e.Error)
			}
			rec.mu.Lock()
			got := append([]recorded(nil), rec.got...)
			rec.mu.Unlock()
			if len(got) != 1 || got[0].code != http.StatusBadGateway {
				t.Errorf("stats recorded %v, want one 502", got)
			}
			// HTTP/1 takes the connection over and closes it; the handler
			// does not panic.
			if h, n := watch.hijacks.Load(), watch.panics.Load(); h != 1 || n != 0 {
				t.Errorf("%d hijacks and %d panics, want one hijack and no panic", h, n)
			}
		})
	}
}

func TestCutResponseAbortsHandlerWithoutHijack(t *testing.T) {
	// Where the connection cannot be taken over (HTTP/2), the handler is
	// aborted so the server resets the stream.
	p := routeProxy(t, cutUpstream(t, cutChunked), config.Route{}, Options{})
	defer func() {
		if v := recover(); v != http.ErrAbortHandler { //nolint:errorlint // the panic value itself
			t.Errorf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	t.Error("the handler returned normally")
}

func TestCutReplayIsRecordedNotAborted(t *testing.T) {
	s := newSink()
	p := routeProxy(t, cutUpstream(t, cutLength), config.Route{}, Options{Stages: Stages{Capture: Capture(s, 1024)}})
	ctx, rp := WithReplay(context.Background(), "orig")
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx))
	if e := s.first(t); e.Status != http.StatusBadGateway || e.ReplayOf != "orig" || rp.ID == "" {
		t.Errorf("replay recorded %d of %q as %q; want a 502 replay of orig", e.Status, e.ReplayOf, rp.ID)
	}
}

// abortWatch counts the hijacks and panics of the handler it wraps.
type abortWatch struct {
	h       http.Handler
	hijacks atomic.Int32
	panics  atomic.Int32
}

func (a *abortWatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if v := recover(); v != nil {
			a.panics.Add(1)
			panic(v)
		}
	}()
	a.h.ServeHTTP(hijackCounter{ResponseWriter: w, n: &a.hijacks}, r)
}

type hijackCounter struct {
	http.ResponseWriter
	n *atomic.Int32
}

func (h hijackCounter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.n.Add(1)
	return http.NewResponseController(h.ResponseWriter).Hijack()
}

func (h hijackCounter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// earlyAnswer is an upstream that sends "hello" before it reads the request
// body, then the size of the body it read.
func earlyAnswer(t *testing.T) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		_, _ = io.WriteString(w, "hello")
		_ = rc.Flush()
		n, _ := io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, " "+strconv.FormatInt(n, 10))
	}))
	t.Cleanup(up.Close)
	return up.URL
}

func TestEarlyAnswerKeepsStreamingTheUpload(t *testing.T) {
	// The upstream answers before it reads a body below net/http's 256 KiB
	// drain limit: the proxy must keep streaming the upload (full duplex)
	// instead of letting the server drain and close it under the transport.
	rec := &fakeRecorder{}
	p := routeProxy(t, earlyAnswer(t), config.Route{}, Options{Stats: rec})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	resp, err := front.Client().Post(front.URL+"/up", "application/octet-stream", strings.NewReader(strings.Repeat("u", 200<<10)))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if want := "hello " + strconv.Itoa(200<<10); err != nil || string(body) != want {
		t.Errorf("client got %q, %v; want %q", body, err, want)
	}
	rec.mu.Lock()
	got := append([]recorded(nil), rec.got...)
	rec.mu.Unlock()
	if len(got) != 1 || got[0].code != http.StatusOK {
		t.Errorf("stats recorded %v, want one 200", got)
	}
}

// stalledUpload sends a POST whose body stalls after three of ten bytes and
// returns the status and body the client read, and the read error.
func stalledUpload(t *testing.T, addr string) (int, string, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(body), err
}

func TestCutByStalledUploadIsLocal(t *testing.T) {
	// The upstream answered early; then the client's body stalls, the proxy's
	// body idle timeout drops the upload and with it the upstream connection.
	// The client must see the cut, but it is recorded as its own 408.
	rec := &fakeRecorder{}
	s := newSink()
	p := routeProxy(t, earlyAnswer(t), config.Route{BodyTimeout: 100 * time.Millisecond},
		Options{Stats: rec, Stages: Stages{Capture: Capture(s, 1024)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	code, body, err := stalledUpload(t, front.Listener.Addr().String())
	if code != http.StatusOK || body != "hello" || err == nil {
		t.Errorf("client got %d %q, %v; want 200 \"hello\" then a read error", code, body, err)
	}
	if e := s.first(t); e.Status != http.StatusRequestTimeout {
		t.Errorf("captured %d, want 408", e.Status)
	}
	rec.mu.Lock()
	got := append([]recorded(nil), rec.got...)
	rec.mu.Unlock()
	if len(got) != 1 || got[0].code != http.StatusRequestTimeout {
		t.Errorf("stats recorded %v, want one 408", got)
	}
}

func TestCutResponseDoesNotCreditRetryBudget(t *testing.T) {
	whole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	defer whole.Close()
	for name, tc := range map[string]struct {
		up   string
		want int64
	}{
		"whole": {whole.URL, 1},
		"cut":   {cutUpstream(t, cutChunked), 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSink()
			p := routeProxy(t, tc.up, config.Route{Retry: retry503}, Options{Stages: Stages{Capture: Capture(s, 64)}})
			front := httptest.NewServer(p.Handler())
			defer front.Close()
			resp, err := front.Client().Get(front.URL + "/x")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			s.first(t) // recorded once forwarding, and any deposit, is done
			if d, _ := p.Table().Routes()[0].res.retryBudget.Balance(); d != tc.want {
				t.Errorf("retry budget deposits = %d, want %d", d, tc.want)
			}
		})
	}
}

// pipelined writes raw on a new connection and reads the first response and,
// if the server answers again on the same connection, the second one. It
// returns the first status and the second body ("" when the connection was
// closed instead).
func pipelined(t *testing.T, addr, raw string) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.WriteString(conn, raw) // fails once the server closes: fine
	}()
	defer wg.Wait()
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	first, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, first.Body)
	_ = first.Body.Close()
	second, err := http.ReadResponse(br, nil)
	if err != nil {
		return first.StatusCode, ""
	}
	b, _ := io.ReadAll(second.Body)
	_ = second.Body.Close()
	return first.StatusCode, fmt.Sprintf("%d %s", second.StatusCode, b)
}

func TestEarlyAnswerDoesNotSmuggleTheUpload(t *testing.T) {
	// The upstream refuses an upload without reading it. The rest of the
	// body is still on the client connection when the answer is relayed: it
	// must never be read as the next request, whatever it contains.
	var smuggled atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/smuggled":
			smuggled.Add(1)
		case "/up":
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "second")
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	inner := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	payload := func(n int) string { return strings.Repeat(inner, n/len(inner)) }
	for name, req := range map[string]string{
		"content-length": func() string {
			b := payload(400 << 10)
			return "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: " + strconv.Itoa(len(b)) + "\r\n\r\n" + b
		}(),
		"chunked": func() string {
			b := payload(100 << 10)
			return "POST /up HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
				strconv.FormatInt(int64(len(b)), 16) + "\r\n" + b + "\r\n0\r\n\r\n"
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			for i := 0; i < 10; i++ {
				status, second := pipelined(t, front.Listener.Addr().String(), req+"GET /second HTTP/1.1\r\nHost: x\r\n\r\n")
				if status != http.StatusUnauthorized {
					t.Fatalf("run %d: first answer %d, want the upstream's 401", i, status)
				}
				if second != "" && second != "200 second" {
					t.Fatalf("run %d: second answer %q, want the connection closed or GET /second", i, second)
				}
			}
		})
	}
	if n := smuggled.Load(); n != 0 {
		t.Errorf("the upstream received %d smuggled requests", n)
	}
}

func TestCutByMalformedUploadIsLocal(t *testing.T) {
	// The upstream answered early; then the client's chunked framing breaks.
	// The client sees the cut, recorded as its own 400.
	rec := &fakeRecorder{}
	s := newSink()
	p := routeProxy(t, earlyAnswer(t), config.Route{}, Options{Stats: rec, Stages: Stages{Capture: Capture(s, 1024)}})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "POST /up HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "zz\r\n") // not a chunk size
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello" || err == nil {
		t.Errorf("client got %d %q, %v; want 200 \"hello\" then a read error", resp.StatusCode, body, err)
	}
	if e := s.first(t); e.Status != http.StatusBadRequest {
		t.Errorf("captured %d, want 400", e.Status)
	}
	rec.mu.Lock()
	got := append([]recorded(nil), rec.got...)
	rec.mu.Unlock()
	if len(got) != 1 || got[0].code != http.StatusBadRequest {
		t.Errorf("stats recorded %v, want one 400", got)
	}
}

func TestUpstreamErrorDoesNotSmuggleTheUpload(t *testing.T) {
	// The upstream reads the request headers and hangs up: the proxy answers
	// 502 while most of the upload is still unread on the client connection.
	// The rest must never be read as the next request.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var smuggled atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if req, err := http.ReadRequest(bufio.NewReader(c)); err == nil && req.URL.Path == "/smuggled" {
				smuggled.Add(1)
			}
			_ = c.Close()
		}
	}()
	defer wg.Wait()
	defer func() { _ = ln.Close() }()
	p := routeProxy(t, "http://"+ln.Addr().String(), config.Route{}, Options{})
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	inner := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	b := strings.Repeat(inner, (260<<10)/len(inner))
	req := "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: " + strconv.Itoa(len(b)) + "\r\n\r\n" + b +
		"GET /second HTTP/1.1\r\nHost: x\r\n\r\n"
	for i := 0; i < 10; i++ {
		status, second := pipelined(t, front.Listener.Addr().String(), req)
		if status != http.StatusBadGateway {
			t.Fatalf("run %d: first answer %d, want 502", i, status)
		}
		if second != "" && !strings.HasPrefix(second, "502 ") {
			t.Fatalf("run %d: second answer %q, want the connection closed or GET /second", i, second)
		}
	}
	if n := smuggled.Load(); n != 0 {
		t.Errorf("%d smuggled requests reached the upstream", n)
	}
}

// The proxy does not tunnel: CONNECT is refused instead of being forwarded to
// the upstream as an ordinary request.
func TestConnectRefused(t *testing.T) {
	hits := make(chan string, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.Method
	}))
	defer up.Close()
	p := routeProxy(t, up.URL, config.Route{}, Options{})
	front := httptest.NewServer(p)
	defer front.Close()
	for _, target := range []string{"example.com:443", "/x"} {
		conn, err := net.Dial("tcp", front.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		_ = conn.Close()
		if err != nil {
			t.Fatalf("CONNECT %s: %v", target, err)
		}
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("CONNECT %s: status %d, want 405", target, resp.StatusCode)
		}
	}
	select {
	case m := <-hits:
		t.Errorf("upstream saw a %s request", m)
	default:
	}
}

// stallingReader stands in for net/http's body reader when the read deadline
// fires: the server cancels the request context first, and only then does the
// error come back from Read.
type stallingReader struct {
	cancel context.CancelFunc
	delay  time.Duration
}

func (s stallingReader) Read([]byte) (int, error) {
	s.cancel()
	time.Sleep(s.delay)
	return 0, os.ErrDeadlineExceeded
}

func (stallingReader) Close() error { return nil }

// A caller that sees the request context cancelled must be able to tell a
// stalled body from a client that left: settle waits for the read under way.
func TestSettleWaitsForStalledRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	body := newClientBody(httptest.NewRecorder(), stallingReader{cancel: cancel, delay: 50 * time.Millisecond}, 0, func() {})
	go func() { _, _ = body.Read(make([]byte, 1)) }()
	<-ctx.Done()
	body.settle()
	if !body.timedOut.Load() {
		t.Fatal("settle returned before the stalled read recorded its timeout")
	}
}
