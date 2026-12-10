# P3 hot reload under load

Date: 2026-12-10. Design: [ADR-0004](../adr/0004-versioned-rules-hot-reload.md).

One proxy and one healthy upstream in Docker on one machine. The load driver sends 2000 requests per second to `/hot` (open model: send times do not depend on responses) for 40s. Meanwhile it replaces the rule set through the admin API, cycling through three sets ([a](../../deploy/bench/reload-rules/a.yaml), [b](../../deploy/bench/reload-rules/b.yaml), [c](../../deploy/bench/reload-rules/c.yaml)): `/hot` changes upstream definition, timeouts, breaker and rate limiter; `/other` toggles a limiter; `/extra` comes and goes. Each change is a `PUT /rules` with `If-Match` and the bearer token. A WebSocket client follows `/ws` during the run. The upstream never answers 5xx, so any 5xx would come from the proxy itself. Each run starts with a fresh proxy.

| Metric | Gate run (change every 250ms) | Stress run (change every 20ms) |
|---|---:|---:|
| Requests sent (skipped) | 80000 (0) | 80000 (0) |
| Offered rate (req/s) | 2000 | 2000 |
| Status codes | 200: 80000 | 200: 80000 |
| **5xx responses** | **0** | **0** |
| Transport errors | 0 | 0 |
| Rule changes applied (per second) | 159 (4.0) | 1999 (50.0) |
| Rule changes refused with 409 / failed | 0 / 0 | 0 / 0 |
| Probes of `/extra` showing the set just applied (mismatches) | 159 (0) | 1999 (0) |
| Rule versions (first to last) | 1 to 160 | 1 to 2000 |
| Slowest `PUT /rules` (ms) | 1.611 | 2.289 |
| `/ws` frames received (rule versions seen) | 41 (41) | 41 (41) |
| Proxy's own stats for `/hot`: count / 5xx | 80000 / 0 | 80000 / 0 |

Result: **PASS** (every response 200, no transport errors, no skipped arrivals, no failed rule change, and the proxy's own count for `/hot` equal to the requests sent; the proxy's stats for `/hot` survive every reload because the route is in every set). The switch itself is checked too: after every applied change a probe of `/extra` must answer 200 for sets a and c and 404 for set b (which has no such route), the rule version must advance by exactly the number of changes, and the `/ws` frames must see the version change.

## Machine

- CPU: AMD Ryzen 5 7600 6-Core Processor
- Docker: 29.10.1 (linux/amd64)
- Images: `chokepoint-engine:dev` and `chokepoint-bench:dev` (Go 1.24.13)

## Reproduce

```
scripts/bench-p3-reload.sh
```
