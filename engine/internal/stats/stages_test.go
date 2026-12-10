package stats

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNoteCountsStagesPerWindow(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now), WithHistory(time.Minute))
	for _, st := range []Stage{StageLimited, StageLimited, StageShed, StageFaultDelay, StageFaultStatus, StageFaultDrop, StageRetry, StageHedge, StageHedge} {
		e.Note("/a", st)
	}
	e.Note("/a", Stage(99)) // ignored
	e.Record("/a", 200, time.Millisecond)
	if got := e.Snapshot("/a", time.Second).Stages; got != (Stages{}) {
		t.Errorf("the running second is not reported: %+v", got)
	}
	clk.Advance(time.Second)
	want := Stages{Limited: 2, Shed: 1, Faults: FaultCounts{Delay: 1, Status: 1, Drop: 1}, Retries: 1, Hedges: 2}
	s := e.Snapshot("/a", time.Second)
	if s.Stages != want || s.Count != 1 {
		t.Errorf("stages %+v count %d, want %+v and 1", s.Stages, s.Count, want)
	}
	b, _ := json.Marshal(s)
	if !strings.Contains(string(b), `"stages":{"limited":2,"shed":1,"faults":{"delay":1,"status":1,"drop":1},"retries":1,"hedges":2}`) ||
		strings.Contains(string(b), `"breaker"`) {
		t.Errorf("json %s", b)
	}
	// The slot is cleared when the ring comes round again.
	clk.Advance(time.Minute + time.Second)
	if got := e.Snapshot("/a", time.Minute).Stages; got != (Stages{}) {
		t.Errorf("old stages kept: %+v", got)
	}
}

func TestSeriesHasP95(t *testing.T) {
	clk := newClock()
	e := New(WithClock(clk.Now))
	for i := 1; i <= 100; i++ {
		e.Record("/a", 200, time.Duration(i)*time.Millisecond)
	}
	clk.Advance(time.Second)
	p := e.Series("/a", 1)[0]
	if p.P95 < 90*time.Millisecond || p.P95 > 100*time.Millisecond || p.P95 < p.P50 || p.P95 > p.P99 {
		t.Errorf("p50 %s p95 %s p99 %s", p.P50, p.P95, p.P99)
	}
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"p95_ms"`) {
		t.Errorf("json %s", b)
	}
}
