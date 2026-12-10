package policy

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// TestRetriedRequestCountsOnceInLimiterAndBreaker: every first attempt
// fails and every retry succeeds. The limiter admits each client request
// once, and the breaker sees only the final (successful) outcome, so it
// stays closed although half the upstream attempts failed.
func TestRetriedRequestCountsOnceInLimiterAndBreaker(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1)%2 == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer up.Close()
	rt := route("/r", up.URL, &config.RateLimit{Algo: config.AlgoTokenBucket, Limit: 10, Window: time.Minute},
		&config.Breaker{ErrorRate: 0.4, MinRequests: 4, OpenFor: time.Minute})
	rt.Retry = &config.Retry{Attempts: 2, BudgetRatio: 1, MinPerSecond: 100, On: []string{"503"}, Backoff: time.Millisecond}
	f := newFixture(t, &config.Config{Routes: []config.Route{rt}}, Options{})
	for i := range 10 {
		rec := f.get("/r")
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: %d (the breaker or limiter counted retries)", i, rec.Code)
		}
		if got := rec.Header().Get(HeaderRemaining); got != strconv.Itoa(9-i) {
			t.Errorf("request %d: remaining %s, want %d", i, got, 9-i)
		}
	}
	if hits.Load() != 20 {
		t.Errorf("upstream attempts = %d, want 20", hits.Load())
	}
	if rec := f.get("/r"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("11th request: %d, want 429 (limit 10)", rec.Code)
	}
	if st := stateOf(t, f.proxy, "/r"); st.Breaker().State().String() != "closed" {
		t.Errorf("breaker %s, want closed", st.Breaker().State())
	}
}
