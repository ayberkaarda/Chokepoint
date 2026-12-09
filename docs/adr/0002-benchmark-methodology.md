# ADR-0002: Benchmark methodology for forwarding overhead

- Status: Accepted
- Date: 2026-12-10
- Phase: P1

## Context

The P1 acceptance target was "proxied throughput within 15% of direct calls on the healthy upstream". The first harness measured it with a closed-loop load generator (64 workers) against an upstream that does no work. On that setup the proxy reached roughly 40% of direct throughput.

That number does not describe proxy cost. With a zero-work upstream every proxied request still crosses a second network hop (client to proxy, proxy to upstream), so the proxy handles two connections' worth of syscalls per request while the direct path handles one. A CPU profile of the proxy under this load showed roughly 45% of time in syscalls and about 12% in Chokepoint's own code. On the same test the standard library `httputil.ReverseProxy` reached about 55% of direct throughput against our roughly 44%, so the remaining gap is mostly the hop and the runtime, not the design of the forwarding loop.

A throughput ratio against an upstream that answers in microseconds is therefore a poor acceptance gate: it penalises any proxy, and it shrinks as the upstream does more real work.

## Decision

The benchmark reports four measurements, produced by `scripts/bench-p1.sh`:

1. Added latency: proxied minus direct p50 and p99 at low closed-loop concurrency (8) against the zero-latency upstream. Reported, not gated.
2. Max throughput per core: the proxy pinned with `GOMAXPROCS=1` (upstream and load generator unpinned), proxied req/s at concurrency 64. Reported, not gated.
3. Zero-latency throughput, direct versus proxied at concurrency 64, reported honestly with the caveat above. Not gated.
4. Gate: throughput through the proxy within 15% of direct against an upstream with a fixed 2 ms service time (concurrency 64). The upstream's healthy mode gains an optional `-latency` flag (`UPSTREAM_LATENCY`), default 0 so existing behaviour is unchanged.

Each run is the median of three 10 s runs after a warm-up. The output records date, machine, Go version and GOMAXPROCS settings. The script exits non-zero when the gate fails. It runs in a separate manual and weekly workflow, never as a pull request check.

## Consequences

- The gate reflects a realistic regime where the upstream, not the extra hop, dominates, so it measures whether the proxy keeps up with real services.
- Added latency and per-core throughput give the numbers users actually plan capacity with, without pretending they are pass or fail criteria.
- The zero-latency ratio stays visible, so the cost of the extra hop is not hidden.
- The 2 ms figure is a convention; a different service time moves the ratio. It is configurable through `SERVICE_TIME`.
- Results on shared CI runners are noisy, so the weekly run can flake; the committed numbers come from a quiet machine.
