# P1 forwarding benchmark

Date: 2026-12-09. Method and rationale: [ADR-0002](../adr/0002-benchmark-methodology.md).

Closed-loop load, median of 3 runs of 10s after a 3s warm-up. Upstream, proxy and load generator share one machine over loopback.

## Gate: throughput with a 2ms upstream service time (c=64)

| Target | req/s | p50 (ms) | p95 (ms) | p99 (ms) | errors |
|---|---:|---:|---:|---:|---:|
| Direct upstream | 23752 | 2.535 | 3.616 | 4.308 | 0 |
| Through Chokepoint | 20690 | 2.905 | 4.288 | 5.165 | 0 |

Throughput overhead: **12.9%** (limit 15%) - PASS

## Added latency, zero-latency upstream (c=8, no gate)

| Target | p50 (ms) | p95 (ms) | p99 (ms) | req/s |
|---|---:|---:|---:|---:|
| Direct upstream | 0.214 | 0.469 | 0.788 | 32657 |
| Through Chokepoint | 0.464 | 0.955 | 1.411 | 15241 |

Added latency: p50 **+0.250 ms**, p99 **+0.623 ms**.

## Max throughput per core (proxy GOMAXPROCS=1, c=64, no gate)

| Target | req/s | p50 (ms) | p99 (ms) | errors |
|---|---:|---:|---:|---:|
| Through Chokepoint (1 core) | 14451 | 4.163 | 9.272 | 0 |

## Zero-latency throughput (c=64, no gate)

| Target | req/s | p50 (ms) | p95 (ms) | p99 (ms) | errors |
|---|---:|---:|---:|---:|---:|
| Direct upstream | 82890 | 0.411 | 2.429 | 3.621 | 0 |
| Through Chokepoint | 47957 | 1.036 | 3.195 | 4.618 | 0 |

Throughput overhead: 42.1%. With no upstream work this mostly measures the extra network hop, not proxy cost.

## Machine

- CPU: AMD Ryzen 5 7600 6-Core Processor
- Cores (logical): 12
- OS: Linux 6.18.33.2-microsoft-standard-WSL2 (x86_64)
- Runtime: container (12 CPUs visible)
- Go: go1.24.13
- GOMAXPROCS: default (all cores) for the proxy, upstream and load generator, except the per-core run where the proxy is pinned to 1

## Reproduce

```
scripts/bench-p1.sh
```
