# P6 tracing overhead

Date: 2026-12-10. Method: the P1 gate ([ADR-0002](../adr/0002-benchmark-methodology.md)): closed-loop GET load, 64 connections, an upstream with a 2 ms service time, proxy, upstream and load generator on one machine over loopback. Tracing design: [observability](../observability.md).

"Tracing on" means `OTEL_EXPORTER_OTLP_ENDPOINT` points at an OpenTelemetry Collector ([`deploy/bench/otel-collector-nop.yaml`](../../deploy/bench/otel-collector-nop.yaml): OTLP/HTTP in, batch, discard) and the default sampler traces **every** request: a server span and an upstream client span per request, the proxy's metrics with exemplars, all exported over OTLP. "Tracing off" is the default: no endpoint, so no span, `traceparent` or metric is created.

## Gate: interleaved comparison

Four proxies of the same build ran side by side against one upstream, plus the `main` branch before P6 as a baseline, and the load driver measured them in turn, 8 rounds of 10 s each after a 3 s warm-up per target; the table gives the median of the rounds. Interleaving spreads the machine's background load (other containers were running) evenly over the targets.

| Target | req/s (median of 8) | p50 (ms) | p99 (ms) | throughput vs direct |
|---|---:|---:|---:|---:|
| Direct upstream | 22,891 | 2.574 | 4.880 | |
| Proxy before P6 (`main`), tracing off | 19,440 | 3.032 | 6.445 | 15.1% lower |
| **Proxy with P6, tracing off** | 19,047 | 3.064 | 6.566 | **16.8% lower** |
| Proxy with P6, every request traced | 17,862 | 3.271 | 7.672 | 22.0% lower |
| Proxy with P6, 10% of requests traced (`parentbased_traceidratio`, 0.1) | 18,191 | 3.149 | 7.468 | 20.5% lower |

Per round, the P6 build with tracing off and the `main` build differ by less than the spread between rounds (a 5-round set run earlier gave P6 0.6% *faster* than `main`): with tracing off the P6 changes cost nothing measurable, as expected from the code, where the off path does no tracing work at all. All targets were above the 15% gate in this busy session, `main` included, so the absolute figure is the machine's state that afternoon, not the build: the gate is judged on the standard runs below.

Tracing every request costs about 6 points of throughput against tracing off (17,862 against 19,047 req/s, -6.2%) and adds about 0.2 ms at p50 and 1.1 ms at p99. Sampling 10% recovers only part of it: the spans of unsampled requests are not recorded, but the metric export with exemplars stays on. An earlier build that used the generic OpenTelemetry HTTP handler for the server span (wrapping body and writer, recording its own `http.server.*` metrics) cost 24.7% in the same comparison; starting the span directly brought it to 21.2% to 22.0%.

## Standard runs of `scripts/bench-p1.sh`

The full P1 script, run twice on the final build in each mode (`OTLP_ENDPOINT` set for tracing on), one mode after the other:

| Measurement | Tracing off | Every request traced |
|---|---|---|
| **Gate:** throughput vs direct, 2 ms upstream, 64 connections | **12.0%** and **10.4%**: PASS | 18.8% and 28.8% (reported; the gate applies to the default, tracing off) |
| Added latency, zero-latency upstream, 8 connections | p50 +0.243 / +0.336 ms | p50 +0.317 / +0.314 ms, p99 +1.215 / +1.019 ms |
| Throughput per core (`GOMAXPROCS=1`) | 13,817 / 12,692 req/s | 10,108 / 10,159 req/s |

The p99 added latency with tracing off was +0.181 ms in one run and +3.433 ms in the other: at 8 connections and well under a millisecond per request, the p99 of this machine is dominated by scheduling noise from the other containers. The recorded P1 result ([p1-forwarding.md](p1-forwarding.md), p99 +0.623 ms, 12.9%) stays the reference for the forwarding core.

**Reading it:** with tracing off the proxy passes the P1 gate as before. Tracing every request is affordable for a demo or a debugging session; under sustained load, sample (`OTEL_TRACES_SAMPLER=parentbased_traceidratio`, `OTEL_TRACES_SAMPLER_ARG`) or keep tracing to a subset of replicas.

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
