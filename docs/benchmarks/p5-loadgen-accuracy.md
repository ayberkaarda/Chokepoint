# P5 load generator accuracy against a reference tool

Date: 2026-12-10. Design: [ADR-0006](../adr/0006-coordinated-omission.md). Script: [`scripts/bench-p5-loadgen.sh`](../../scripts/bench-p5-loadgen.sh).

## Method

The built-in open-model generator and [vegeta](https://github.com/tsenart/vegeta) v12.12.0 (built from source in a pinned `golang:1.24.13-alpine` image) send GET requests at the same constant rate for 20 s, one tool after the other, to the same demo upstream (`healthy` with a fixed 2 ms service time) on a private Docker network (Docker Desktop, 12 CPUs). The built-in generator runs inside a proxy container and targets the upstream directly through the `CHOKEPOINT_LOADGEN_TARGETS` allowlist, so both tools measure the same network path without the proxy in between. Both use a 10 s timeout and up to 2,000 requests in flight. vegeta measures latency from the moment a request is sent; the built-in generator reports both its latency from the intended send time and its service time from the actual send.

## Results

| Rate | Tool | Requests | Offered/s | Achieved/s | p50 (ms) | p90 (ms) | p99 (ms) | max (ms) |
|---:|---|---:|---:|---:|---:|---:|---:|---:|
| 500 | vegeta | 10000 | 500.0 | 500.0 | 2.519 | 2.782 | 2.933 | 4.174 |
| 500 | built-in, service time | 10000 | 500 | 500 | 2.523 | 2.785 | 2.916 | 4.393 |
| 500 | built-in, latency from intended time | | | | 3.113 | 3.703 | 3.899 | 6.119 |
| 2000 | vegeta | 40000 | 2000.0 | 1999.8 | 2.599 | 2.758 | 2.978 | 4.780 |
| 2000 | built-in, service time | 40000 | 2000 | 2000 | 2.589 | 2.785 | 2.982 | 7.807 |
| 2000 | built-in, latency from intended time | | | | 3.047 | 3.572 | 3.899 | 13.279 |
| 5000 | vegeta | 99995 | 4999.8 | 4999.2 | 2.921 | 3.214 | 3.465 | 6.346 |
| 5000 | built-in, service time | 100000 | 5000 | 5000 | 2.916 | 3.178 | 3.441 | 13.672 |
| 5000 | built-in, latency from intended time | | | | 3.310 | 3.965 | 4.260 | 14.519 |

The built-in generator sent exactly the scheduled number of requests at every rate, with 0 missed, 0 late (none left more than 10 ms after its intended time), 0 expired and 0 errors.

## Agreement

- **Rate:** both tools hold the requested rate to within 0.01% (vegeta 4,999.8/s, built-in 5,000/s at the top rate).
- **Latency, measured the same way:** the built-in service time and vegeta's latency agree within about 1% at p50, p90 and p99 at every rate (largest gap: p90 at 5,000/s, 3.178 against 3.214 ms, 1.1%). The built-in maxima are higher at 2,000 and 5,000/s (single outliers of 8 to 14 ms): the generator shares its container's CPU with the proxy process, which is idle here but still runs its own goroutines and timers.
- **Latency from the intended time** is 0.4 to 0.6 ms above service time at the median. That is the generator's own dispatch delay (the scheduler waking from its timer and handing the send to a worker), which a generator that measures from the actual send does not report. It stays well below the 10 ms `late` threshold and is small against the latencies the SLO evaluation looks for; past a breaking point the gap grows to seconds ([degrading ramp](p5-degrading-ramp.md)), which is what the correction is for.

Reproduce with `scripts/bench-p5-loadgen.sh` (`RATES`, `DURATION` and `UPSTREAM_LATENCY` override the defaults); the raw JSON of both tools is written per rate.
