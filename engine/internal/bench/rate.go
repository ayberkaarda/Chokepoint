package bench

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// RateResult is the summary of an open-loop (constant arrival rate) run.
type RateResult struct {
	Targets     []string `json:"targets"`
	Rate        float64  `json:"rate"`
	DurationSec float64  `json:"duration_sec"`
	WarmupSec   float64  `json:"warmup_sec"`
	Seed        uint64   `json:"seed"` // 0: evenly spaced arrivals
	Sent        int64    `json:"sent"`
	// Skipped counts arrivals not sent because MaxInFlight requests were
	// already outstanding (the generator could not keep the rate).
	Skipped int64 `json:"skipped"`
	// Counts after the warm-up, by outcome.
	Admitted int64 `json:"admitted"` // 2xx
	Limited  int64 `json:"limited"`  // 429
	Other    int64 `json:"other"`    // any other status
	Errors   int64 `json:"errors"`   // transport errors
	// ServerErrors counts 5xx responses (a subset of Other).
	ServerErrors int64 `json:"server_errors"`
	// Codes counts responses by status code ("0" for codes outside 100..599).
	Codes map[string]int64 `json:"codes"`
	// AdmittedRPS is Admitted divided by the measured (post warm-up) time.
	AdmittedRPS float64 `json:"admitted_rps"`
	// AdmittedPerTarget splits Admitted by target, in Targets order.
	AdmittedPerTarget []int64 `json:"admitted_per_target"`
	// AdmittedPerSecond is the admitted count in each measured second.
	AdmittedPerSecond []int64 `json:"admitted_per_second"`
	// Latency percentiles of every counted response (any status), measured
	// from the request's scheduled send time to the end of its body, so a
	// stalled generator cannot hide queueing (coordinated omission).
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	P99Ms  float64 `json:"p99_ms"`
	P999Ms float64 `json:"p999_ms"`
	MaxMs  float64 `json:"max_ms"`
}

// RateSpec describes an open-loop run.
type RateSpec struct {
	Targets []string
	// Rate is the mean number of requests per second across all targets.
	Rate     float64
	Duration time.Duration
	// Warmup is the leading part of Duration whose requests are not counted.
	Warmup time.Duration
	// MaxInFlight caps outstanding requests (at least 1).
	MaxInFlight int
	// Seed, when non-zero, draws exponential gaps between arrivals (a Poisson
	// process with the same mean rate) from a generator seeded with it;
	// zero spaces arrivals evenly.
	Seed uint64
}

// RunRate sends requests at spec.Rate (open model: send times do not depend
// on responses), spread round-robin over the targets. Outcomes are attributed
// to the second in which the request was scheduled. Arrivals that find
// MaxInFlight requests outstanding are counted as skipped.
func RunRate(parent context.Context, client *http.Client, spec RateSpec) RateResult {
	targets, rate, dur, warmup := spec.Targets, spec.Rate, spec.Duration, spec.Warmup
	res := RateResult{
		Targets: targets, Rate: rate, DurationSec: dur.Seconds(), WarmupSec: warmup.Seconds(),
		Seed: spec.Seed, AdmittedPerTarget: make([]int64, len(targets)),
	}
	if rate <= 0 || len(targets) == 0 || dur <= warmup {
		return res
	}
	maxInFlight := max(spec.MaxInFlight, 1)
	measured := dur - warmup
	seconds := int((measured + time.Second - 1) / time.Second)
	perSecond := make([]atomic.Int64, seconds)
	perTarget := make([]atomic.Int64, len(targets))
	var admitted, limited, other, errs, sent, skipped atomic.Int64
	var codes [600]atomic.Int64
	var latMu sync.Mutex
	lats := make([]time.Duration, 0, int(rate*measured.Seconds())+16)

	ctx, cancel := context.WithTimeout(parent, dur+5*time.Second)
	defer cancel()
	sem := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	interval := time.Duration(float64(time.Second) / rate)
	var rng *rand.Rand
	if spec.Seed != 0 {
		rng = rand.New(rand.NewPCG(spec.Seed, spec.Seed^0x9e3779b97f4a7c15))
	}
	start := time.Now()
	var at time.Duration
	for i := 0; ; i++ {
		switch {
		case i == 0:
		case rng != nil:
			at += time.Duration(rng.ExpFloat64() * float64(interval))
		default:
			at = time.Duration(i) * interval
		}
		if at >= dur {
			break
		}
		if d := time.Until(start.Add(at)); d > 0 {
			time.Sleep(d)
		}
		select {
		case sem <- struct{}{}:
		default:
			skipped.Add(1)
			continue
		}
		sent.Add(1)
		wg.Add(1)
		go func(i int, at time.Duration) {
			defer wg.Done()
			defer func() { <-sem }()
			ti := i % len(targets)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, targets[ti], http.NoBody)
			if err != nil {
				errs.Add(1)
				return
			}
			resp, err := client.Do(req)
			count := at >= warmup
			if err != nil {
				if count {
					errs.Add(1)
				}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if !count {
				return
			}
			lat := time.Since(start.Add(at))
			latMu.Lock()
			lats = append(lats, lat)
			latMu.Unlock()
			if resp.StatusCode >= 100 && resp.StatusCode < len(codes) {
				codes[resp.StatusCode].Add(1)
			} else {
				codes[0].Add(1)
			}
			switch {
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				admitted.Add(1)
				perTarget[ti].Add(1)
				if s := int((at - warmup) / time.Second); s < seconds {
					perSecond[s].Add(1)
				}
			case resp.StatusCode == http.StatusTooManyRequests:
				limited.Add(1)
			default:
				other.Add(1)
			}
		}(i, at)
	}
	wg.Wait()

	res.Sent, res.Skipped = sent.Load(), skipped.Load()
	res.Admitted, res.Limited, res.Other, res.Errors = admitted.Load(), limited.Load(), other.Load(), errs.Load()
	res.AdmittedRPS = float64(res.Admitted) / measured.Seconds()
	res.Codes = map[string]int64{}
	for code := range codes {
		if n := codes[code].Load(); n > 0 {
			res.Codes[strconv.Itoa(code)] = n
			if code >= 500 {
				res.ServerErrors += n
			}
		}
	}
	for i := range perTarget {
		res.AdmittedPerTarget[i] = perTarget[i].Load()
	}
	res.AdmittedPerSecond = make([]int64, seconds)
	for i := range perSecond {
		res.AdmittedPerSecond[i] = perSecond[i].Load()
	}
	slices.Sort(lats)
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	res.P50Ms, res.P95Ms = ms(Percentile(lats, 50)), ms(Percentile(lats, 95))
	res.P99Ms, res.P999Ms = ms(Percentile(lats, 99)), ms(Percentile(lats, 99.9))
	if len(lats) > 0 {
		res.MaxMs = ms(lats[len(lats)-1])
	}
	return res
}
