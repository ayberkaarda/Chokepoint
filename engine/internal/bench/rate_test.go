package bench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunRateCountsOutcomes(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	r := RunRate(context.Background(), client, RateSpec{
		Targets: []string{srv.URL + "/a", srv.URL + "/b"}, Rate: 200,
		Duration: 1500 * time.Millisecond, Warmup: 500 * time.Millisecond, MaxInFlight: 64,
	})
	if r.Sent != 300 || r.Skipped != 0 {
		t.Fatalf("sent %d skipped %d, want 300 and 0", r.Sent, r.Skipped)
	}
	if got := r.Admitted + r.Limited; got != 200 {
		t.Fatalf("counted %d after warm-up, want 200 (%+v)", got, r)
	}
	if r.Admitted < 90 || r.Admitted > 110 {
		t.Errorf("admitted %d, want about 100", r.Admitted)
	}
	if r.AdmittedPerTarget[0]+r.AdmittedPerTarget[1] != r.Admitted {
		t.Errorf("per target %v does not add up to %d", r.AdmittedPerTarget, r.Admitted)
	}
	var sum int64
	for _, v := range r.AdmittedPerSecond {
		sum += v
	}
	if sum != r.Admitted || len(r.AdmittedPerSecond) != 1 {
		t.Errorf("per second %v vs admitted %d", r.AdmittedPerSecond, r.Admitted)
	}
	if r.AdmittedRPS != float64(r.Admitted) {
		t.Errorf("rps %v over a 1s measured window, want %d", r.AdmittedRPS, r.Admitted)
	}
	if r.Codes["200"] != r.Admitted || r.Codes["429"] != r.Limited || r.ServerErrors != 0 {
		t.Errorf("codes %v, server errors %d", r.Codes, r.ServerErrors)
	}
}

func TestRunRateSkipsBeyondInFlight(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	go func() { time.Sleep(400 * time.Millisecond); close(release) }()
	r := RunRate(context.Background(), client, RateSpec{
		Targets: []string{srv.URL}, Rate: 100, Duration: 300 * time.Millisecond, MaxInFlight: 2,
	})
	if r.Sent != 2 || r.Skipped != 28 {
		t.Fatalf("sent %d skipped %d, want 2 and 28", r.Sent, r.Skipped)
	}
}

func TestRunRatePoissonArrivals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	r := RunRate(context.Background(), client, RateSpec{
		Targets: []string{srv.URL}, Rate: 500, Duration: time.Second, MaxInFlight: 256, Seed: 42,
	})
	// Poisson with mean 500: well within 400..600 for this seed.
	if r.Sent < 400 || r.Sent > 600 || r.Sent == 500 {
		t.Fatalf("sent %d, want a Poisson count near (not exactly) 500", r.Sent)
	}
	if r.Seed != 42 {
		t.Errorf("seed = %d", r.Seed)
	}
}
