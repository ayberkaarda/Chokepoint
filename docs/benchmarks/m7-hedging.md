# M7 retry budgets and hedging

Date: 2026-12-10. Design: [ADR-0008](../adr/0008-retry-budgets-and-hedging.md).

Open-loop load with Poisson arrivals (seed 7); latency is measured from each request's scheduled send time to the end of its body, so queueing in the generator is not hidden ([ADR-0006](../adr/0006-coordinated-omission.md)). The first 5s of every run is not counted. Upstreams, proxies and the load generator share one machine over loopback. Extra upstream load is (requests the upstreams answered − requests sent) / requests sent, read from the upstreams' own counters.

## Hedging against a heavy tail

Two `tail` upstreams behind one route: each request takes 10ms, except 0.02 of them (2%) that take 300ms. 1000 req/s for 65s, same load in every row; the hedge goes to the other endpoint.

| Route rule | p50 (ms) | p95 (ms) | p99 (ms) | p99.9 (ms) | max (ms) | extra upstream load | 2xx | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| no hedging | 11.4 | 12.3 | 301.4 | 302.2 | 304.1 | 0.0% | 59929 | 0 |
| `hedge: { after: p95, budget_ratio: 0.1 }` | 11.4 | 12.3 | 23.3 | 24.4 | 302.6 | 2.3% | 59929 | 0 |
| `hedge: { after: 20ms, budget_ratio: 0.1 }` | 11.4 | 12.3 | 31.8 | 33.0 | 302.5 | 2.0% | 59929 | 0 |

With hedging, a request that drew the slow path is answered by its hedge, sent one delay later to the other endpoint: its latency becomes about delay + 10ms instead of 300ms. The p95 delay follows the route's own latency (clamped to [5ms, 200ms], re-read every second); the budget caps hedges at 10% of requests. A request is still slow only when both copies draw the tail (about (0.02)² of requests).

## Retry budget against a failing upstream

`flaky` upstreams answering 503, 200 req/s for 35s. Retry rule: `attempts: 3, on: [503]`; the budgeted rows add `budget_ratio: 0.1, min_per_second: 5` (the unbudgeted row uses `budget_ratio: 1, min_per_second: 1000`, which never binds at this rate). Retries/requests is the extra upstream load; the 2xx share is over the requests counted after the warm-up.

| Upstream | Route rule | requests sent | upstream attempts | retries / requests | 2xx share (counted) |
|---|---|---:|---:|---:|---:|
| 100% 503 | no retry | 6926 | 6926 | 0.0% | 0.0% |
| 100% 503 | retry, unbudgeted | 6926 | 20778 | 200.0% | 0.0% |
| 100% 503 | retry, budget 0.1 + 5/s | 6926 | 7126 | **2.9%** | 0.0% |
| 20% 503 | no retry | 6926 | 6926 | 0.0% | 80.0% |
| 20% 503 | retry, budget 0.1 + 5/s | 6926 | 7743 | **11.8%** | 89.6% |

Gate: budgeted retries/requests ≤ ratio + reserve/rate = 12.5% - **PASS**

Without a budget, a dead upstream receives three times the traffic. With the budget, the retry bucket is fed by successful requests only: when everything fails it holds only the reserve (5 retries/s), so retries stay near the reserve's share. When 20% fail, the budget still turns part of the failures into successes while keeping retries within the cap. A retry here goes to the same (only) endpoint; with several endpoints it would go to another one.

## Machine

- CPU: AMD Ryzen 5 7600 6-Core Processor
- Cores (logical): 12
- OS: Linux 6.18.33.2-microsoft-standard-WSL2 (x86_64)
- Runtime: container (12 CPUs visible)
- Go: go1.24.13

## Reproduce

```
scripts/bench-m7.sh
```
