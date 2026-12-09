// Package bench holds the aggregation helpers of the closed-loop benchmark.
package bench

import (
	"math"
	"sort"
	"time"
)

// Result is the summary of one benchmark run.
type Result struct {
	Requests    int     `json:"requests"`
	Errors      int     `json:"errors"`
	DurationSec float64 `json:"duration_sec"`
	RPS         float64 `json:"rps"`
	P50Ms       float64 `json:"p50_ms"`
	P95Ms       float64 `json:"p95_ms"`
	P99Ms       float64 `json:"p99_ms"`
}

// Percentile returns the nearest-rank percentile p (0-100) of sorted.
// sorted must be in ascending order. It returns 0 for an empty slice.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// Aggregate merges per-worker latency slices (successful requests only) and
// the error count into a Result. The inputs are not modified.
func Aggregate(perWorker [][]time.Duration, errs int, elapsed time.Duration) Result {
	var all []time.Duration
	for _, w := range perWorker {
		all = append(all, w...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	r := Result{
		Requests:    len(all) + errs,
		Errors:      errs,
		DurationSec: elapsed.Seconds(),
		P50Ms:       ms(Percentile(all, 50)),
		P95Ms:       ms(Percentile(all, 95)),
		P99Ms:       ms(Percentile(all, 99)),
	}
	if elapsed > 0 {
		r.RPS = float64(len(all)) / elapsed.Seconds()
	}
	return r
}
