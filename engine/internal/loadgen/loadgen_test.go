package loadgen

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func ptr[T any](v T) *T { return &v }

func dur(d time.Duration) Duration { return Duration(d) }

// newManager returns a manager whose own data plane is srv.
func newManager(t *testing.T, srv *httptest.Server, lim Limits, targets ...string) *Manager {
	t.Helper()
	m, err := NewManager(Options{Self: strings.TrimPrefix(srv.URL, "http://"), Targets: targets, Limits: lim})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return m
}

func runToEnd(t *testing.T, m *Manager, sc Scenario) *Report {
	t.Helper()
	r, err := m.Start(sc)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.Done():
	case <-time.After(60 * time.Second):
		t.Fatal("run did not end")
	}
	return r.Report()
}

func okServer(t *testing.T, delay time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestArrivalsMatchTheProfile(t *testing.T) {
	count := func(p phase) int {
		n := 0
		prev := time.Duration(-1)
		for k := 0; ; k++ {
			off, ok := p.arrival(k)
			if !ok {
				break
			}
			if off <= prev || off >= p.dur {
				t.Fatalf("arrival %d at %v after %v (phase %v)", k, off, prev, p.dur)
			}
			prev = off
			n++
		}
		return n
	}
	cases := []struct {
		name string
		p    phase
		want int
	}{
		{"constant", phase{dur: 2 * time.Second, rate0: 100, rate1: 100}, 200},
		{"ramp up from zero", phase{dur: 2 * time.Second, rate0: 0, rate1: 200}, 200},
		{"ramp down to zero", phase{dur: 2 * time.Second, rate0: 200, rate1: 0}, 200},
		{"ramp up", phase{dur: 10 * time.Second, rate0: 100, rate1: 1000}, 5500},
		{"fractional", phase{dur: time.Second, rate0: 2.5, rate1: 2.5}, 2},
	}
	for _, c := range cases {
		if got := count(c.p); got < c.want-1 || got > c.want+1 {
			t.Errorf("%s: %d arrivals, want %d±1", c.name, got, c.want)
		}
	}
	// A constant rate is evenly spaced with half an interval at each edge.
	p := phase{dur: time.Second, rate0: 10, rate1: 10}
	if off, _ := p.arrival(0); off != 50*time.Millisecond {
		t.Errorf("first arrival at %v, want 50ms", off)
	}
}

func TestCompileExpandsSteps(t *testing.T) {
	sc := Scenario{Path: "/x", Stages: []Stage{
		{Model: ModelOpen, Rate: 100, ToRate: ptr(400.0), Steps: 4, Duration: dur(8 * time.Second)},
		{Model: ModelClosed, Concurrency: 2, ToConcurrency: ptr(8), Steps: 3, Duration: dur(3 * time.Second)},
	}}
	c, err := compile(sc, Limits{}.withDefaults(), "http://127.0.0.1:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.phases) != 7 || c.total != 11*time.Second {
		t.Fatalf("got %d phases over %v, want 7 over 11s", len(c.phases), c.total)
	}
	wantRates := []float64{100, 200, 300, 400}
	for i, w := range wantRates {
		if p := c.phases[i]; p.rate0 != w || p.rate1 != w || p.start != time.Duration(2*i)*time.Second {
			t.Errorf("step %d: %+v, want rate %v from %ds", i, p, w, 2*i)
		}
	}
	for i, w := range []int{2, 5, 8} {
		if p := c.phases[4+i]; p.conc0 != w || p.model != ModelClosed || p.step != i {
			t.Errorf("closed step %d: %+v, want concurrency %d", i, p, w)
		}
	}
}

func TestCompileRefusesBadScenarios(t *testing.T) {
	lim := Limits{MaxRPS: 1000, MaxConcurrency: 50, MaxDuration: time.Minute}.withDefaults()
	open := []Stage{{Model: ModelOpen, Rate: 10, Duration: dur(time.Second)}}
	cases := []struct {
		name string
		sc   Scenario
		want string
	}{
		{"no path", Scenario{Stages: open}, "path: required"},
		{"absolute URL", Scenario{Path: "http://evil.example/x", Stages: open}, "single /"},
		{"scheme-relative", Scenario{Path: "//evil.example/x", Stages: open}, "single /"},
		{"control char", Scenario{Path: "/a\nb", Stages: open}, "control"},
		{"fragment", Scenario{Path: "/a#b", Stages: open}, "fragment"},
		{"target not allowed", Scenario{Target: "http://10.0.0.1:80", Path: "/", Stages: open}, "not allowed"},
		{"target with credentials", Scenario{Target: "http://u:p@a.example", Path: "/", Stages: open}, "credentials"},
		{"host header", Scenario{Path: "/", Headers: map[string]string{"host": "x"}, Stages: open}, "Host cannot be set"},
		{"xff header", Scenario{Path: "/", Headers: map[string]string{"X-Forwarded-For": "1.2.3.4"}, Stages: open}, "cannot be set"},
		{"header injection", Scenario{Path: "/", Headers: map[string]string{"X-A": "a\r\nX-B: b"}, Stages: open}, "control character"},
		{"bad method", Scenario{Method: "CONNECT", Path: "/", Stages: open}, "method"},
		{"no stages", Scenario{Path: "/"}, "at least one stage"},
		{"rate too high", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 5000, Duration: dur(time.Second)}}}, "rates must be"},
		{"ramp too high", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 1, ToRate: ptr(1e6), Duration: dur(time.Second)}}}, "rates must be"},
		{"zero rate", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Duration: dur(time.Second)}}}, "must be positive"},
		{"too long", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 1, Duration: dur(2 * time.Minute)}}}, "duration must be from 1s to 1m0s"},
		{"too long together", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 1, Duration: dur(40 * time.Second)}, {Model: ModelOpen, Rate: 1, Duration: dur(40 * time.Second)}}}, "longer than the limit"},
		{"dot segment", Scenario{Path: "/../admin", Stages: open}, ". or .. segments"},
		{"escaped dot segment", Scenario{Path: "/a/%2e%2E/b", Stages: open}, ". or .. segments"},
		{"escaped dot segment and slash", Scenario{Path: "/a/%2e%2e%2fb", Stages: open}, "must not contain"},
		{"bad escape", Scenario{Path: "/a/%zz", Stages: open}, "path"},
		{"path parameter", Scenario{Path: "/api/..;/admin", Stages: open}, "must not contain"},
		{"backslash", Scenario{Path: "/a\\..\\x", Stages: open}, "must not contain"},
		{"double escape", Scenario{Path: "/a/%252e%252e/x", Stages: open}, "must not contain"},
		{"escaped slash", Scenario{Path: "/a%2F..%2Fx", Stages: open}, "must not contain"},
		{"escaped backslash", Scenario{Path: "/a%5c..%5Cx", Stages: open}, "must not contain"},
		{"client ip header", Scenario{Path: "/", Headers: map[string]string{"X-Real-IP": "1.2.3.4"}, Stages: open}, "cannot be set"},
		{"cdn client ip header", Scenario{Path: "/", Headers: map[string]string{"cf-connecting-ip": "1.2.3.4"}, Stages: open}, "cannot be set"},
		{"idempotency key", Scenario{Path: "/", Headers: map[string]string{"Idempotency-Key": "k"}, Stages: open}, "cannot be set"},
		{"duplicate header with an empty first value", Scenario{Path: "/", Headers: map[string]string{"x-a": "", "X-A": "v"}, Stages: open}, "set twice"},
		{"short stage", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 1, Duration: dur(time.Millisecond)}}}, "duration must be from 1s"},
		{"concurrency too high", Scenario{Path: "/", Stages: []Stage{{Model: ModelClosed, Concurrency: 51, Duration: dur(time.Second)}}}, "concurrency must be"},
		{"mixed fields", Scenario{Path: "/", Stages: []Stage{{Model: ModelClosed, Concurrency: 1, Rate: 3, Duration: dur(time.Second)}}}, "belong to open"},
		{"steps without end", Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 1, Steps: 2, Duration: dur(2 * time.Second)}}}, "steps need to_rate"},
		{"unknown model", Scenario{Path: "/", Stages: []Stage{{Model: "poisson", Rate: 1, Duration: dur(time.Second)}}}, "model must be"},
		{"in flight too high", Scenario{Path: "/", MaxInFlight: 51, Stages: open}, "max_in_flight"},
		{"timeout too long", Scenario{Path: "/", Timeout: dur(time.Hour), Stages: open}, "timeout"},
		{"body too large", Scenario{Path: "/", Body: strings.Repeat("x", DefaultMaxBody+1), Stages: open}, "body"},
		{"bad slo", Scenario{Path: "/", Stages: open, SLO: &SLO{Percentile: 10, LatencyMs: 5}}, "slo.percentile"},
		{"slo without latency", Scenario{Path: "/", Stages: open, SLO: &SLO{}}, "slo.latency_ms"},
	}
	for _, c := range cases {
		_, err := compile(c.sc, lim, "http://127.0.0.1:1", []string{"https://allowed.example"})
		var ve *ValidationError
		if !errors.As(err, &ve) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a validation error containing %q", c.name, err, c.want)
		}
	}
	ok := Scenario{Target: "HTTPS://Allowed.example/", Path: "/x?y=1", Method: "post", Stages: open,
		Headers: map[string]string{"x-api-key": "k"}, SLO: &SLO{LatencyMs: 250}}
	c, err := compile(ok, lim, "http://127.0.0.1:1", []string{"https://allowed.example"})
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "https://allowed.example" || c.method != http.MethodPost || c.header.Get("X-Api-Key") != "k" {
		t.Errorf("compiled %+v", c)
	}
	if c.slo.Percentile != 99 || c.slo.SustainS != DefaultSLOSustain {
		t.Errorf("SLO defaults not applied: %+v", c.slo)
	}
}

func TestOpenModelKeepsTheRate(t *testing.T) {
	srv, hits := okServer(t, 2*time.Millisecond)
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Name: "steady", Path: "/x", Headers: map[string]string{"Authorization": "Bearer secret"},
		Stages: []Stage{{Model: ModelOpen, Rate: 200, Duration: dur(2 * time.Second)}},
	})
	if rep.Status != StatusCompleted {
		t.Fatalf("status %s", rep.Status)
	}
	s := rep.Summary
	if s.Offered != 400 || s.Sent != 400 || s.Missed != 0 || s.Responses != 400 || hits.Load() != 400 {
		t.Fatalf("summary %+v, hits %d; want 400 offered, sent and answered", s, hits.Load())
	}
	if s.Codes["2xx"] != 400 || s.ErrorRate != 0 {
		t.Errorf("codes %v error rate %v", s.Codes, s.ErrorRate)
	}
	if s.OfferedRPS < 199 || s.OfferedRPS > 201 {
		t.Errorf("offered rps %v, want 200", s.OfferedRPS)
	}
	if len(rep.Series) < 2 || rep.Series[0].Offered < 195 || rep.Series[0].Offered > 205 {
		t.Errorf("series %+v", rep.Series)
	}
	if s.Latency.P50 < 2 || s.Service.P50 < 2 {
		t.Errorf("latencies %+v %+v must include the 2ms service time", s.Latency, s.Service)
	}
	if rep.Scenario.Headers["Authorization"] != "[REDACTED]" {
		t.Errorf("credential header shown in the report: %v", rep.Scenario.Headers)
	}
	if rep.Target != "self" || rep.Ended == nil || rep.Progress.Status != StatusCompleted {
		t.Errorf("report %+v", rep)
	}
}

// TestCoordinatedOmissionCorrected stalls the target once while an open
// stage runs with a single in-flight slot. The sends scheduled during the
// stall wait for the slot: their latency from the intended time grows with
// the wait, while their service time (from the actual send) stays small.
// A generator that measured from the actual send would report a healthy
// target.
func TestCoordinatedOmissionCorrected(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 20 {
			time.Sleep(400 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Path: "/", MaxInFlight: 1,
		Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: dur(2 * time.Second)}},
	})
	s := rep.Summary
	if s.Sent != 200 || s.Missed != 0 {
		t.Fatalf("sent %d missed %d, want 200 and 0", s.Sent, s.Missed)
	}
	// About 40 sends were due during the 400ms stall.
	if s.Late < 30 {
		t.Errorf("late = %d, want the sends queued behind the stall (>= 30)", s.Late)
	}
	if s.Latency.P90 < 100 {
		t.Errorf("latency p90 = %vms, want the queueing behind the stall to show (>= 100ms)", s.Latency.P90)
	}
	if s.Service.P90 > 50 {
		t.Errorf("service p90 = %vms, want small: only one request was slow", s.Service.P90)
	}
	if s.Service.Max < 400 || s.Latency.Max < 400 {
		t.Errorf("max latency %v / service %v, want the 400ms stall", s.Latency.Max, s.Service.Max)
	}
}

func TestOpenModelCountsMissedSendsWhenTheQueueIsFull(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	m := newManager(t, srv, Limits{QueueSize: 5})
	rep := runToEnd(t, m, Scenario{
		Path: "/", MaxInFlight: 2, Timeout: dur(300 * time.Millisecond),
		Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: dur(time.Second)}},
	})
	s := rep.Summary
	// 2 in flight, 5 queued, the rest missed; at the end the 2 in flight time
	// out and the queued ones are sent after them.
	if s.Offered != 100 || s.Missed < 70 || s.Missed > 95 {
		t.Fatalf("offered %d missed %d, want 100 and most of them missed", s.Offered, s.Missed)
	}
	if s.Errors[errTimeout] == 0 {
		t.Errorf("errors %v, want timeouts", s.Errors)
	}
}

func TestClosedModelHoldsConcurrency(t *testing.T) {
	var cur, peak atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := cur.Add(1)
		defer cur.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Path: "/", Method: http.MethodPost, Body: `{"a":1}`,
		Stages: []Stage{
			{Model: ModelClosed, Concurrency: 1, ToConcurrency: ptr(4), Steps: 2, Duration: dur(2 * time.Second)},
			{Model: ModelClosed, Concurrency: 2, ThinkTime: dur(10 * time.Millisecond), Duration: dur(time.Second)},
		},
	})
	if p := peak.Load(); p != 4 {
		t.Errorf("peak concurrency %d, want 4", p)
	}
	st := rep.Stages
	if len(st) != 3 {
		t.Fatalf("stages %+v", st)
	}
	// 10ms per request: about 100 rps per worker, 50 with 10ms of think time.
	for i, want := range []int64{100, 400, 100} {
		got := st[i].Summary.Sent
		if got < want*6/10 || got > want*11/10 {
			t.Errorf("stage %d sent %d, want about %d", i, got, want)
		}
	}
	s := rep.Summary
	if s.Codes["4xx"] != s.Responses || s.Errors["4xx"] != s.Responses || s.ErrorRate != 1 {
		t.Errorf("418 answers must count as 4xx errors: %+v", s)
	}
	if s.Offered != s.Sent || s.Missed != 0 || s.Late != 0 {
		t.Errorf("closed stages offer what they send: %+v", s)
	}
}

func TestSLOCrossingIsReported(t *testing.T) {
	var first atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		now := time.Now().UnixNano()
		first.CompareAndSwap(0, now)
		// Healthy for the first second and a half, then 40ms per request.
		if time.Duration(now-first.Load()) > 1500*time.Millisecond {
			time.Sleep(40 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Path: "/", SLO: &SLO{Percentile: 99, LatencyMs: 20},
		Stages: []Stage{{Model: ModelOpen, Rate: 50, ToRate: ptr(150.0), Steps: 3, Duration: dur(3 * time.Second)}},
	})
	slo := rep.SLO
	if slo == nil || !slo.Crossed || slo.Second == nil {
		t.Fatalf("slo %+v, want a crossing", slo)
	}
	if *slo.Second != 1 || *slo.Stage != 0 || *slo.Step != 1 {
		t.Errorf("crossing at second %d stage %d step %d, want second 1, stage 0 step 1", *slo.Second, *slo.Stage, *slo.Step)
	}
	if *slo.OfferedRPS < 95 || *slo.OfferedRPS > 105 || *slo.ValueMs <= 20 {
		t.Errorf("crossing offered %v value %v, want about 100 rps above 20ms", *slo.OfferedRPS, *slo.ValueMs)
	}
	if slo.LastOKOfferedRPS < 45 || slo.LastOKOfferedRPS > 55 {
		t.Errorf("last ok offered %v, want about 50", slo.LastOKOfferedRPS)
	}
	if len(slo.Stages) != 3 || !slo.Stages[0].Pass || slo.Stages[2].Pass {
		t.Errorf("stage verdicts %+v", slo.Stages)
	}
	if !rep.Progress.SLOCrossed {
		t.Error("progress must flag the crossing")
	}
}

func TestStopEndsTheRunAndOneRunAtATime(t *testing.T) {
	srv, _ := okServer(t, 0)
	m := newManager(t, srv, Limits{History: 2})
	long := Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 50, Duration: dur(time.Minute)}}}
	r, err := m.Start(long)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(long); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start: %v, want ErrBusy", err)
	}
	if act := m.Active(); len(act) != 1 || act[0].ID != r.ID() || act[0].Status != StatusRunning {
		t.Fatalf("active %+v", act)
	}
	time.Sleep(1200 * time.Millisecond)
	if p := r.Progress(); p.OfferedRPS < 45 || p.Sent == 0 {
		t.Errorf("live progress %+v", p)
	}
	if live := r.Report(); live.Status != StatusRunning || len(live.Series) == 0 || live.Ended != nil {
		t.Errorf("live report %+v", live)
	}
	r.Stop()
	select {
	case <-r.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not end the run")
	}
	if st := r.Report().Status; st != StatusStopped {
		t.Errorf("status %s, want stopped", st)
	}
	if len(m.Active()) != 0 {
		t.Error("no run should be active")
	}
	// History keeps the newest two finished runs.
	short := Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 10, Duration: dur(time.Second)}}}
	var last *Run
	for range 2 {
		last = mustRun(t, m, short)
	}
	runs := m.List()
	if len(runs) != 2 || runs[0] != last {
		t.Errorf("kept %d runs, want the newest 2", len(runs))
	}
	if _, ok := m.Get(r.ID()); ok {
		t.Error("the oldest run should have been forgotten")
	}
}

func mustRun(t *testing.T, m *Manager, sc Scenario) *Run {
	t.Helper()
	r, err := m.Start(sc)
	if err != nil {
		t.Fatal(err)
	}
	<-r.Done()
	return r
}

func TestRunsGoOnlyToTheDataPlane(t *testing.T) {
	// The URL host is ignored for runs against this proxy: the dialer always
	// connects to the data-plane address.
	self, selfHits := okServer(t, 0)
	m := newManager(t, self, Limits{})
	mustRun(t, m, Scenario{Path: "/a", Stages: []Stage{{Model: ModelOpen, Rate: 5, Duration: dur(time.Second)}}})
	if selfHits.Load() != 5 {
		t.Fatalf("self got %d requests, want 5", selfHits.Load())
	}

	// Redirects are not followed.
	other, otherHits := okServer(t, 0)
	redir := httptest.NewServer(http.RedirectHandler(other.URL+"/x", http.StatusFound))
	t.Cleanup(redir.Close)
	m2 := newManager(t, redir, Limits{})
	rep := mustRun(t, m2, Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 5, Duration: dur(time.Second)}}}).Report()
	if otherHits.Load() != 0 || rep.Summary.Codes["3xx"] != 5 {
		t.Errorf("redirect followed: other got %d, codes %v", otherHits.Load(), rep.Summary.Codes)
	}

	// An allowlisted target is reached; any other is refused.
	m3 := newManager(t, self, Limits{}, other.URL)
	rep = mustRun(t, m3, Scenario{Target: other.URL + "/", Path: "/y", Stages: []Stage{{Model: ModelOpen, Rate: 5, Duration: dur(time.Second)}}}).Report()
	if otherHits.Load() != 5 || rep.Target != other.URL {
		t.Errorf("allowlisted target: hits %d target %q", otherHits.Load(), rep.Target)
	}
	if _, err := m3.Start(Scenario{Target: redir.URL, Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 5, Duration: dur(time.Second)}}}); err == nil {
		t.Error("a target outside the allowlist must be refused")
	}
}

func TestCloseStopsRunsAndRefusesNewOnes(t *testing.T) {
	srv, _ := okServer(t, 0)
	m, err := NewManager(Options{Self: strings.TrimPrefix(srv.URL, "http://"), Limits: Limits{MaxRuns: 2}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		r, err := m.Start(Scenario{Path: "/", Stages: []Stage{{Model: ModelClosed, Concurrency: 3, Duration: dur(time.Minute)}}})
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-r.Done()
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Close(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if _, err := m.Start(Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 1, Duration: dur(time.Second)}}}); !errors.Is(err, ErrClosed) {
		t.Errorf("start after close: %v", err)
	}
}

func TestSelfAddr(t *testing.T) {
	for in, want := range map[string]string{
		":8080": "127.0.0.1:8080", "0.0.0.0:80": "127.0.0.1:80", "[::]:8080": "[::1]:8080",
		"10.1.2.3:8080": "10.1.2.3:8080", "localhost:1": "localhost:1",
	} {
		if got, err := SelfAddr(in); err != nil || got != want {
			t.Errorf("SelfAddr(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := SelfAddr("nope"); err == nil {
		t.Error("an address without a port must be refused")
	}
}

func TestQueuedSendsExpireAfterTheTimeout(t *testing.T) {
	srv, hits := okServer(t, 300*time.Millisecond)
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Path: "/", MaxInFlight: 1, Timeout: dur(time.Second),
		Stages: []Stage{{Model: ModelOpen, Rate: 20, Duration: dur(2 * time.Second)}},
	})
	s := rep.Summary
	// One slot serves about three requests a second; the queue's wait passes
	// the 1s timeout after a few sends, and from then on sends expire.
	if s.Expired == 0 || s.Sent+s.Expired != s.Offered || s.Missed != 0 {
		t.Fatalf("summary %+v, want expired sends and sent+expired = offered", s)
	}
	if hits.Load() != s.Sent {
		t.Errorf("target got %d requests, sent %d: expired sends must not be sent", hits.Load(), s.Sent)
	}
	if s.Errors[errTimeout] < s.Expired || s.Latency.Max < 1000 {
		t.Errorf("expired sends must count as timeouts with their wait: %+v", s)
	}
}
