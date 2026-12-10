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

// probeFixture serves one route "/" with a breaker (open_for 300ms) in front
// of handler and trips it with two failing requests.
func probeFixture(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *Builder) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(up.Close)
	cfg, err := config.Parse(strings.NewReader(fmt.Sprintf(`
routes:
  - match: { path_prefix: / }
    upstream: %q
    timeout: 5s
    body_timeout: 2s
    breaker: { error_rate: 0.5, min_requests: 2, open_for: 300ms }
`, up.URL)))
	if err != nil {
		t.Fatal(err)
	}
	pol := New(Options{})
	p := proxy.New(cfg, proxy.Options{Policies: pol, Stages: pol.Stages()})
	srv := httptest.NewServer(p)
	t.Cleanup(func() {
		srv.Close()
		p.CloseIdleConnections()
	})
	for range 2 {
		resp, err := http.Get(srv.URL + "/fail")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if state, _, _ := pol.BreakerState("/"); state != "open" {
		t.Fatalf("breaker %s after two failures, want open", state)
	}
	return srv, pol
}

// An attacker that keeps starting trickled uploads, small and large, must not
// win the half-open probe slots: requests whose body has not arrived are
// never probes, so the legitimate requests close the breaker.
func TestRacingTrickledUploadsDoNotHoldHalfOpen(t *testing.T) {
	srv, pol := probeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	addr := strings.TrimPrefix(srv.URL, "http://")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() {
		close(stop)
		wg.Wait()
	}()
	attack := func(contentLength int) {
		defer wg.Done()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprintf(conn, "POST /upload HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\nx", contentLength)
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
	}
	wg.Add(1)
	go func() { // a new trickled upload every 4 ms, alternating small and large
		defer wg.Done()
		tk := time.NewTicker(4 * time.Millisecond)
		defer tk.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tk.C:
				wg.Add(1)
				go attack([]int{10, 100000000}[i%2])
			}
		}
	}()
	start := time.Now()
	ok, shed := 0, 0
	for time.Since(start) < 4*time.Second && ok < 5 {
		resp, err := http.Get(srv.URL + "/ok")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			ok++
		} else {
			shed++
		}
		time.Sleep(50 * time.Millisecond)
	}
	state, _, _ := pol.BreakerState("/")
	t.Logf("attacker 250 trickled uploads/s: ok=%d shed=%d breaker=%s after %v", ok, shed, state, time.Since(start).Round(time.Millisecond))
	if ok < 5 || state != "closed" {
		t.Fatalf("racing trickled uploads held the breaker: ok=%d state=%s", ok, state)
	}
}

// A healthy upstream slower than open_for must still close the breaker under
// steady traffic: a probe keeps its slot until its answer arrives.
func TestSlowHealthyUpstreamClosesBreaker(t *testing.T) {
	srv, pol := probeFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(700 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // 20 req/s
		defer wg.Done()
		tk := time.NewTicker(50 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				wg.Add(1)
				go func() {
					defer wg.Done()
					if resp, err := http.Get(srv.URL + "/ok"); err == nil {
						_ = resp.Body.Close()
					}
				}()
			}
		}
	}()
	start := time.Now()
	state := ""
	for time.Since(start) < 4*time.Second {
		if state, _, _ = pol.BreakerState("/"); state == "closed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	t.Logf("700 ms upstream, open_for 300ms, 20 req/s: breaker %s after %v", state, time.Since(start).Round(time.Millisecond))
	if state != "closed" {
		t.Fatalf("breaker %s after 4 s of healthy but slow answers, want closed", state)
	}
}

// A small request body is read ahead and the request serves as a probe, so a
// route that only takes POSTs can close its breaker; the body reaches the
// upstream unchanged. A chunked upload is refused while half-open.
func TestSmallBodiesAreProbes(t *testing.T) {
	got := make(chan string, 8)
	srv, pol := probeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
		w.WriteHeader(http.StatusOK)
	})
	time.Sleep(350 * time.Millisecond)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/c", io.NopCloser(strings.NewReader("chunked")))
	req.ContentLength = -1
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("chunked upload while half-open: %d, want 503", resp.StatusCode)
	}
	for i := range 3 {
		resp, err := http.Post(srv.URL+"/p", "text/plain", strings.NewReader(fmt.Sprintf("body-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("probe POST %d: %d", i, resp.StatusCode)
		}
		if b := <-got; b != fmt.Sprintf("body-%d", i) {
			t.Errorf("upstream got %q", b)
		}
	}
	if state, _, _ := pol.BreakerState("/"); state != "closed" {
		t.Fatalf("breaker %s after three successful POST probes, want closed", state)
	}
}
