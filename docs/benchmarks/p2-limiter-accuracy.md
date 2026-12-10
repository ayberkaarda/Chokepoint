# P2 rate limiter accuracy across replicas

Date: 2026-12-10. Design and trade-offs: [ADR-0003](../adr/0003-sliding-window-rate-limit.md).

Two proxy replicas, one Redis, one healthy upstream, all in Docker on one machine. The load driver sends 400 requests per second (open model: send times do not depend on responses) for 40s, alternating between the two replicas, and counts the admitted (2xx) requests of the last 35s (the first 5s is warm-up). The limit is 100 requests per second.

## Gate: shared limit (sliding_window in Redis, limit 100/s)

| Metric | Even arrivals | Poisson arrivals (seed 1) |
|---|---:|---:|
| Requests sent (skipped) | 16000 (0) | 16132 (0) |
| Admitted after warm-up | 3500 | 3499 |
| Rejected with 429 | 10500 | 10636 |
| Other status / transport errors | 0 / 0 | 0 / 0 |
| **Admitted rate (req/s)** | **100.00** | **99.97** |
| **Deviation from the limit** | **+0.00%** | **-0.03%** |
| Admitted per replica (a / b) | 0 / 3500 | 1774 / 1725 |
| Admitted per second, min / max | 100 / 100 | 99 / 101 |

Result: **PASS** (allowed deviation +-5%, no errors, no skipped arrivals).

The split between replicas does not matter for the gate, only the total does. With evenly spaced arrivals it can be lopsided: the requests alternate between the replicas at a fixed phase, so the moments at which the shared budget frees up can keep falling on the same replica's turn. Poisson arrivals break that phase lock and split roughly evenly.

## Contrast: local token bucket per replica (limit 100/s, no gate)

| Metric | Value |
|---|---:|
| Admitted rate, both replicas together | 200.00 req/s |
| Admitted per replica (a / b) | 3500 / 3500 |
| Rejected with 429 | 7000 |

A local bucket enforces the limit per replica, so two replicas admit about twice the limit between them. The Redis sliding window is what makes the limit global.

## Machine

- CPU: AMD Ryzen 5 7600 6-Core Processor
- Docker: 29.10.1 (linux/amd64)
- Images: `chokepoint-engine:dev` and `chokepoint-bench:dev` (Go 1.24.13), `redis:7.4.1-alpine`

## Reproduce

```
scripts/bench-p2-limiter.sh
```
