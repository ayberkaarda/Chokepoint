// Command bench is a closed-loop HTTP throughput benchmark: a fixed number of
// workers each send requests back to back for a fixed duration.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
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
	flag.Parse()
	if *conc < 1 || *dur <= 0 {
		fmt.Fprintln(os.Stderr, "bench: -c must be >= 1 and -d > 0")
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

	r := bench.Run(context.Background(), client, *url, *conc, *dur)
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(r)
		return
	}
	fmt.Printf("requests=%d errors=%d rps=%.0f p50=%.2fms p95=%.2fms p99=%.2fms\n",
		r.Requests, r.Errors, r.RPS, r.P50Ms, r.P95Ms, r.P99Ms)
}
