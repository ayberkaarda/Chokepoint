# P5 acceptance: a load ramp against the degrading upstream

Date: 2026-12-10. Design: [ADR-0006](../adr/0006-coordinated-omission.md). Script: [`scripts/demo-p5.sh --compose`](../../scripts/demo-p5.sh).

**Acceptance: against `degrading` the report shows where p99 crosses the SLO - PASS.** p99 latency crossed 250 ms at second 17 of the ramp, at **378 req/s offered**; the last second within the SLO was at 359 req/s. The run was repeated after the review fixes of P5 (requests are never retried by the client, missed sends count as errors, answers per second count HTTP answers only); the crossing is the same second and rate in both runs.

## Setup

A throwaway Compose project with only `redis`, `upstream-degrading` and `proxy` (Docker Desktop, 12 CPUs), removed afterwards. The degrading upstream answers in 10 ms × (1 + (in flight / 8)²) (`UPSTREAM_KNEE=8` in Compose), so by Little's law it has no steady state above 8 / (2 × 10 ms) = 400 req/s: past that rate requests pile up and latency runs away. `/reports` routes to it with no rate limit. The run was started through the admin API:

```json
{
  "name": "degrading ramp 50->800 rps",
  "path": "/reports",
  "timeout": "5s",
  "stages": [{"model": "open", "rate": 50, "to_rate": 800, "duration": "40s"}],
  "slo": {"percentile": 99, "latency_ms": 250}
}
```

The generator runs inside the proxy and sends to its own data-plane listener, so every request goes through the full chain to the upstream. Latency is measured from each request's intended send time; service time from the moment it was actually sent.

## Series (excerpt)

| t (s) | offered | achieved/s | late | expired | error % | p50 (ms) | p99 (ms) | service p99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 59 | 59 | 0 | 0 | 0.0 | 12.2 | 14.0 | 13.0 |
| 5 | 153 | 152 | 0 | 0 | 0.0 | 11.9 | 12.7 | 11.8 |
| 10 | 247 | 247 | 0 | 0 | 0.0 | 14.0 | 15.1 | 14.0 |
| 13 | 303 | 303 | 0 | 0 | 0.0 | 15.6 | 16.4 | 15.6 |
| 14 | 322 | 321 | 0 | 0 | 0.0 | 15.6 | 18.1 | 17.0 |
| 15 | 341 | 339 | 0 | 0 | 0.0 | 17.0 | 19.1 | 19.1 |
| 16 | 359 | 359 | 0 | 0 | 0.0 | 19.1 | 21.8 | 21.2 |
| **17** | **378** | **344** | 0 | 0 | 0.0 | 24.4 | **262.1** | 262.1 |
| 18 | 397 | 93 | 0 | 0 | 49.6 | 4899 | 5002 | 5001 |
| 19 | 416 | 52 | 0 | 0 | 100.0 | 5004 | 5004 | 5004 |
| 20 | 434 | 35 | 117 | 0 | 100.0 | 5033 | 7583 | 5001 |
| 22 | 472 | 24 | 472 | 0 | 100.0 | 7852 | 8993 | 5003 |
| 24 | 509 | 0 | 415 | 94 | 100.0 | 10001 | 10001 | 5002 |
| 26 | 547 | 0 | 27 | 520 | 100.0 | 5033 | 10001 | 5001 |
| 39 | 791 | 0 | 415 | 376 | 100.0 | 10001 | 10001 | 5001 |

Run summary: 17,000 intended sends, 9,748 sent, 0 missed, 4,681 late, 7,252 expired (waited longer than the 5 s timeout for one of the 1,000 in-flight slots and were recorded as timeouts without being sent), 4,137 answered `200`, error rate 75.7%, 103.4 answers per second over the run.

SLO result as reported:

```json
{"percentile": 99, "latency_ms": 250, "sustain_s": 2, "crossed": true, "second": 17,
 "stage": 0, "step": 0, "offered_rps": 378, "value_ms": 262.144, "last_ok_offered_rps": 359,
 "stages": [{"stage": 0, "step": 0, "value_ms": 10002.382, "pass": false}]}
```

## Reading it

- Up to about 360 req/s the upstream keeps up: p99 creeps from 13 ms to 22 ms as concurrency grows, and achieved equals offered.
- At 378 req/s (second 17) the queue in the upstream starts to feed on itself: p99 jumps to 262 ms while the median is still 24 ms. One second later every request takes the full 5 s timeout. The theoretical limit is 400 req/s; the crossing comes just before it because near the limit small bursts are enough to start the runaway.
- After the collapse the generator itself is saturated: all 1,000 in-flight slots wait on timeouts, so sends start late (`late`) and, once a send has waited longer than the timeout, it is recorded as a timeout without being sent (`expired`). Latency from the intended time then reaches about 10 s (5 s waiting for a slot plus 5 s waiting for the answer) while service time stays at the 5 s timeout: this is the queueing a generator that measured from the actual send would not show.
- From second 24 on, no request is answered within the timeout: the upstream holds about 1,000 requests at its 10 s latency cap.
- The demo script asserts both the crossing (within 200 to 600 req/s offered) and the coordinated-omission effect: latency p99 must exceed service-time p99 by at least 100 ms in some second (here by up to 5,000 ms).

## Breaking point (M3)

Design: [ADR-0007](../adr/0007-breaking-point-detection.md). The same ramp was run again with breaking-point detection (2026-12-10, same setup); the SLO crossing came at the same second and rate (second 17, 378 req/s offered, last second within the SLO at 359 req/s). The report's `breaking_point`:

```json
{"method": "goodput-ratio", "detected": true, "confidence": "high", "points": 40,
 "threshold": 0.9, "smoothing_s": 3, "confirm_s": 5, "lag_s": 0, "peak_goodput_rps": 339.3,
 "knee": {"second": 17, "offered_rps": 378, "goodput_rps": 249, "ratio": 0.659,
          "last_ok_offered_rps": 359, "baseline_s": 17},
 "sustainable": {"percentile": 99, "latency_ms": 250, "sustain_s": 2, "found": true,
                 "max_rps": 341, "from_s": 15, "to_s": 16, "value_ms": 22.282}}
```

| t (s) | offered | goodput/s | p99 (ms) | smoothed goodput / offered |
|---:|---:|---:|---:|---:|
| 14 | 322 | 321 | 17.9 | 1.00 |
| 15 | 341 | 340 | 19.1 | 1.00 |
| 16 | 359 | 357 | 22.3 | 0.94 |
| **17** | **378** | **310** | 864.0 | **0.66** |
| 18 | 397 | 80 | 5010 | 0.37 |
| 19 | 416 | 52 | 5002 | 0.13 |

- **Knee at 378 req/s offered** (second 17, high confidence): goodput kept up for 17 seconds up to 359 req/s, then the 3-second smoothed goodput fell to 66 % of the offered rate and never came back (median ratio after the knee 0.00). The upstream's theoretical limit is 400 req/s.
- **Max sustainable rate with p99 within 250 ms: 341 req/s**, held over seconds 15 and 16 (worst p99 22 ms). On a linear ramp of about 19 req/s per second this is one step below the last second within the SLO (359 req/s).
- **Peak goodput 339 req/s** (smoothed): the most the upstream delivered in any 3-second window.
- The knee and the SLO crossing agree here because the degrading upstream fails by latency first; on a rate-limited route goodput plateaus at the limit while latency stays low, and only the knee shows it (covered by a unit test against a target that answers `429` above 100 req/s).
- The recorded report is kept as a test fixture (`engine/internal/loadgen/testdata/degrading-ramp.json`); a unit test recomputes the breaking point from its series and checks it against the report's own. `scripts/demo-p5.sh` asserts a detected knee with high or medium confidence between 250 and 500 req/s offered and a sustainable rate between 200 and 450 req/s, not above the knee.

The CI smoke job runs the same script with a shorter ramp (100 to 700 req/s over 15 s) and asserts that a crossing is reported; locally that run crossed at second 7, 400 req/s offered (360 req/s the last second within the SLO), and the whole script, including starting the containers, took 52 s.

## Comparing two runs (M4)

The demo script then waits 12 s for the upstream to drain, runs the same ramp a second time and compares the two runs through `GET /loadgen/compare` and `GET /loadgen/compare.html` ([API](../api.md#get-loadgencomparea-idbid)). On an unchanged stack the comparison is a reproducibility check: in the run of 2026-12-10 both knees were at 378 req/s offered (delta 0 %) and overall p99 was 10,004 ms and 10,002 ms (both runs end at the timeout). The script asserts that the knee moves by at most 20 % and that the HTML report is served as `text/html` with a `default-src 'none'` policy, has its three charts and no script.
