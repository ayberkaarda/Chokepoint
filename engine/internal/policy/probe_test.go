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

// routesFixture serves the given routes (prefix -> upstream handler), each
// with its own breaker (open_for 300ms), and trips every breaker.
func routesFixture(t *testing.T, prefixes []string, timeout string, handler http.HandlerFunc) (*httptest.Server, *Builder) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/fail") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(up.Close)
	var b strings.Builder
	b.WriteString("routes:\n")
	for _, p := range prefixes {
		fmt.Fprintf(&b, "  - match: { path_prefix: %s }\n    upstream: %q\n    timeout: %s\n    body_timeout: 2s\n    breaker: { error_rate: 0.5, min_requests: 2, open_for: 300ms }\n", p, up.URL, timeout)
	}
	cfg, err := config.Parse(strings.NewReader(b.String()))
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
	for _, pre := range prefixes {
		for range 2 {
			resp, err := http.Get(srv.URL + pre + "/fail")
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
		}
		if state, _, _ := pol.BreakerState(pre); state != "open" {
			t.Fatalf("%s: breaker %s after two failures, want open", pre, state)
		}
	}
	return srv, pol
}

// postUntilClosed sends one upload every 50 ms for up to limit and reports
// whether the route's breaker closed.
func postUntilClosed(t *testing.T, pol *Builder, prefix string, body func() *http.Request, limit time.Duration) (string, int, int) {
	t.Helper()
	start := time.Now()
	ok, shed := 0, 0
	for time.Since(start) < limit {
		resp, err := http.DefaultClient.Do(body())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			ok++
		} else {
			shed++
		}
		if state, _, _ := pol.BreakerState(prefix); state == "closed" {
			return state, ok, shed
		}
		time.Sleep(50 * time.Millisecond)
	}
	state, _, _ := pol.BreakerState(prefix)
	return state, ok, shed
}

// A route whose requests all stream their body (chunked, or longer than the
// read-ahead limit) must still leave half-open: once no eligible probe came
// for open_for, a streamed request is admitted as a probe, one at a time.
func TestUploadOnlyRouteLeavesHalfOpen(t *testing.T) {
	srv, pol := routesFixture(t, []string{"/chunked", "/large"}, "2s", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	chunked := func() *http.Request {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/chunked/up", io.NopCloser(strings.NewReader(strings.Repeat("c", 1024))))
		req.ContentLength = -1
		return req
	}
	large := func() *http.Request {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/large/up", strings.NewReader(strings.Repeat("l", 100<<10)))
		return req
	}
	for prefix, mk := range map[string]func() *http.Request{"/chunked": chunked, "/large": large} {
		state, ok, shed := postUntilClosed(t, pol, prefix, mk, 4*time.Second)
		t.Logf("%s only: ok=%d shed=%d breaker=%s", prefix, ok, shed, state)
		if state != "closed" {
			t.Errorf("%s: breaker %s with only streamed uploads, want closed", prefix, state)
		}
	}
}

// Trickled uploads that announce 64 KiB but send almost nothing must not use
// up the read-ahead budget: it counts the bytes received, per route.
func TestProbeBudgetNotStarvedByTrickles(t *testing.T) {
	srv, pol := routesFixture(t, []string{"/a", "/b"}, "2s", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	time.Sleep(350 * time.Millisecond) // open_for elapsed
	addr := strings.TrimPrefix(srv.URL, "http://")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for range 256 {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "POST /a/up HTTP/1.1\r\nHost: x\r\nContent-Length: 65536\r\n\r\nx")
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
	time.Sleep(200 * time.Millisecond)
	for _, prefix := range []string{"/a", "/b"} {
		state, ok, shed := postUntilClosed(t, pol, prefix, func() *http.Request {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+prefix+"/up", strings.NewReader(strings.Repeat("p", 1024)))
			return req
		}, 3*time.Second)
		t.Logf("%s with 256 trickled 64 KiB uploads on /a: ok=%d shed=%d breaker=%s", prefix, ok, shed, state)
		if state != "closed" {
			t.Errorf("%s: breaker %s, want closed", prefix, state)
		}
	}
}

// Uploads that take longer than a streamed probe's hold (the route timeout
// or open_for, whichever is longer) still count when they succeed, as long
// as the half-open period they probed is still on: a route of long uploads
// must close.
func TestLongUploadsCloseUploadOnlyRoute(t *testing.T) {
	srv, pol := routesFixture(t, []string{"/long"}, "500ms", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	upload := func() int { // a chunked upload that takes 1.5 s
		pr, pw := io.Pipe()
		go func() {
			for range 15 {
				time.Sleep(100 * time.Millisecond)
				if _, err := pw.Write([]byte("x")); err != nil {
					return
				}
			}
			_ = pw.Close()
		}()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/long/up", pr)
		req.ContentLength = -1
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			_ = pr.Close()
			return 0
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		_ = pr.Close()
		return resp.StatusCode
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, shed := 0, 0
	wg.Add(1)
	go func() { // 10 uploads per second
		defer wg.Done()
		tk := time.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				wg.Add(1)
				go func() {
					defer wg.Done()
					code := upload()
					mu.Lock()
					if code == http.StatusOK {
						ok++
					} else {
						shed++
					}
					mu.Unlock()
				}()
			}
		}
	}()
	start := time.Now()
	state := ""
	for time.Since(start) < 8*time.Second {
		if state, _, _ = pol.BreakerState("/long"); state == "closed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	t.Logf("1.5 s uploads, route timeout 500ms, open_for 300ms: ok=%d shed=%d breaker=%s after %v", ok, shed, state, time.Since(start).Round(time.Millisecond))
	if state != "closed" {
		t.Fatalf("breaker %s with uploads longer than the probe hold, want closed", state)
	}
}
