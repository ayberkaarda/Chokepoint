package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

func TestPoolRoundRobin(t *testing.T) {
	var eps []*url.URL
	for _, h := range []string{"a:1", "b:1", "c:1"} {
		eps = append(eps, &url.URL{Scheme: "http", Host: h})
	}
	p := NewPool("x", eps)
	var got []string
	for i := 0; i < 6; i++ {
		got = append(got, p.Next().Host)
	}
	want := []string{"a:1", "b:1", "c:1", "a:1", "b:1", "c:1"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sequence = %v, want %v", got, want)
		}
	}
	if NewPool("empty", nil).Next() != nil {
		t.Error("empty pool returned an endpoint")
	}
}

func TestPoolRoundRobinConcurrent(t *testing.T) {
	eps := []*url.URL{{Host: "a"}, {Host: "b"}, {Host: "c"}, {Host: "d"}}
	p := NewPool("x", eps)
	var mu sync.Mutex
	counts := map[string]int{}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := map[string]int{}
			for i := 0; i < 1000; i++ {
				local[p.Next().Host]++
			}
			mu.Lock()
			for k, v := range local {
				counts[k] += v
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, e := range eps {
		if counts[e.Host] != 2000 {
			t.Errorf("counts = %v, want 2000 each", counts)
			break
		}
	}
}

func TestProxySpreadsOverEndpoints(t *testing.T) {
	hits := make([]int, 3)
	var mu sync.Mutex
	var urls []string
	for i := range hits {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			hits[i]++
			mu.Unlock()
		}))
		t.Cleanup(srv.Close)
		urls = append(urls, srv.URL)
	}
	cfg := &config.Config{
		Upstreams: map[string]config.Upstream{"svc": {Endpoints: urls}},
		Routes:    []config.Route{{Match: config.Match{PathPrefix: "/"}, Upstream: "svc"}},
	}
	p := New(cfg, Options{})
	t.Cleanup(p.CloseIdleConnections)
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	client := front.Client()
	t.Cleanup(client.CloseIdleConnections)
	for i := 0; i < 9; i++ {
		resp, err := client.Get(front.URL + "/x")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	for i, n := range hits {
		if n != 3 {
			t.Errorf("endpoint %d got %d requests, want 3 (hits %v)", i, n, hits)
		}
	}
}
