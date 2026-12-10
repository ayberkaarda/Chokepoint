package bench

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	var s []time.Duration
	for i := 1; i <= 100; i++ {
		s = append(s, time.Duration(i)*time.Millisecond)
	}
	cases := map[float64]time.Duration{0: 1 * time.Millisecond, 50: 50 * time.Millisecond, 95: 95 * time.Millisecond, 99: 99 * time.Millisecond, 100: 100 * time.Millisecond}
	for p, want := range cases {
		if got := Percentile(s, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Error("empty slice must give 0")
	}
}

func TestAggregate(t *testing.T) {
	w := [][]time.Duration{
		{3 * time.Millisecond, 1 * time.Millisecond},
		{2 * time.Millisecond, 4 * time.Millisecond},
	}
	r := Aggregate(w, 1, 2*time.Second)
	if r.Requests != 5 || r.Errors != 1 {
		t.Fatalf("requests/errors = %d/%d", r.Requests, r.Errors)
	}
	if r.RPS != 2 {
		t.Errorf("rps = %v, want 2", r.RPS)
	}
	if r.P50Ms != 2 || r.P99Ms != 4 {
		t.Errorf("p50/p99 = %v/%v", r.P50Ms, r.P99Ms)
	}
	if w[0][0] != 3*time.Millisecond {
		t.Error("input was modified")
	}
}

func TestAggregateEmpty(t *testing.T) {
	r := Aggregate(nil, 0, 0)
	if r.RPS != 0 || r.P99Ms != 0 {
		t.Errorf("unexpected %+v", r)
	}
}

func TestRunHungUpstreamReturnsInTime(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()

	const dur = 300 * time.Millisecond
	const grace = 2 * time.Second
	done := make(chan Result, 1)
	go func() { done <- Run(context.Background(), client, srv.URL, 4, dur) }()
	select {
	case r := <-done:
		if r.RPS != 0 {
			t.Errorf("rps = %v against a hung upstream", r.RPS)
		}
	case <-time.After(dur + grace):
		t.Fatal("Run did not return within duration + grace")
	}
}

func TestRunCountsResults(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	r := Run(context.Background(), client, srv.URL, 2, 200*time.Millisecond)
	if r.RPS <= 0 || r.Errors == 0 {
		t.Errorf("unexpected %+v", r)
	}
}

func TestRunBodyPostsJSON(t *testing.T) {
	var bad atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || string(b) != `{"a":1}` {
			bad.Add(1)
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	r := RunBody(context.Background(), client, srv.URL, 2, 100*time.Millisecond, []byte(`{"a":1}`))
	if r.Requests == 0 || r.Errors != 0 || bad.Load() != 0 {
		t.Errorf("result %+v, %d malformed requests", r, bad.Load())
	}
}
