package loadgen

import (
	"testing"
	"time"
)

// The series records the requests in flight and the queue depth, and a
// finished run's progress keeps the figures of its last second with
// traffic instead of the trailing second that only waited for answers.
func TestSeriesInFlightAndFinalProgress(t *testing.T) {
	srv, _ := okServer(t, 300*time.Millisecond)
	m := newManager(t, srv, Limits{})
	rep := runToEnd(t, m, Scenario{
		Path: "/slow", MaxInFlight: 10,
		Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: dur(2 * time.Second)}},
	})
	var peakIn, peakQ int64
	for _, p := range rep.Series {
		peakIn = max(peakIn, p.InFlight)
		peakQ = max(peakQ, p.QueueDepth)
	}
	// 100 req/s against 300 ms answers needs about 30 in flight; the cap of
	// 10 leaves the rest waiting in the queue.
	if peakIn < 5 || peakIn > 10 || peakQ < 5 {
		t.Errorf("peak in flight %d (want 5..10), peak queue %d (want >= 5)", peakIn, peakQ)
	}
	pr := m.List()[0].Progress()
	if pr.Status != StatusCompleted || pr.OfferedRPS < 50 || pr.InFlight == 0 {
		t.Errorf("final progress %+v: want the last second with traffic", pr)
	}
}
