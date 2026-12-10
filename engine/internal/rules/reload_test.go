package rules_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/policy"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/rules"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// reloadVariants are rule sets the test cycles through. The /hot route that
// carries the load stays in every one, but its timeouts and policies change;
// another route toggles a limiter, and /extra comes and goes.
func reloadVariants(up string) []string {
	return []string{
		fmt.Sprintf(`
upstreams: { main: { url: %q } }
routes:
  - { match: { path_prefix: /hot }, upstream: main, timeout: 5s }
  - { match: { path_prefix: /other }, upstream: main, rate_limit: { algo: token_bucket, limit: 10, window: 1s } }
  - { match: { path_prefix: /extra }, upstream: main }
`, up),
		fmt.Sprintf(`
upstreams: { main: { url: %q }, alt: { endpoints: [%q] } }
routes:
  - { match: { path_prefix: /hot }, upstream: alt, timeout: 3s, body_timeout: 2s, breaker: { error_rate: 0.5, min_requests: 100, open_for: 5s } }
  - { match: { path_prefix: /other }, upstream: main }
`, up, up),
		fmt.Sprintf(`
upstreams: { main: { url: %q } }
routes:
  - { match: { path_prefix: /hot }, upstream: main, rate_limit: { algo: token_bucket, limit: 1000000, window: 1s } }
  - { match: { path_prefix: /other, method: [GET] }, upstream: main, rate_limit: { algo: token_bucket, limit: 5, window: 1s, key: ip } }
  - { match: { path_prefix: /extra }, upstream: main, breaker: { error_rate: 0.9, min_requests: 5, open_for: 1s } }
`, up),
	}
}

// TestReloadUnderLoad swaps the rule set in a loop while clients keep
// sending requests to a route present in every version. No request may fail:
// every one is answered 200 by the upstream, none by the proxy itself.
func TestReloadUnderLoad(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	var docs []*config.Config
	for _, d := range reloadVariants(upstream.URL) {
		cfg, err := rules.Parse([]byte(d))
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, cfg)
	}

	// The stats clock is frozen during the load and advanced afterwards, so
	// every request lands in one second that is complete when read.
	frozen := time.Now()
	var clockMu sync.Mutex
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return frozen }
	st := stats.New(stats.WithClock(now))
	pol := policy.New(policy.Options{})
	stages := pol.Stages()
	p := proxy.New(nil, proxy.Options{
		Stats: st, Policies: pol,
		Stages: proxy.Stages{Limiter: stages.Limiter, Breaker: stages.Breaker},
	})
	defer p.CloseIdleConnections()
	store, err := rules.New(p, docs[0], rules.SourceFile, rules.Options{
		OnApply: func(cur *config.Config) {
			live := rules.RouteNames(cur, proxy.UnmatchedRoute)
			for _, r := range st.Routes() {
				if !live[r] {
					st.Forget(r)
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p.Handler())
	defer front.Close()

	const workers = 16
	tr := &http.Transport{MaxIdleConnsPerHost: workers}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	var sent, failed atomic.Int64
	var mu sync.Mutex
	codes := map[int]int64{}
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				method, body := http.MethodGet, io.Reader(http.NoBody)
				if (w+i)%4 == 0 {
					method, body = http.MethodPost, http.NoBody
				}
				req, _ := http.NewRequestWithContext(context.Background(), method, front.URL+"/hot/x", body)
				resp, err := client.Do(req)
				sent.Add(1)
				if err != nil {
					failed.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				mu.Lock()
				codes[resp.StatusCode]++
				mu.Unlock()
			}
		}()
	}

	// Change the rules as fast as the store takes them, but at least 300
	// times and for at least a second, so that many swaps land mid-request.
	reloads := 0
	deadline := time.Now().Add(time.Second)
	for reloads < 300 || time.Now().Before(deadline) {
		cur := store.Current()
		if _, err := store.Apply(docs[(reloads+1)%len(docs)], cur.Number, rules.SourceAPI, ""); err != nil {
			t.Fatal(err)
		}
		reloads++
		if reloads%20 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	wg.Wait()

	if failed.Load() != 0 {
		t.Errorf("%d of %d requests failed at the transport", failed.Load(), sent.Load())
	}
	if len(codes) != 1 || codes[http.StatusOK] != sent.Load() {
		t.Errorf("status codes %v over %d requests across %d reloads, want only 200", codes, sent.Load(), reloads)
	}
	if sent.Load() < 100 {
		t.Errorf("only %d requests sent", sent.Load())
	}

	// /hot kept its stats across every reload; /extra is forgotten when the
	// rules in force do not have it.
	clockMu.Lock()
	frozen = frozen.Add(time.Second)
	clockMu.Unlock()
	if got := st.Snapshot("/hot", time.Minute).Count; got != sent.Load() {
		t.Errorf("stats count for /hot = %d, want %d", got, sent.Load())
	}
	if _, err := store.Apply(docs[1], rules.Any, rules.SourceAPI, ""); err != nil {
		t.Fatal(err)
	}
	st.Record("/extra", http.StatusOK, time.Millisecond)
	if _, err := store.Apply(docs[1], rules.Any, rules.SourceAPI, ""); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(st.Routes(), "/extra") {
		t.Errorf("stats still hold a removed route: %v", st.Routes())
	}
	t.Logf("%d requests, %d reloads, final version %d", sent.Load(), reloads, store.Current().Number)
}
