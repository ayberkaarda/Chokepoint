package loadgen

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Stage durations that wrap the total around to a small value must not get
// past the duration cap.
func TestDurationCapCannotBeOverflowed(t *testing.T) {
	var huge, tail Duration
	if err := huge.UnmarshalJSON([]byte(`"2562047h47m16.854775807s"`)); err != nil {
		t.Fatal(err)
	}
	if err := tail.UnmarshalJSON([]byte(`"1m0.000000002s"`)); err != nil {
		t.Fatal(err)
	}
	sc := Scenario{Path: "/", Stages: []Stage{
		{Model: ModelOpen, Rate: 1, Duration: huge},
		{Model: ModelOpen, Rate: 1, Duration: huge},
		{Model: ModelOpen, Rate: 1, Duration: tail},
	}}
	for _, lim := range []Limits{{}, {MaxDuration: time.Duration(1<<63 - 1)}} {
		c, err := compile(sc, lim.withDefaults(), "http://127.0.0.1:1", nil)
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("limit %v: accepted, total %v", lim.MaxDuration, c.total)
		}
	}
}

// A drop on a reused keep-alive connection must show up as a connection
// error, not be retried behind the run's back: the target sees exactly the
// requests the report counts as sent.
func TestDropsAreNotRetried(t *testing.T) {
	var hits, drops atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1)%3 == 0 {
			drops.Add(1)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	m := newManager(t, srv, Limits{})
	// GET with a body is replayable unless its rewind function is removed.
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodDelete, http.MethodPut, "GET+body"} {
		hits.Store(0)
		drops.Store(0)
		sc := Scenario{Path: "/", Method: strings.TrimSuffix(method, "+body"), Stages: []Stage{{Model: ModelOpen, Rate: 200, Duration: dur(time.Second)}}}
		if method == http.MethodPut || method == "GET+body" {
			sc.Body = `{"a":1}`
		}
		s := mustRun(t, m, sc).Report().Summary
		if s.Sent != hits.Load() || s.Errors[errConnection] != drops.Load() || drops.Load() == 0 {
			t.Errorf("%s: sent %d, target saw %d; connection errors %d, drops %d", method, s.Sent, hits.Load(), s.Errors[errConnection], drops.Load())
		}
	}
}

func TestMissedSendsCountAsErrors(t *testing.T) {
	srv, _ := okServer(t, 300*time.Millisecond)
	m := newManager(t, srv, Limits{QueueSize: 2})
	s := mustRun(t, m, Scenario{Path: "/", MaxInFlight: 1, Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: dur(2 * time.Second)}}}).Report().Summary
	if s.Missed < 150 || s.Errors[errMissed] != s.Missed {
		t.Fatalf("summary %+v, want most sends missed and listed as errors", s)
	}
	want := float64(s.Missed) / float64(s.Responses+s.Missed)
	if s.ErrorRate < want-0.001 || s.ErrorRate < 0.7 {
		t.Errorf("error rate %v, want missed sends counted (>= %.3f)", s.ErrorRate, want)
	}
}

// Think time ends with the phase, so the next stage starts on time.
func TestThinkTimeEndsWithThePhase(t *testing.T) {
	srv, _ := okServer(t, 0)
	m := newManager(t, srv, Limits{})
	rep := mustRun(t, m, Scenario{Path: "/", Stages: []Stage{
		{Model: ModelClosed, Concurrency: 1, ThinkTime: dur(3 * time.Second), Duration: dur(time.Second)},
		{Model: ModelOpen, Rate: 50, Duration: dur(2 * time.Second)},
	}}).Report()
	open := rep.Stages[1].Summary
	if open.Sent != 100 || open.Late != 0 || open.Latency.P50 > 50 {
		t.Errorf("open stage after a closed one with long think time: %+v", open)
	}
	if rep.Ended.Sub(*rep.Started) > 3500*time.Millisecond {
		t.Errorf("run took %v, want about 3s", rep.Ended.Sub(*rep.Started))
	}
}

func TestClosedRampDown(t *testing.T) {
	var cur atomic.Int64
	var first atomic.Int64
	var mu sync.Mutex
	lateMax := int64(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		now := time.Now().UnixNano()
		first.CompareAndSwap(0, now)
		n := cur.Add(1)
		defer cur.Add(-1)
		if time.Duration(now-first.Load()) > 1700*time.Millisecond {
			mu.Lock()
			lateMax = max(lateMax, n)
			mu.Unlock()
		}
		time.Sleep(10 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	m := newManager(t, srv, Limits{})
	mustRun(t, m, Scenario{Path: "/", Stages: []Stage{
		{Model: ModelClosed, Concurrency: 8, ToConcurrency: ptr(2), Duration: dur(2 * time.Second)},
	}})
	mu.Lock()
	defer mu.Unlock()
	// The profile is at 3 workers from 1.75s and 2 at the end.
	if lateMax == 0 || lateMax > 3 {
		t.Errorf("concurrency %d in the last 300ms of a ramp from 8 to 2, want at most 3", lateMax)
	}
}

// Runs against this proxy dial the data-plane address whatever the URL
// names.
func TestSelfDialIgnoresTheURLHost(t *testing.T) {
	srv, hits := okServer(t, 0)
	m := newManager(t, srv, Limits{})
	client := m.client(&compiled{self: true, maxInFlight: 1})
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://example.invalid:1/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 1 {
		t.Errorf("the data plane got %d requests, want 1", hits.Load())
	}
}

// sloRun is a finished or running run whose seconds have the given p99
// values in milliseconds (negative: a second without responses).
func sloRun(vals []float64, ended bool, sustain int) *Run {
	r := &Run{c: &compiled{slo: &SLO{Percentile: 99, LatencyMs: 100, SustainS: sustain}}}
	for _, v := range vals {
		s := &second{offered: 10}
		if v >= 0 {
			s.lat.Record(time.Duration(v * float64(time.Millisecond)))
		}
		r.secs = append(r.secs, s)
	}
	if ended {
		r.ended = time.Now()
	}
	return r
}

func TestSLOScan(t *testing.T) {
	cases := []struct {
		name    string
		vals    []float64
		ended   bool
		sustain int
		want    int
	}{
		{"sustained", []float64{10, 1000, 1000, 10}, true, 2, 1},
		{"one-second spike is noise", []float64{10, 1000, 10, 10}, true, 2, -1},
		{"spike counts with sustain 1", []float64{10, 1000, 10, 10}, true, 1, 1},
		{"empty seconds do not interrupt", []float64{10, 1000, -1, 1000}, true, 2, 1},
		{"last second of a finished run", []float64{10, 10, 1000}, true, 2, 2},
		{"last data second before empty trailing seconds", []float64{10, 10, 1000, -1, -1}, true, 2, 2},
		{"running: the last second may still come back", []float64{10, 1000}, false, 2, -1},
		{"running: sustained", []float64{10, 1000, 1000}, false, 2, 1},
		{"never above", []float64{10, 20, -1}, true, 2, -1},
	}
	for _, c := range cases {
		r := sloRun(c.vals, c.ended, c.sustain)
		if got, _ := r.sloScan(len(c.vals)); got != c.want {
			t.Errorf("%s: crossing at %d, want %d", c.name, got, c.want)
		}
	}
}

// The live progress (the /ws frames) does not call a crossing on a spike in
// the last complete second.
func TestLiveProgressWaitsForSustain(t *testing.T) {
	r := sloRun([]float64{10, 1000}, false, 2)
	r.c.phases = []phase{{model: ModelOpen, dur: time.Minute, rate0: 1, rate1: 1}}
	r.c.total = time.Minute
	r.started = time.Now().Add(-2500 * time.Millisecond)
	r.status = StatusRunning
	if p := r.progressOnlyLocked(); p.SLOCrossed {
		t.Error("a one-second spike in a running run must not count as a crossing")
	}
	r.secs = append(r.secs, r.secs[1])
	r.started = r.started.Add(-time.Second)
	if p := r.progressOnlyLocked(); !p.SLOCrossed {
		t.Error("two seconds above the SLO must count")
	}
}

func TestHistoryIsExact(t *testing.T) {
	srv, _ := okServer(t, 0)
	m := newManager(t, srv, Limits{History: 1})
	short := Scenario{Path: "/", Stages: []Stage{{Model: ModelOpen, Rate: 5, Duration: dur(time.Second)}}}
	for range 3 {
		mustRun(t, m, short)
		if n := len(m.List()); n != 1 {
			t.Fatalf("kept %d reports, want 1", n)
		}
	}
	// A run that has just ended frees its slot at once.
	mustRun(t, m, short)
	if _, err := m.Start(short); err != nil {
		t.Fatalf("start right after a run ended: %v", err)
	}
}

func TestReportShowsMissedInErrors(t *testing.T) {
	_, em, n, rate := outcomes(&[6]int64{0, 0, 10, 0, 0, 0}, 0, 0, 10)
	if em[errMissed] != 10 || n != 10 || rate != 0.5 {
		t.Errorf("errors %v responses %d rate %v", em, n, rate)
	}
}

// MaxRPS caps closed stages too: workers share a pacer at the cap, however
// many there are and however fast the target answers.
func TestClosedStageHeldToMaxRPS(t *testing.T) {
	srv, hits := okServer(t, 0)
	m := newManager(t, srv, Limits{MaxRPS: 50, MaxConcurrency: 64})
	rep := runToEnd(t, m, Scenario{Path: "/", Stages: []Stage{
		{Model: ModelClosed, Concurrency: 64, Duration: dur(2 * time.Second)},
	}})
	n := hits.Load()
	t.Logf("closed stage, 64 workers, 2 s, max_rps=50: %d requests reached the target", n)
	if n > 110 || n < 60 {
		t.Fatalf("%d requests in 2 s with max_rps=50, want about 100", n)
	}
	if rep.Summary.Sent != n {
		t.Errorf("report counts %d sends, target saw %d", rep.Summary.Sent, n)
	}
}
