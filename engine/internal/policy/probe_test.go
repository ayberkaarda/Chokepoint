package policy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
)

// Half-open probes that trickle their request body must not hold the breaker
// half-open: once a probe has been admitted for open_for without settling,
// its slot goes to the next request, which can close the breaker.
func TestTrickledUploadsDoNotPinBreakerHalfOpen(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body) // reads the body before it answers
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	cfg, err := config.Parse(strings.NewReader(fmt.Sprintf(`
routes:
  - match: { path_prefix: / }
    upstream: %q
    timeout: 500ms
    body_timeout: 1s
    breaker: { error_rate: 0.5, min_requests: 2, open_for: 300ms }
`, up.URL)))
	if err != nil {
		t.Fatal(err)
	}
	pol := New(Options{})
	p := proxy.New(cfg, proxy.Options{Policies: pol, Stages: pol.Stages()})
	srv := httptest.NewServer(p)
	defer func() {
		srv.Close()
		p.CloseIdleConnections()
	}()
	get := func(path string) int {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	get("/fail")
	get("/fail")
	if c := get("/ok"); c != http.StatusServiceUnavailable {
		t.Fatalf("breaker did not open: %d", c)
	}
	time.Sleep(350 * time.Millisecond) // open_for elapsed: the next requests are probes

	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() {
		close(stop)
		wg.Wait()
	}()
	addr := strings.TrimPrefix(srv.URL, "http://")
	for range 3 {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "POST /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 100000000\r\n\r\nx")
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = conn.Close() }()
			tk := time.NewTicker(200 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tk.C:
					if _, err := conn.Write([]byte("x")); err != nil {
						return
					}
				}
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	n503, ok := 0, 0
	for time.Since(start) < 3*time.Second && ok < 5 {
		if get("/ok") == http.StatusServiceUnavailable {
			n503++
		} else {
			ok++
		}
		time.Sleep(50 * time.Millisecond)
	}
	state, _, _ := pol.BreakerState("/")
	t.Logf("with 3 trickling uploads: 503=%d ok=%d breaker=%s after %v", n503, ok, state, time.Since(start).Round(time.Millisecond))
	if ok < 5 || state != "closed" {
		t.Fatalf("trickled uploads pinned the breaker: ok=%d state=%s", ok, state)
	}
}
