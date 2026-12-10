# P6 tracing overhead

Date: 2026-12-10. Method: the P1 gate ([ADR-0002](../adr/0002-benchmark-methodology.md)): closed-loop GET load, 64 connections, an upstream with a 2 ms service time; proxy, upstream and load generator share one machine over loopback. Tracing design: [observability](../observability.md).

"Tracing on" means `OTEL_EXPORTER_OTLP_ENDPOINT` points at an OpenTelemetry Collector ([`deploy/bench/otel-collector-nop.yaml`](../../deploy/bench/otel-collector-nop.yaml), which takes OTLP/HTTP in, batches it and discards it) and the default sampler traces **every** request. Each request then gets a server span and an upstream client span, and the proxy's metrics are exported with exemplars, all over OTLP. "Tracing off" is the default: there is no endpoint, so no span, `traceparent` or metric is created.

## Summary

| | Tracing off | Every request traced |
|---|---|---|
| P1 gate: throughput lower than direct | 10.4% to 12.0% on the final build: **PASS** (gate 15%) | 18.8% to 28.8% (reported, not gated) |
| Cost of tracing against tracing off | | **4 to 18 points** of throughput (interleaved sets of the final design: 3.7 and 5.2 points; standard runs: 6.8 and 18.4 points) |
| Throughput per core (`GOMAXPROCS=1`) | 12,692 to 13,817 req/s | 10,108 to 10,159 req/s: **20% to 27% lower** |
| Added latency, zero-latency upstream, 8 connections | p50 +0.24 to +0.34 ms | p50 +0.31 to +0.32 ms, p99 +1.0 to +1.2 ms |

The spread is wide because the machine was busy (other containers were running during every run), and because the traced runs differ in how much the export competes for CPU. **Size for the range, not for the best run:** tracing every request at full load costs 4 to 18 points of throughput and 20% to 27% of what one core can forward. Sampling (`OTEL_TRACES_SAMPLER=parentbased_traceidratio`, `OTEL_TRACES_SAMPLER_ARG=0.1`) recovers part of it (see below).

## Every run

Every run of this session is listed, including the runs of builds that were changed afterwards.

**Interleaved comparisons.** All targets ran side by side against one upstream, and the load driver measured them in turn: 10 s per target per round, after a 3 s warm-up per target. The table gives medians of the rounds and throughput lower than direct. Interleaving spreads the background load evenly over the targets, so this is the fairest comparison between modes. It is not an absolute figure: `main` before P6 was at 15% in the same rounds.

| Set | Rounds | `main` before P6, off | P6, off | P6, every request traced | P6, 10% traced |
|---|---:|---:|---:|---:|---:|
| 1: server span through the generic HTTP instrumentation | 5 | 15.6% | 15.1% | 24.7% | 20.1% |
| 2: server span started by the proxy (final design) | 5 | 16.0% | 17.5% | 21.2% | 17.9% |
| 3: as set 2 | 8 | 15.1% (19,440 req/s) | 16.8% (19,047) | 22.0% (17,862) | 20.5% (18,191) |

With tracing off, P6 and `main` differ by -0.5 to +1.7 points across the sets, which is within the spread between rounds of one set (a single round moves by up to 10 points on this machine). The off path does no tracing work: no tracer exists, `Handler()` is not wrapped and the span bookkeeping is skipped. Starting the server span in the proxy instead of through the generic HTTP instrumentation (sets 2 and 3) lowered the traced cost by about 3 points.

**Standard runs of `scripts/bench-p1.sh`.** These were run one mode after the other (`OTLP_ENDPOINT` set for tracing on):

| Build | Mode | Gate (lower than direct) | Added p50 / p99 (ms) | 1 core (req/s) |
|---|---|---:|---|---:|
| generic HTTP instrumentation | off | 18.1% | +0.267 / +0.896 | 11,924 |
| generic HTTP instrumentation | traced | 24.8% | +0.348 / +1.577 | 8,829 |
| generic HTTP instrumentation | off | 10.0% | +0.281 / +0.895 | 10,849 |
| generic HTTP instrumentation | traced | 24.5% | +0.335 / +1.105 | |
| final | off | **12.0%** | +0.243 / +0.181 | 13,817 |
| final | traced | 18.8% | +0.317 / +1.215 | 10,108 |
| final | off | **10.4%** | +0.336 / +3.433 | 12,692 |
| final | traced | 28.8% | +0.314 / +1.019 | 10,159 |

The off runs of the first build show the noise of this machine: the same binary measured 18.1% and then 10.0%. The p99 added latency at 8 connections is dominated by scheduling noise from the other containers (+0.181 against +3.433 ms for the same build). The recorded P1 result ([p1-forwarding.md](p1-forwarding.md): p99 +0.623 ms, 12.9%, 14,451 req/s per core, measured on a quieter machine) stays the reference for the forwarding core.

## Machine

AMD Ryzen 5 7600 (6 cores, 12 threads), Linux 6.18 (WSL2, x86_64), containers with 12 CPUs visible, Go 1.24.13, OpenTelemetry Collector contrib 0.111.0. Other containers were running on the machine during these runs.

## Reproduce

```
scripts/bench-p1.sh                                                      # tracing off
docker run -d --name otel-nop -p 127.0.0.1:4318:4318 \
  -v "$PWD/deploy/bench/otel-collector-nop.yaml:/etc/otelcol/config.yaml:ro" \
  otel/opentelemetry-collector-contrib:0.111.0 --config=/etc/otelcol/config.yaml
OTLP_ENDPOINT=http://127.0.0.1:4318 OUT=docs/benchmarks/p1-forwarding-traced.md scripts/bench-p1.sh
docker rm -f otel-nop
```

The `bench` workflow runs both weekly (jobs `p1-forwarding` and `p1-forwarding-traced`).
