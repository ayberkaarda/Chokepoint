// Command bench is an HTTP load driver with two modes. By default it is a
// closed-loop throughput benchmark: a fixed number of workers each send
// requests back to back for a fixed duration. With -rate it is an open-loop
// driver: requests are sent at a constant rate, round-robin over -targets,
// and the outcomes (admitted 2xx, limited 429, other) are counted; this is
// how the rate limiter accuracy across replicas is measured.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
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
		r := bench.RunRate(context.Background(), client, bench.RateSpec{
			Targets: list, Rate: *rate, Duration: *dur, Warmup: *warmup, MaxInFlight: *inflight, Seed: *seed,
		})
		if *asJSON {
			_ = json.NewEncoder(os.Stdout).Encode(r)
			return
		}
		fmt.Printf("sent=%d skipped=%d admitted=%d limited=%d other=%d errors=%d admitted_rps=%.2f per_target=%v\n",
			r.Sent, r.Skipped, r.Admitted, r.Limited, r.Other, r.Errors, r.AdmittedRPS, r.AdmittedPerTarget)
		return
	}

	r := bench.Run(context.Background(), client, *url, *conc, *dur)
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(r)
		return
	}
	fmt.Printf("requests=%d errors=%d rps=%.0f p50=%.2fms p95=%.2fms p99=%.2fms\n",
		r.Requests, r.Errors, r.RPS, r.P50Ms, r.P95Ms, r.P99Ms)
}
