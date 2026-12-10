package upstream

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func noSleep(context.Context, time.Duration) error { return nil }

func newService(t *testing.T, opts Options) *Service {
	t.Helper()
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.sleep = noSleep
	return s
}

func get(t *testing.T, h http.Handler, path string) (*httptest.ResponseRecorder, reply) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var rep reply
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	return rec, rep
}

func TestHealthzEveryMode(t *testing.T) {
	for _, mode := range []string{ModeHealthy, ModeSlow, ModeFlaky, ModeDegrading, ModeTail} {
		s := newService(t, DefaultOptions(mode))
		rec, _ := get(t, s.Handler(), "/healthz")
		if rec.Code != http.StatusOK {
			t.Errorf("%s /healthz = %d", mode, rec.Code)
		}
	}
}

func TestHealthyAnswersAnyPath(t *testing.T) {
	h := newService(t, DefaultOptions(ModeHealthy)).Handler()
	for _, p := range []string{"/", "/orders/1", "/a/b/c"} {
		rec, rep := get(t, h, p)
		if rec.Code != http.StatusOK || rep.Path != p || rep.Mode != ModeHealthy {
			t.Errorf("GET %s = %d %+v", p, rec.Code, rep)
		}
	}
}

func TestFlakyErrorRate(t *testing.T) {
	for _, tc := range []struct {
		rate float64
		want int
	}{{0, http.StatusOK}, {1, http.StatusInternalServerError}} {
		opts := DefaultOptions(ModeFlaky)
		opts.ErrorRate = tc.rate
		h := newService(t, opts).Handler()
		for i := 0; i < 20; i++ {
			if rec, _ := get(t, h, "/x"); rec.Code != tc.want {
				t.Fatalf("rate %v: status %d, want %d", tc.rate, rec.Code, tc.want)
			}
		}
	}

	opts := DefaultOptions(ModeFlaky)
	opts.ErrorRate = 0.3
	s := newService(t, opts)
	vals := []float64{0.1, 0.5, 0.29, 0.31}
	i := 0
	s.uniform = func() float64 { v := vals[i%len(vals)]; i++; return v }
	failures := 0
	for range vals {
		if rec, _ := get(t, s.Handler(), "/x"); rec.Code == http.StatusInternalServerError {
			failures++
		}
	}
	if failures != 2 {
		t.Errorf("failures = %d, want 2", failures)
	}
}

func TestSlowLognormal(t *testing.T) {
	s := newService(t, DefaultOptions(ModeSlow))
	s.normal = func() float64 { return 0 }
	if d := s.latency(1); d != 200*time.Millisecond {
		t.Errorf("median latency = %v, want 200ms", d)
	}
	s.normal = func() float64 { return 100 }
	if d := s.latency(1); d != s.opts.MaxLatency {
		t.Errorf("latency not capped: %v", d)
	}

	// Real sampler: the sample median sits near the configured median.
	s.normal = rand.NormFloat64
	below := 0
	const n = 4000
	for i := 0; i < n; i++ {
		if s.latency(1) < 200*time.Millisecond {
			below++
		}
	}
	if frac := float64(below) / n; frac < 0.45 || frac > 0.55 {
		t.Errorf("fraction below median = %.3f, want about 0.5", frac)
	}
}

func TestDegradingGrowsWithInflight(t *testing.T) {
	s := newService(t, DefaultOptions(ModeDegrading))
	prev := time.Duration(0)
	for _, n := range []int64{1, 16, 32, 64, 128} {
		d := s.latency(n)
		if d <= prev {
			t.Errorf("latency(%d) = %v, not above %v", n, d, prev)
		}
		prev = d
	}
	if d := s.latency(32); d != 20*time.Millisecond {
		t.Errorf("latency at knee = %v, want 2x base", d)
	}
}

func TestDegradingCountsConcurrency(t *testing.T) {
	s := newService(t, DefaultOptions(ModeDegrading))
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	s.sleep = func(ctx context.Context, _ time.Duration) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h := s.Handler()
	var wg sync.WaitGroup
	results := make(chan int64, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, rep := get(t, h, "/r")
			results <- rep.Inflight
		}()
	}
	for i := 0; i < 4; i++ {
		<-entered
	}
	close(release)
	wg.Wait()
	close(results)
	maxSeen := int64(0)
	for v := range results {
		maxSeen = max(maxSeen, v)
	}
	if maxSeen != 4 {
		t.Errorf("max in-flight seen = %d, want 4", maxSeen)
	}
	if s.inflight.Load() != 0 {
		t.Errorf("in-flight not released: %d", s.inflight.Load())
	}
}

func TestValidate(t *testing.T) {
	bad := []Options{
		{Mode: "chaotic", MaxLatency: time.Second, Knee: 1},
		func() Options { o := DefaultOptions(ModeFlaky); o.ErrorRate = 1.5; return o }(),
		func() Options { o := DefaultOptions(ModeDegrading); o.Knee = 0; return o }(),
		func() Options { o := DefaultOptions(ModeSlow); o.SlowSigma = -1; return o }(),
	}
	for _, o := range bad {
		if _, err := New(o); err == nil {
			t.Errorf("New(%+v) succeeded", o)
		}
	}
}

func TestSleepHonoursCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepCtx(ctx, time.Hour); err == nil {
		t.Error("sleep ignored cancellation")
	}
}

func TestHealthyFixedLatency(t *testing.T) {
	opts := DefaultOptions(ModeHealthy)
	if got := newService(t, opts).latency(1); got != 0 {
		t.Errorf("default healthy latency = %v, want 0", got)
	}
	opts.Latency = 2 * time.Millisecond
	s := newService(t, opts)
	if got := s.latency(1); got != 2*time.Millisecond {
		t.Errorf("latency = %v, want 2ms", got)
	}
	_, rep := get(t, s.Handler(), "/x")
	if rep.LatencyMs != 2 {
		t.Errorf("reply latency_ms = %v, want 2", rep.LatencyMs)
	}
	opts.Latency = -time.Millisecond
	if _, err := New(opts); err == nil {
		t.Error("negative latency accepted")
	}
}

func TestEchoesJSONBody(t *testing.T) {
	h := newService(t, DefaultOptions(ModeHealthy)).Handler()
	for _, tc := range []struct{ ct, body, want string }{
		{"application/json", `{"qty":2}`, `{"qty":2}`},
		{"application/json; charset=utf-8", `[1]`, `[1]`},
		{"application/json", `{"qty":`, ``},
		{"text/plain", `{"qty":2}`, ``},
	} {
		req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.ct)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var rep reply
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		if string(rep.Echo) != tc.want {
			t.Errorf("%s %s: echo %q, want %q", tc.ct, tc.body, rep.Echo, tc.want)
		}
	}
}

func TestTailMode(t *testing.T) {
	opts := DefaultOptions(ModeTail)
	opts.Latency = 10 * time.Millisecond
	opts.TailRate = 0.1
	s := newService(t, opts)
	rng := rand.New(rand.NewPCG(1, 2))
	s.uniform = rng.Float64
	slow := 0
	const n = 20000
	for range n {
		switch d := s.latency(1); d {
		case opts.TailLatency:
			slow++
		case opts.Latency:
		default:
			t.Fatalf("latency %v", d)
		}
	}
	if got := float64(slow) / n; got < 0.09 || got > 0.11 {
		t.Errorf("tail share %.3f, want about 0.1", got)
	}
}

func TestFlakyErrorCodeAndServedCount(t *testing.T) {
	opts := DefaultOptions(ModeFlaky)
	opts.ErrorRate, opts.ErrorCode = 1, http.StatusServiceUnavailable
	s := newService(t, opts)
	h := s.Handler()
	for range 3 {
		if rec, _ := get(t, h, "/x"); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d", rec.Code)
		}
	}
	rec, _ := get(t, h, "/healthz")
	var hz struct{ Served int64 }
	if err := json.Unmarshal(rec.Body.Bytes(), &hz); err != nil || hz.Served != 3 {
		t.Errorf("healthz served = %d (%v), want 3", hz.Served, err)
	}
	opts.ErrorCode = 200
	if opts.Validate() == nil {
		t.Error("error code 200 accepted")
	}
}
