# P4 capture overhead

Date: 2026-12-10. Method: as the P1 gate ([ADR-0002](../adr/0002-benchmark-methodology.md)); capture design: [ADR-0005](../adr/0005-capture-and-replay.md).

Closed-loop load, median of 3 runs of 10s after a 3s warm-up, the req/s range across the runs in brackets. Upstream, proxies and load generator share one machine over loopback. GET requests carry no body and get a small JSON response; POST requests carry a 2048-byte JSON body that the demo upstream echoes back, so both bodies pass the tee. Capture on means every request is recorded: bodies teed into capped buffers (limit 65536 bytes), headers redacted and copied, one entry stored in a ring of 1000 in memory; with SQLite every entry is also queued for the database writer (the file was 6234112 bytes at the end; store counters `"store":{"len":1000,"capacity":1000,"dropped":0,"skipped":1241714,"write_errors":0,"persistent":true}`, where `dropped` counts entries the writer refused because it was closing and `skipped` entries its queue replaced with newer ones before a flush). The SQLite rows therefore measure the hot-path cost of the coalescing writer, which wrote only the newest entries of each second (about 1.2 million of the requests were skipped, all of them entries the ring had evicted too), not the cost of persisting every entry.

## Gate: throughput with a 2ms upstream service time (c=64)

| Requests | Target | req/s [range] | p50 (ms) | p95 (ms) | p99 (ms) | errors | overhead vs direct |
|---|---|---:|---:|---:|---:|---:|---:|
| GET | Direct upstream | 23967 [23944-24120] | 2.514 | 3.559 | 4.208 | 0 | |
| GET | Capture off | 21078 [21037-21113] | 2.879 | 4.123 | 4.917 | 0 | 12.1% |
| GET | Capture on | 20906 [20836-21072] | 2.897 | 4.155 | 5.025 | 0 | **12.8%** |
| GET | Capture on, SQLite | 20966 [20816-20979] | 2.896 | 4.157 | 4.995 | 0 | **12.5%** |
| POST 2048 B | Direct upstream | 23229 [23085-23241] | 2.578 | 3.817 | 4.550 | 0 | |
| POST 2048 B | Capture off | 19281 [18832-19541] | 3.065 | 4.854 | 6.483 | 0 | 17.0% |
| POST 2048 B | Capture on | 19072 [18650-19278] | 3.098 | 4.945 | 6.564 | 0 | **17.9%** |
| POST 2048 B | Capture on, SQLite | 18752 [18576-18777] | 3.145 | 5.123 | 6.990 | 0 | **19.3%** |

Gate (GET, capture on, memory or SQLite): worst **12.8%** (limit 15%) - **PASS**.

POST with a 2048-byte body (reported, not gated): worst capture-on overhead **19.3%**, above 15%. The proxy without capture is at 17.0% here, so capture itself adds about 2.3 points: two body copies of 2048 bytes, two header copies and one store insertion per request (profiled: the copies and the allocations behind them are most of it). Differences of a few tenths of a percent are inside the run-to-run range shown in brackets.

## Added latency, zero-latency upstream (c=8, GET, no gate)

| Target | p50 (ms) | p95 (ms) | p99 (ms) | req/s |
|---|---:|---:|---:|---:|
| Direct upstream | 0.210 | 0.449 | 0.729 | 33734 |
| Chokepoint, capture off | 0.461 | 0.896 | 1.262 | 15676 |
| Chokepoint, capture on | 0.456 | 0.780 | 1.080 | 16375 |

Added latency over direct: capture off p50 +0.251 ms, p99 +0.533 ms; capture on p50 +0.246 ms, p99 +0.351 ms.

## Machine

- CPU: AMD Ryzen 5 7600 6-Core Processor
- Cores (logical): 12
- OS: Linux 6.18.33.2-microsoft-standard-WSL2 (x86_64)
- Runtime: container (12 CPUs visible)
- Go: go1.24.13

## Reproduce

```
scripts/bench-p4-capture.sh
```
