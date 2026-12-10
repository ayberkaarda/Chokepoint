package policy

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// The limiter, breaker and fault stages count their decisions in the stats
// engine (stages in /stats and /ws), and BreakerState reports the breaker.
func TestStageDecisionsReachStats(t *testing.T) {
	up := newUpstream(t)
	up.status.Store(http.StatusInternalServerError)
	cfg := &config.Config{Routes: []config.Route{
		route("/limited", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 1, Window: time.Minute}, nil),
		route("/broken", up.URL, nil, &config.Breaker{ErrorRate: 0.5, MinRequests: 2, OpenFor: time.Minute}),
		{Match: config.Match{PathPrefix: "/faulty"}, Upstream: up.URL, Faults: []config.Fault{
			{Type: config.FaultDelay, Ms: 1, Probability: 1},
			{Type: config.FaultStatus, Code: 503, Probability: 1},
		}},
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	statClock := &clock{t: time.Now().Truncate(time.Second)}
	st := stats.New(stats.WithClock(statClock.Now))
	pol := New(Options{Clock: clk.Now})
	p := proxy.New(cfg, proxy.Options{Stages: pol.Stages(), Policies: pol, Stats: st})
	t.Cleanup(p.CloseIdleConnections)
	get := func(path string) int {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	if get("/limited") != http.StatusInternalServerError || get("/limited") != http.StatusTooManyRequests {
		t.Fatal("limiter did not refuse the second request")
	}
	if state, _, ok := pol.BreakerState("/broken"); !ok || state != "closed" {
		t.Fatalf("breaker state %q %v, want closed", state, ok)
	}
	for range 3 {
		get("/broken") // two failures open it, the third is shed
	}
	if code := get("/broken"); code != http.StatusServiceUnavailable {
		t.Fatalf("open breaker answered %d", code)
	}
	state, retryIn, ok := pol.BreakerState("/broken")
	if !ok || state != "open" || retryIn <= 0 || retryIn > time.Minute {
		t.Errorf("breaker state %q retry in %s, want open within a minute", state, retryIn)
	}
	if _, _, ok := pol.BreakerState("/limited"); ok {
		t.Error("a route without a breaker reports one")
	}
	if get("/faulty") != http.StatusServiceUnavailable {
		t.Fatal("status fault did not answer")
	}

	statClock.Advance(time.Second)
	lim := st.Snapshot("/limited", time.Minute).Stages
	br := st.Snapshot("/broken", time.Minute).Stages
	fa := st.Snapshot("/faulty", time.Minute).Stages
	if lim.Limited != 1 || br.Shed != 2 || fa.Faults.Delay != 1 || fa.Faults.Status != 1 || fa.Faults.Drop != 0 {
		t.Errorf("stages: limited %+v, broken %+v, faulty %+v", lim, br, fa)
	}
}
