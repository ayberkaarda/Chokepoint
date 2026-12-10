# Status

| Item | State |
|---|---|
| Current phase | P2, limiters and breaker: complete (pull request pending) |
| Branch | `feat/p2-limiters-breaker` |
| Open pull request | P2 limiters and breaker, pending |
| Last CI result | P1 (#2) merged with CI green; P2 pending |
| Next step | Merge P2 when CI is green, then start P3: stats and admin (per-route stats engine, admin REST and WebSocket, versioned rules with hot reload; accept: a rule change under 2k rps load causes zero 5xx from the proxy itself). |

## Done

- **P0, skeleton:** Go module with `cmd/chokepoint` and `cmd/upstream` (`healthy`, `slow`, `flaky`, `degrading` modes), structured JSON logs and optional OTLP export; Next.js dashboard placeholder; Compose stack with Redis, four demo upstreams, OpenTelemetry Collector, Prometheus, Tempo and Grafana; CI with `engine`, `web`, `images` and `smoke` jobs; README (English and Turkish), architecture, ADR-0001.
- **P1, forwarding core:** middleware chain (observe, route match, limiter / breaker / faults / capture slots, forward); segment-bounded longest-prefix routing with optional methods; round-robin upstream endpoints over a pooled keep-alive transport; per-route upstream inactivity timeout (`504`) and request body idle timeout (`408`); dot-segment paths refused with `400`; hop-by-hop header hygiene and `X-Forwarded-*`; streamed responses and trailers; WebSocket passthrough; graceful drain of requests and tunnels on shutdown; `goleak` checks. Benchmark: 12.9% throughput overhead against a 2 ms upstream (gate 15%, pass), added latency p50 +0.250 ms and p99 +0.623 ms ([results](benchmarks/p1-forwarding.md), [ADR-0002](adr/0002-benchmark-methodology.md)); separate manual and weekly `bench` workflow.

- **P2, limiters and breaker:** lock-free local token bucket (GCRA form, bounded per-key buckets); Redis weighted sliding-window counter in one Lua round trip on the Redis clock, falling back to a per-replica token bucket (never unlimited) on error, timeout or pool exhaustion, with a one-second back-off, metric and rate-limited log; keys normalised to a bounded digest, IPv6 keyed per /64, local keys in sharded LRUs ([ADR-0003](adr/0003-sliding-window-rate-limit.md)); circuit breaker with rolling buckets, a half-open probe quota and an ignore outcome (client-abandoned requests and the proxy's own refusals free their slot without counting), outcomes settled when the status is known; limiter (`429` + `Retry-After`, `X-RateLimit-*`) and breaker (`503` + `Retry-After`, upstream not contacted) stages built per route with the routing table, carried over on reload when a route is unchanged; metrics `chokepoint_ratelimit_rejected_total`, `chokepoint_ratelimit_backend_errors_total`, `chokepoint_breaker_state`; property tests against a real Redis (CI runs a Redis service); Redis auth/TLS/pool settings; the load driver ships in a separate `bench` image target. An independent review's 18 findings were fixed with regression tests. Acceptance: two replicas sharing a 100 rps limit admitted 100.00 req/s (even arrivals) and 99.97 req/s (Poisson) under 400 req/s ([results](benchmarks/p2-limiter-accuracy.md)).

## Not enforced yet

`faults` (P5) are parsed and validated but pass requests through unchanged; capture (P4) and load runs (P5) do not exist yet. Rules are loaded at start-up only until the admin API's hot reload arrives in P3 (the swap itself, with policy state carry-over, is in place).
