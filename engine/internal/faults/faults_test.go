package faults

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// seeded returns a deterministic Rand that is safe for concurrent use.
func seeded(seed uint64) Rand {
	var mu sync.Mutex
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	return func() float64 {
		mu.Lock()
		defer mu.Unlock()
		return r.Float64()
	}
}

// fixed returns the given numbers in turn, then repeats the last one.
func fixed(vals ...float64) Rand {
	i := 0
	return func() float64 {
		v := vals[min(i, len(vals)-1)]
		i++
		return v
	}
}

func noCount(context.Context, Kind) {}

func TestCompileEmpty(t *testing.T) {
	if s := Compile(nil); s != nil {
		t.Fatalf("Compile(nil) = %v, want nil", s)
	}
	var s *Set
	if p := s.Roll(DefaultRand); p.Delays != 0 || p.Delay != 0 {
		t.Fatalf("nil set rolled %+v", p)
	}
	if _, ok := s.Roll(DefaultRand).Ends(); ok {
		t.Fatal("nil set ends requests")
	}
}

func TestRollOrderAndIndependence(t *testing.T) {
	s := Compile([]config.Fault{
		{Type: config.FaultDelay, Ms: 100, Probability: 0.5},
		{Type: config.FaultDelay, Ms: 20, Probability: 0.5},
		{Type: config.FaultStatus, Code: 503, Probability: 0.5},
		{Type: config.FaultDrop, Probability: 0.5},
	})
	tests := []struct {
		name   string
		draws  []float64
		delay  time.Duration
		delays int
		end    Kind
		ends   bool
		used   int
	}{
		{"none", []float64{0.9, 0.9, 0.9, 0.9}, 0, 0, 0, false, 4},
		{"both delays", []float64{0.1, 0.1, 0.9, 0.9}, 120 * time.Millisecond, 2, 0, false, 4},
		{"second delay and status", []float64{0.9, 0.1, 0.1}, 20 * time.Millisecond, 1, Status, true, 3},
		{"drop only", []float64{0.9, 0.9, 0.9, 0.1}, 0, 0, Drop, true, 4},
		// A status that fires ends the evaluation: the drop is not drawn.
		{"status before drop", []float64{0.9, 0.9, 0.4}, 0, 0, Status, true, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			used := 0
			rnd := func() float64 { v := tt.draws[used]; used++; return v }
			p := s.Roll(rnd)
			k, ends := p.Ends()
			if p.Delay != tt.delay || p.Delays != tt.delays || ends != tt.ends || (ends && k != tt.end) {
				t.Errorf("plan = %+v ends %v %v", p, k, ends)
			}
			if used != tt.used {
				t.Errorf("draws used = %d, want %d", used, tt.used)
			}
		})
	}
}

func TestProbabilityBounds(t *testing.T) {
	never := Compile([]config.Fault{{Type: config.FaultDrop, Probability: 0}})
	always := Compile([]config.Fault{{Type: config.FaultDrop, Probability: 1}})
	// The extremes of the generator's range.
	for _, v := range []float64{0, math.Nextafter(1, 0)} {
		if _, ok := never.Roll(fixed(v)).Ends(); ok {
			t.Errorf("p=0 fired on draw %v", v)
		}
		if _, ok := always.Roll(fixed(v)).Ends(); !ok {
			t.Errorf("p=1 did not fire on draw %v", v)
		}
	}
	// p=0 does not even draw.
	if _, ok := never.Roll(func() float64 { t.Fatal("drew for p=0"); return 0 }).Ends(); ok {
		t.Error("p=0 fired")
	}
}

// TestProbabilityStatistics checks the fire rate of each fault over seeded
// runs: within five standard deviations of the configured probability, and
// independent of the other faults.
func TestProbabilityStatistics(t *testing.T) {
	const n = 100_000
	s := Compile([]config.Fault{
		{Type: config.FaultDelay, Ms: 1, Probability: 0.1},
		{Type: config.FaultDelay, Ms: 1000, Probability: 0.5},
		{Type: config.FaultStatus, Code: 503, Probability: 0.02},
	})
	for _, seed := range []uint64{1, 2, 42, 1234} {
		var small, large, both, status int
		rnd := seeded(seed)
		for range n {
			p := s.Roll(rnd)
			hasSmall := p.Delay%time.Second != 0
			hasLarge := p.Delay >= time.Second
			if hasSmall {
				small++
			}
			if hasLarge {
				large++
			}
			if hasSmall && hasLarge {
				both++
			}
			if _, ok := p.Ends(); ok {
				status++
			}
		}
		check := func(name string, got int, p float64) {
			t.Helper()
			sigma := math.Sqrt(n * p * (1 - p))
			if d := math.Abs(float64(got) - n*p); d > 5*sigma {
				t.Errorf("seed %d: %s fired %d times, want %.0f ± %.0f", seed, name, got, n*p, 5*sigma)
			}
		}
		check("delay 0.1", small, 0.1)
		check("delay 0.5", large, 0.5)
		check("both delays", both, 0.05)
		check("status 0.02", status, 0.02)
	}
}

func TestJitterRange(t *testing.T) {
	s := Compile([]config.Fault{{Type: config.FaultDelay, Ms: 100, JitterMs: 50, Probability: 1}})
	lo, hi := time.Hour, time.Duration(0)
	rnd := seeded(7)
	for range 10_000 {
		d := s.Roll(rnd).Delay
		lo, hi = min(lo, d), max(hi, d)
	}
	if lo < 50*time.Millisecond || hi > 150*time.Millisecond {
		t.Fatalf("delay range [%v, %v], want within [50ms, 150ms]", lo, hi)
	}
	if lo > 55*time.Millisecond || hi < 145*time.Millisecond {
		t.Fatalf("delay range [%v, %v] does not cover the jitter", lo, hi)
	}
	// Exact ends of the draw.
	if d := s.Roll(fixed(0, 0)).Delay; d != 50*time.Millisecond {
		t.Errorf("lowest draw: %v", d)
	}
}

type counted struct {
	mu sync.Mutex
	n  map[Kind]int
}

func (c *counted) count(_ context.Context, k Kind) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[Kind]int{}
	}
	c.n[k]++
}

func (c *counted) get(k Kind) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[k]
}

func nextOK(hits *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "upstream")
	})
}

func TestServeStatus(t *testing.T) {
	var hits atomic.Int64
	var c counted
	s := Compile([]config.Fault{{Type: config.FaultStatus, Code: 503, Probability: 1}})
	rec := httptest.NewRecorder()
	s.Serve(rec, httptest.NewRequest(http.MethodGet, "/x", nil), nextOK(&hits), DefaultRand, c.count)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(Header) != "status" {
		t.Fatalf("got %d %v", rec.Code, rec.Header())
	}
	if want := "injected fault: 503 Service Unavailable\n"; rec.Body.String() != want {
		t.Errorf("body = %q, want %q", rec.Body.String(), want)
	}
	if hits.Load() != 0 {
		t.Error("next was called for a status fault")
	}
	if c.get(Status) != 1 {
		t.Errorf("counted %v", c.n)
	}

	// A custom body; HEAD gets none; 204 gets no body or length.
	s = Compile([]config.Fault{{Type: config.FaultStatus, Code: 429, Body: `{"error":"busy"}`, Probability: 1}})
	rec = httptest.NewRecorder()
	s.Serve(rec, httptest.NewRequest(http.MethodGet, "/x", nil), nextOK(&hits), DefaultRand, noCount)
	if rec.Code != 429 || rec.Body.String() != `{"error":"busy"}` || rec.Header().Get("Content-Length") != "16" {
		t.Errorf("custom body: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = httptest.NewRecorder()
	s.Serve(rec, httptest.NewRequest(http.MethodHead, "/x", nil), nextOK(&hits), DefaultRand, noCount)
	if rec.Code != 429 || rec.Body.Len() != 0 {
		t.Errorf("HEAD: %d %q", rec.Code, rec.Body.String())
	}
	s = Compile([]config.Fault{{Type: config.FaultStatus, Code: 204, Probability: 1}})
	rec = httptest.NewRecorder()
	s.Serve(rec, httptest.NewRequest(http.MethodGet, "/x", nil), nextOK(&hits), DefaultRand, noCount)
	if rec.Code != 204 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "" {
		t.Errorf("204: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
}

func TestServeDelayThenForward(t *testing.T) {
	var hits atomic.Int64
	var c counted
	s := Compile([]config.Fault{
		{Type: config.FaultDelay, Ms: 30, Probability: 1},
		{Type: config.FaultDelay, Ms: 20, Probability: 1},
	})
	rec := httptest.NewRecorder()
	start := time.Now()
	s.Serve(rec, httptest.NewRequest(http.MethodGet, "/x", nil), nextOK(&hits), DefaultRand, c.count)
	if el := time.Since(start); el < 50*time.Millisecond {
		t.Errorf("returned after %v, want at least 50ms", el)
	}
	if rec.Code != 200 || rec.Body.String() != "upstream" || hits.Load() != 1 {
		t.Errorf("got %d %q hits %d", rec.Code, rec.Body.String(), hits.Load())
	}
	if got := rec.Header().Values(Header); len(got) != 2 || got[0] != "delay" {
		t.Errorf("%s = %v, want two delay values", Header, got)
	}
	if c.get(Delay) != 2 {
		t.Errorf("counted %v", c.n)
	}
}

// TestDelayHonoursCancel: a client that leaves during the delay ends the
// handler at once; the request is not forwarded and nothing keeps sleeping
// (goleak checks at the end of the package).
func TestDelayHonoursCancel(t *testing.T) {
	var hits atomic.Int64
	s := Compile([]config.Fault{{Type: config.FaultDelay, Ms: 60_000, Probability: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		r := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx)
		s.Serve(httptest.NewRecorder(), r, nextOK(&hits), DefaultRand, noCount)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler still sleeping after the client left")
	}
	if el := time.Since(start); el > 5*time.Second || hits.Load() != 0 {
		t.Errorf("elapsed %v, hits %d", el, hits.Load())
	}
}

// TestDropFromClient: the client sees its connection closed without an
// answer, and the server logs nothing.
func TestDropFromClient(t *testing.T) {
	var hits atomic.Int64
	var c counted
	s := Compile([]config.Fault{{Type: config.FaultDrop, Probability: 1}})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Serve(w, r, nextOK(&hits), DefaultRand, c.count)
	}))
	var logged atomic.Int64
	srv.Config.ErrorLog = newCountingLogger(&logged)
	srv.Start()
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	for range 3 {
		resp, err := client.Get(srv.URL + "/x")
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("got response %d, want a closed connection", resp.StatusCode)
		}
	}
	if hits.Load() != 0 || c.get(Drop) != 3 {
		t.Errorf("hits %d, counted %v", hits.Load(), c.n)
	}
	if logged.Load() != 0 {
		t.Errorf("server logged %d lines for drops", logged.Load())
	}
}

// TestDropWithoutHijack aborts the handler (HTTP/2, recorders).
func TestDropWithoutHijack(t *testing.T) {
	s := Compile([]config.Fault{{Type: config.FaultDrop, Probability: 1}})
	defer func() {
		if err, _ := recover().(error); !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", err)
		}
	}()
	s.Serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), http.NotFoundHandler(), DefaultRand, noCount)
}

func TestDefaultRandConcurrent(t *testing.T) {
	s := Compile([]config.Fault{{Type: config.FaultStatus, Code: 500, Probability: 0.5}})
	var fired atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10_000 {
				if _, ok := s.Roll(DefaultRand).Ends(); ok {
					fired.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if f := float64(fired.Load()) / 80_000; f < 0.48 || f > 0.52 {
		t.Errorf("fire rate %.3f, want about 0.5", f)
	}
}

type countingWriter struct{ n *atomic.Int64 }

func (w countingWriter) Write(p []byte) (int, error) {
	w.n.Add(1)
	return len(p), nil
}

func newCountingLogger(n *atomic.Int64) *log.Logger { return log.New(countingWriter{n}, "", 0) }

func TestKindString(t *testing.T) {
	for k, want := range map[Kind]string{Delay: "delay", Status: "status", Drop: "drop", 9: "unknown"} {
		if k.String() != want {
			t.Errorf("%d: %q", k, k.String())
		}
	}
}
