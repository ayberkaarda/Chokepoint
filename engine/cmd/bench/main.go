// Command bench is an HTTP load driver with two modes. By default it is a
// closed-loop throughput benchmark: a fixed number of workers each send
// requests back to back for a fixed duration. With -rate it is an open-loop
// driver: requests are sent at a constant rate, round-robin over -targets,
// and the outcomes (admitted 2xx, limited 429, other) are counted; this is
// how the rate limiter accuracy across replicas is measured. With
// -reload-admin it also changes the proxy's rules through the admin API while
// the open-loop run is going (the hot reload acceptance run); the admin token,
// if any, is read from CHOKEPOINT_ADMIN_TOKEN.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/bench"
)

// watchdogGrace is how long past the run duration the process may live before
// it is terminated.
const watchdogGrace = 15 * time.Second

func main() {
	url := flag.String("url", "http://127.0.0.1:8080/", "target URL")
	conc := flag.Int("c", 64, "concurrency (closed-loop workers)")
	dur := flag.Duration("d", 10*time.Second, "run duration")
	asJSON := flag.Bool("json", false, "print the result as JSON")
	rate := flag.Float64("rate", 0, "open-loop mode: requests per second across all targets")
	targets := flag.String("targets", "", "open-loop mode: comma-separated target URLs (default -url)")
	warmup := flag.Duration("warmup", 0, "open-loop mode: leading part of -d that is not counted")
	inflight := flag.Int("max-inflight", 1024, "open-loop mode: cap on outstanding requests")
	reloadAdmin := flag.String("reload-admin", "", "open-loop mode: admin API base URL; PUT the -reload-rules documents in turn during the run")
	reloadEvery := flag.Duration("reload-every", 250*time.Millisecond, "open-loop mode: period between two rule changes")
	reloadRules := flag.String("reload-rules", "", "open-loop mode: comma-separated rule files to PUT in turn")
	probeURL := flag.String("reload-probe", "", "open-loop mode with -reload-admin: data-plane URL requested after every applied rule change")
	reloadExpect := flag.String("reload-expect", "", "comma-separated status the probe must return after each -reload-rules document, in order")
	statsRoute := flag.String("stats-route", "", "open-loop mode with -reload-admin: after the run, read this route's counts from the proxy's own stats")
	bodySize := flag.Int("body-size", 0, "closed-loop mode: POST a JSON document of about this many bytes instead of GET")
	seed := flag.Uint64("seed", 0, "open-loop mode: non-zero draws Poisson arrivals from this seed; 0 spaces them evenly")
	flag.Parse()
	if *conc < 1 || *dur <= 0 || *warmup < 0 || *warmup >= *dur {
		fmt.Fprintln(os.Stderr, "bench: -c must be >= 1, -d > 0 and 0 <= -warmup < -d")
		os.Exit(2)
	}

	time.AfterFunc(*dur+watchdogGrace, func() {
		fmt.Fprintln(os.Stderr, "bench: watchdog expired, exiting")
		os.Exit(2)
	})

	tr := &http.Transport{
		MaxIdleConns:        *conc * 2,
		MaxIdleConnsPerHost: *conc * 2,
		MaxConnsPerHost:     *conc,
		IdleConnTimeout:     30 * time.Second,
	}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	if *rate > 0 {
		list := []string{*url}
		if *targets != "" {
			list = strings.Split(*targets, ",")
		}
		tr.MaxConnsPerHost = 0 // open loop: connections follow the in-flight cap
		tr.MaxIdleConnsPerHost = *inflight
		spec := bench.RateSpec{
			Targets: list, Rate: *rate, Duration: *dur, Warmup: *warmup, MaxInFlight: *inflight, Seed: *seed,
		}
		if *reloadAdmin != "" {
			expect, err := parseCodes(*reloadExpect)
			if err != nil {
				fmt.Fprintln(os.Stderr, "bench: -reload-expect:", err)
				os.Exit(2)
			}
			probe := reloadProbe{url: *probeURL, expect: expect}
			runWithReloads(client, spec, *reloadAdmin, *reloadEvery, *reloadRules, *statsRoute, probe)
			return
		}
		r := bench.RunRate(context.Background(), client, spec)
		if *asJSON {
			_ = json.NewEncoder(os.Stdout).Encode(r)
			return
		}
		fmt.Printf("sent=%d skipped=%d admitted=%d limited=%d other=%d errors=%d admitted_rps=%.2f per_target=%v p50=%.2fms p99=%.2fms p99.9=%.2fms\n",
			r.Sent, r.Skipped, r.Admitted, r.Limited, r.Other, r.Errors, r.AdmittedRPS, r.AdmittedPerTarget, r.P50Ms, r.P99Ms, r.P999Ms)
		return
	}

	r := bench.RunBody(context.Background(), client, *url, *conc, *dur, jsonBody(*bodySize))
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(r)
		return
	}
	fmt.Printf("requests=%d errors=%d rps=%.0f p50=%.2fms p95=%.2fms p99=%.2fms\n",
		r.Requests, r.Errors, r.RPS, r.P50Ms, r.P95Ms, r.P99Ms)
}

// reloadReport is the JSON result of an open-loop run with rule changes.
type reloadReport struct {
	bench.RateResult
	bench.ReloadResult
	bench.WatchResult
	ProxyStats *bench.RouteCounts `json:"proxy_stats,omitempty"`
	StatsError string             `json:"proxy_stats_error,omitempty"`
}

// runWithReloads runs the open-loop load while a second loop PUTs rule
// documents to the admin API and a WebSocket client follows the stats stream,
// then prints one JSON report.
type reloadProbe struct {
	url    string
	expect []int
}

func parseCodes(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func runWithReloads(client *http.Client, spec bench.RateSpec, admin string, every time.Duration, files, route string, pr reloadProbe) {
	var docs [][]byte
	for _, f := range strings.Split(files, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		b, err := os.ReadFile(f) //nolint:gosec // operator-supplied benchmark input
		if err != nil {
			fmt.Fprintln(os.Stderr, "bench:", err)
			os.Exit(2)
		}
		docs = append(docs, b)
	}
	if len(docs) == 0 {
		fmt.Fprintln(os.Stderr, "bench: -reload-admin needs -reload-rules")
		os.Exit(2)
	}
	token := os.Getenv("CHOKEPOINT_ADMIN_TOKEN")
	adminClient := &http.Client{Timeout: 5 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	reloads := make(chan bench.ReloadResult, 1)
	go func() {
		reloads <- bench.RunReloads(ctx, adminClient, bench.ReloadSpec{
			Admin: admin, Token: token, Every: every, Docs: docs,
			Probe: pr.url, Expect: pr.expect, ProbeClient: &http.Client{Timeout: 5 * time.Second},
		})
	}()
	watched := make(chan bench.WatchResult, 1)
	go func() { watched <- bench.Watch(ctx, admin, token) }()

	rep := reloadReport{RateResult: bench.RunRate(context.Background(), client, spec)}
	cancel()
	rep.ReloadResult, rep.WatchResult = <-reloads, <-watched
	if route != "" {
		// Let the last requests land in the proxy's current second first.
		time.Sleep(1100 * time.Millisecond)
		window := (spec.Duration + 10*time.Second).Truncate(time.Second)
		rc, err := bench.FetchRouteStats(context.Background(), adminClient, admin, token, route, window)
		if err != nil {
			rep.StatsError = err.Error()
		} else {
			rep.ProxyStats = &rc
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(rep)
}

// jsonBody returns a JSON object of about n bytes, or nil when n <= 0.
func jsonBody(n int) []byte {
	if n <= 0 {
		return nil
	}
	const head, tail = `{"item":"widget","qty":2,"pad":"`, `"}`
	pad := max(n-len(head)-len(tail), 0)
	return []byte(head + strings.Repeat("x", pad) + tail)
}
