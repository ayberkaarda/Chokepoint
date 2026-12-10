# ADR-0008: Retry budgets and hedged requests

- Status: Accepted
- Date: 2026-12-10
- Phase: M7

## Context

Two things a gateway can do for latency and availability without touching the upstream: retry an attempt that failed, and hedge an attempt that is slow (send a second copy and take whichever answers first). Both send more traffic to the upstream, and both can turn a small incident into a large one. A naive "retry 3 times" multiplies the load on an upstream that is already failing by three, which is exactly when it can least take it, and it is invisible in client-side metrics because most of the extra requests fail too. Hedging every request doubles the load; hedging only the slow ones needs a notion of "slow" that follows the route.

The proxy also has stages around forwarding (limiter, breaker, capture, faults, statistics) that each assume one request in, one response out. Retries and hedges must not make the limiter charge a client twice, feed the breaker with intermediate failures the client never saw, or record latencies of attempts the client did not wait for.

## Decision

**Retries and hedges live inside the forwarding step.** They are part of `forward`, the last stage of the chain, so every other stage sees one request and one response: the limiter admits the client request once, the breaker records the final outcome once (a retry that succeeds is a success), faults are drawn once per client request, the capture records the response the client got with the number of attempts (`attempts`), and the statistics and request metrics record the client-observed latency. Each attempt has its own context and its own route timeout (the timeout bounds one attempt's wait for headers, so a request with N attempts can take up to N timeouts plus back-off).

**Rules per route.**

```yaml
retry: { attempts: 3, budget_ratio: 0.1, min_per_second: 5, on: [connect_error, 502, 503, 504], backoff: 25ms }
hedge: { after: p95, max_extra: 1, budget_ratio: 0.05, min_delay: 5ms, max_delay: 1s }
```

`attempts` counts the first attempt (2 to 5); `on` is `connect_error` or 5xx codes, where a code also matches the answer the proxy gives for a failed exchange (502 for a broken connection, 504 for a timeout); `backoff` is the base of an exponential back-off (capped at max(base, 1s), half of it jittered). `after` is a fixed duration or a route latency percentile (`p50` to `p99.9`).

**Safety rules (what can be retried or hedged).**

- Never after any response byte reached the client: the decision to retry is made on response headers, before anything is written, so a response that breaks off mid-body is passed on broken, never restarted.
- Never upgrades (`Connection: Upgrade`) and never request bodies that are streamed: a body is resent only if it has a known length of at most 64 KiB (`MaxReplayBody`), in which case it is read in full (under the body idle timeout) before the first attempt. Chunked or larger bodies take the plain forwarding path and are neither retried nor hedged.
- Retries of idempotent requests (GET, HEAD, OPTIONS, TRACE, PUT, DELETE, or any request with an `Idempotency-Key` / `X-Idempotency-Key` header, the convention Go's transport follows) on any listed condition. Other requests (POST, PATCH) only after `connect_error`, when the connection was never established and the upstream cannot have seen the request.
- Hedging only for idempotent requests without a body.
- A retry or hedge goes to a different endpoint of the upstream pool when there is one (`Pool.NextExcept`), so one bad instance does not get the same request twice.

**Retry budget: a token bucket fed by successful requests.** Following Finagle's `RetryBudget` and Envoy's retry budgets, each route has a rolling 10-second budget: every request that ends in a non-5xx answer deposits `budget_ratio` of a token, every retry withdraws one, and `min_per_second` adds a reserve of that many retries per second of the window so a low-traffic route can still retry. A retry the budget refuses is not sent: the client gets the failed answer and `chokepoint_retry_budget_exhausted_total{kind="retry"}` counts it. The window is made of one-second slots, so the invariant (property-tested) is: in the window ending at any moment, retries ≤ `budget_ratio` × successful requests + `min_per_second` × 10. Feeding with successes rather than all requests is deliberate: when the upstream fails completely, deposits stop and retries fall back to the small reserve, so a dead upstream sees about `min_per_second` extra requests per second, not `attempts` times its load.

**Hedging: first headers win, losers are cancelled.** The first attempt starts; if no response headers arrived after the hedge delay and the hedge budget has a token, a copy goes to another endpoint (up to `max_extra` copies, one delay apart). The first attempt to return headers that are not retryable wins. A retryable answer (or a transport error) from one attempt does not end the race while another is in flight; if none answers, the last failure is returned (a response is preferred to a transport error) and the retry logic decides what happens next. Losers are cancelled through their own context. In a hedged race every attempt runs in its own goroutine (without hedging, attempts run on the request's goroutine) and releases its own response: after the winner is chosen a flag (under a mutex) tells late finishers to close their body, and results that arrived before the flag are closed by the race itself, so a loser never delays the winner. (A retried answer, by contrast, is drained first, up to 4 KiB of a known-length body for at most 50 ms, so its connection can be reused.) No goroutine, connection or body outlives the request (checked with `goleak`). The hedge budget is fed by every hedgeable request (slow is not failed), with no reserve.

**Hedge delay from the stats engine.** `after: p95` reads the route's p95 over the last 10 s from the statistics engine (`stats.Engine.Quantile`, which skips the display histogram), clamped to [`min_delay`, `max_delay`] and cached for one second, so the hot path costs an atomic load. With fewer than 50 samples in the window (start-up, a quiet route) the delay is `max_delay`, the conservative choice. The engine records client-observed latency, so hedging feeds back into its own delay; that is stable because hedging only changes requests slower than the percentile, which barely moves the percentile itself.

**Reload.** The retry and hedge state is compiled with the routing table. A route that keeps its ID and identical `retry` and `hedge` rules keeps the whole state; if only one of them changed, the budget of the other is carried over. A changed rule starts with an empty budget (deposits must accrue again before the ratio allows retries; the reserve applies at once).

**Observability.** `chokepoint_retries_total{route, reason}` (reason `connect_error` or the status code), `chokepoint_hedges_total{route, outcome}` (`won`: the hedge's answer was used; `lost`: it finished but another answer was used; `cancelled`: it was still in flight when another attempt won) and `chokepoint_retry_budget_exhausted_total{route, kind}` (`retry` or `hedge`). Responses after more than one attempt carry `X-Chokepoint-Attempts: <n>`; the header is removed from upstream responses so only the proxy can set it.

**No cost when off.** A route without `retry` and `hedge` has no state (`res == nil`) and forwards through the unchanged path: one pointer check per request.

## Alternatives considered

- **Fixed retry count without a budget.** Simple and common, and the cause of retry storms: a failing upstream sees `attempts` times its traffic. Rejected; the benchmark shows the difference.
- **Budget fed by all requests (Finagle's default).** Keeps the full ratio available during an outage, so a dead upstream still gets `budget_ratio` extra load. Feeding with successes makes retries back off by themselves as the error rate rises.
- **Envoy's concurrent budget (active retries ≤ percent of active requests).** Bounds concurrency, not volume; a fast-failing upstream can still see a high retry rate. A rate over a window states the guarantee in the same terms as the benchmark (retries/requests).
- **Retries outside the breaker (wrapping the whole chain).** Would let the breaker and limiter see every attempt; the breaker would then open on failures the client never saw, and a client would be charged several times by the limiter.
- **Hedge requests with bodies by buffering them.** Possible, but a hedge doubles a write whose idempotency the proxy cannot verify; limited to idempotent requests without a body.
- **Hedge delay from the upstream's per-attempt latency.** More precise, but needs a second histogram per route; the client-observed percentile is already maintained and close enough above p50.

## Consequences

- With hedging after p95, the tail of a route with occasional slow answers collapses to about p95 plus one service time, for a few percent of extra upstream load (see [m7-hedging.md](../benchmarks/m7-hedging.md)).
- Under a failing upstream, budgeted retries stay within `budget_ratio` + `min_per_second`/rate of the request rate (same benchmark).
- A retried request is buffered up to 64 KiB before forwarding; routes that need streaming uploads are unaffected (their bodies are not retried).
- The route timeout is per attempt, so worst-case latency grows with `attempts`; keep `attempts` small and rely on the budget.
- POST and PATCH are retried only after connect errors unless the client marks them with an idempotency key.
