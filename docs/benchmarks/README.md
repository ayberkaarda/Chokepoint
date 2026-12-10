# Benchmarks

Every result here was recorded with a script in [`scripts/`](../../scripts) on one development machine: AMD Ryzen 5 7600 (6 cores, 12 threads), Linux 6.18 (WSL2, x86_64), containers with 12 CPUs visible, Go 1.24.13. The load generator, the proxy and the upstreams share that machine, so the numbers compare configurations (direct against proxied, a feature off against on); they are not capacity claims for other hardware. Why the overhead gate uses an upstream with a real service time: [ADR-0002](../adr/0002-benchmark-methodology.md).

Each script rewrites its result file and exits non-zero when its gate fails. The [`bench` workflow](../../.github/workflows/bench.yml) runs P1 (with and without tracing), P2, P3 and the P5 ramp on demand and weekly and uploads the files it wrote; benchmarks never gate a pull request.

| Result | Phase | What it measures | Headline | Gate | Reproduce |
|---|---|---|---|---|---|
| [p1-forwarding.md](p1-forwarding.md) | P1 | Proxy overhead: added latency, throughput against direct calls, throughput per core | p50 +0.250 ms, p99 +0.623 ms; 12.9% lower throughput with a 2 ms upstream; 14,451 req/s on one core | throughput within 15% of direct: PASS | `scripts/bench-p1.sh` |
| [p6-tracing-overhead.md](p6-tracing-overhead.md) | P6 | The P1 gate with tracing off and with every request traced and exported | tracing off: no measurable cost, gate 12.0% / 10.4%; every request traced: 4 to 18 points more overhead (18.8% to 28.8%), 20% to 27% less per core, p99 +1.0 to +1.2 ms | tracing off: within 15% of direct | `OTLP_ENDPOINT=… scripts/bench-p1.sh` |
| [p2-limiter-accuracy.md](p2-limiter-accuracy.md) | P2 | Two replicas sharing a 100 req/s sliding-window limit in Redis under 400 req/s | 100.00 req/s (even arrivals), 99.97 req/s (Poisson) | within ±5%: PASS | `scripts/bench-p2-limiter.sh` |
| [p3-hot-reload.md](p3-hot-reload.md) | P3 | Rule changes through the admin API under 2000 req/s | 0 5xx of 80,000 with 159 changes, and with 1999 changes | zero 5xx: PASS | `scripts/bench-p3-reload.sh` |
| [p4-capture-overhead.md](p4-capture-overhead.md) | P4 | The P1 gate with every request captured, in memory and with SQLite | 12.8% (memory), 12.5% (SQLite), 12.1% with capture off | within 15% of direct: PASS | `scripts/bench-p4-capture.sh` |
| [p5-loadgen-accuracy.md](p5-loadgen-accuracy.md) | P5 | The built-in load generator against vegeta v12.12.0 at 500, 2000 and 5000 req/s | rate within 0.01%; service-time p50/p90/p99 within about 1% | reported | `scripts/bench-p5-loadgen.sh` |
| [p5-degrading-ramp.md](p5-degrading-ramp.md) | P5, M3 | A 50 to 800 req/s ramp against the degrading upstream | p99 crosses 250 ms at 378 req/s offered; knee 378 req/s; 341 req/s sustained within the SLO | the report shows the crossing: PASS | `scripts/demo-p5.sh --compose` |
| [m7-hedging.md](m7-hedging.md) ([chart](m7-hedging.svg)) | M7 | Hedging against a 2% / 300 ms tail; budgeted retries against a failing upstream | p99 301 → 23 ms for +5.0% load; +2.9% load on a dead upstream instead of +200% | retries within the budget: PASS | `scripts/bench-m7.sh` |

The publish list of the project plan maps onto these files: proxy overhead (p50/p99 added latency) and max req/s per core in [P1](p1-forwarding.md), limiter accuracy across replicas in [P2](p2-limiter-accuracy.md), load generator accuracy against a reference tool in [P5](p5-loadgen-accuracy.md), plus the hedging tail improvement ([M7](m7-hedging.md)), capture overhead ([P4](p4-capture-overhead.md)) and tracing overhead ([P6](p6-tracing-overhead.md)).
