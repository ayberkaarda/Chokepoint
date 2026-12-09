# Status

| Item | State |
|---|---|
| Current phase | P1, forwarding core: complete (pull request pending) |
| Branch | `feat/p1-forwarding-core` |
| Open pull request | P1 forwarding core, pending |
| Last CI result | Pending |
| Next step | Merge P1 when CI is green, then start P2: limiters and breaker (local token bucket, Redis Lua sliding-window counter, circuit breaker with half-open probes, property tests, two-replica limit accuracy within ±5%). |

## Done

- **P0, skeleton:** Go module with `cmd/chokepoint` and `cmd/upstream` (`healthy`, `slow`, `flaky`, `degrading` modes), structured JSON logs and optional OTLP export; Next.js dashboard placeholder; Compose stack with Redis, four demo upstreams, OpenTelemetry Collector, Prometheus, Tempo and Grafana; CI with `engine`, `web`, `images` and `smoke` jobs; README (English and Turkish), architecture, ADR-0001.
- **P1, forwarding core:** middleware chain (observe, route match, limiter / breaker / faults / capture slots, forward); segment-bounded longest-prefix routing with optional methods; round-robin upstream endpoints over a pooled keep-alive transport; per-route upstream inactivity timeout (`504`) and request body idle timeout (`408`); dot-segment paths refused with `400`; hop-by-hop header hygiene and `X-Forwarded-*`; streamed responses and trailers; WebSocket passthrough; graceful drain of requests and tunnels on shutdown; `goleak` checks. Benchmark: 12.9% throughput overhead against a 2 ms upstream (gate 15%, pass), added latency p50 +0.250 ms and p99 +0.623 ms ([results](benchmarks/p1-forwarding.md), [ADR-0002](adr/0002-benchmark-methodology.md)); separate manual and weekly `bench` workflow.

## Not enforced yet

`rate_limit` and `breaker` (P2) and `faults` (P5) are parsed and validated but pass requests through unchanged; capture (P4) and load runs (P5) do not exist yet.
