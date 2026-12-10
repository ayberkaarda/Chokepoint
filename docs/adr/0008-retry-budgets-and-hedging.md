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
- Never upgrades (`Connection: Upgrade`) and never request bodies that are streamed: a body is resent only if it has a known length of at most 64 KiB (`MaxReplayBody`), in which case it is read in full (into a buffer of exactly that size, under the body idle timeout) before the first attempt. Chunked or larger bodies, bodies sent with `Expect: 100-continue` (reading them first would answer `100 Continue` for the upstream and take away its chance to refuse the upload) and bodies that do not fit in the proxy-wide replay budget (`MaxReplayBuffered`, 32 MiB of buffered bodies at once) take the plain forwarding path and are neither retried nor hedged.
- Retries of idempotent requests (GET, HEAD, OPTIONS, TRACE, PUT, DELETE, or any request with an `Idempotency-Key` / `X-Idempotency-Key` header, the convention Go's transport follows) on any listed condition. A key counts only if it is forwarded: one the client names in `Connection` is removed as hop-by-hop, so the upstream would have nothing to de-duplicate on. Other requests (POST, PATCH) only after `connect_error`, when the connection was never established and the upstream cannot have seen the request.
- Hedging only for safe requests (GET, HEAD, OPTIONS) without a body. Idempotent is not enough: the first headers win, so a hedged DELETE could hand the client the second copy's `404` while the first copy performed the delete and answered `204`. (A retry after a failed DELETE has the same effect in principle, but there the first answer never reached the client; that is the trade-off RFC 9110 accepts for idempotent methods.)
- A retry or hedge goes to a different endpoint of the upstream pool when there is one (`Pool.NextExcept`), so one bad instance does not get the same request twice.

**Retry budget: a token bucket fed by successful requests.** Following Finagle's `RetryBudget` and Envoy's retry budgets, each route has a rolling 10-second budget: every request that ends in a non-5xx answer deposits `budget_ratio` of a token, every retry withdraws one, and `min_per_second` adds a reserve of that many retries per second of the window so a low-traffic route can still retry. A retry the budget refuses is not sent: the client gets the failed answer and `chokepoint_retry_budget_exhausted_total{kind="retry"}` counts it. The window is made of one-second slots. What is guaranteed (property-tested): at every retry the budget grants, the retries of the 10 s ending with it are at most `budget_ratio` × the successful requests of those 10 s + `min_per_second` × 10; hence over any 10 s window, retries are at most `budget_ratio` × the successful requests of the 19 s ending with that window + `min_per_second` × 10. Deposits age out before the retries they paid for, so a window inspected later can show retries without deposits; over a long run the share stays `budget_ratio` plus the reserve's. Feeding with successes rather than all requests is deliberate: when the upstream fails completely, deposits stop and retries fall back to the small reserve, so a dead upstream sees about `min_per_second` extra requests per second, not `attempts` times its load.

**Hedging: first headers win, losers are cancelled.** The first attempt starts; if no response headers arrived after the hedge delay and the hedge budget has a token, a copy goes to another endpoint (up to `max_extra` copies, one delay apart). The first attempt to return headers that are not retryable wins. A retryable answer (or a transport error) from one attempt does not end the race while another is in flight; if none answers, the last failure is returned (a response is preferred to a transport error) and the retry logic decides what happens next. Losers are cancelled through their own context. In a hedged race every attempt runs in its own goroutine (without hedging, attempts run on the request's goroutine) and releases its own response: after the winner is chosen a flag (under a mutex) tells late finishers to close their body, and results that arrived before the flag are closed by the race itself, so a loser never delays the winner. (A retried answer, by contrast, is drained first, up to 4 KiB of a known-length body for at most 50 ms, so its connection can be reused.) No goroutine, connection or body outlives the request (checked with `goleak`). The hedge budget is fed by every hedgeable request (slow is not failed), with no reserve.

**Hedges in the first round only; the worst case per request.** A retry is never hedged: hedging every retry round would let one request cost `attempts` × (1 + `max_extra`) upstream requests (15 at the maxima). With hedges in the first round only, a client request costs at most `attempts` + `max_extra` upstream requests (7 at the maxima of 5 and 2). Over a 10 s window the extra load on a route is at most the hedge budget (`hedge.budget_ratio` × hedgeable requests) plus the retry budget (`retry.budget_ratio` × successful requests + `min_per_second` × 10, with the any-window caveat above). During a slow outage, hedges are not curtailed the way retries are (the hedge budget is fed by every request), so `hedge.budget_ratio` should stay small; its default is 5%.

**Hedge delay from upstream answers.** `after: p95` follows the p95 of the route's upstream time to response headers over the last 10 s, clamped to [`min_delay`, `max_delay`] and re-read once a second, so the hot path costs an atomic load. The proxy keeps a separate statistics engine (`stats.Engine`, same one-second log-linear histograms) for hedged routes, keyed by route ID: every attempt that got headers is recorded with its time to headers, and a loser cancelled in flight with the time it had waited (a lower bound, which keeps slow answers in the percentile). Answers that never reached the upstream (limiter `429`s, breaker `503`s, fault answers and delays) and sibling routes that share the path prefix do not count, and transport errors are skipped. With fewer than 50 samples in the window (start-up, a quiet route) the delay is `max_delay`, the conservative choice.

**Reload.** The retry and hedge state is compiled with the routing table. A route that keeps its ID and identical `retry` and `hedge` rules keeps the whole state; if only one of them changed, the budget of the other is carried over. A changed rule starts with an empty budget (deposits must accrue again before the ratio allows retries; the reserve applies at once).

**Observability.** `chokepoint_retries_total{route, reason}` (reason `connect_error` or the status code), `chokepoint_hedges_total{route, outcome}` (`won`: the hedge's answer was used; `lost`: it finished but another answer was used; `cancelled`: it was still in flight when another attempt won) and `chokepoint_retry_budget_exhausted_total{route, kind}` (`retry` or `hedge`). Responses after more than one attempt carry `X-Chokepoint-Attempts: <n>`; the header (like `X-Chokepoint-Fault`) is removed from every upstream response, `101` included, so only the proxy can set it.

**No cost when off.** A route without `retry` and `hedge` has no state (`res == nil`) and forwards through the unchanged path: a nil check per request and one header delete per response.

## Alternatives considered

- **Fixed retry count without a budget.** Simple and common, and the cause of retry storms: a failing upstream sees `attempts` times its traffic. Rejected; the benchmark shows the difference.
- **Budget fed by all requests (Finagle's default).** Keeps the full ratio available during an outage, so a dead upstream still gets `budget_ratio` extra load. Feeding with successes makes retries back off by themselves as the error rate rises.
- **Envoy's concurrent budget (active retries ≤ percent of active requests).** Bounds concurrency, not volume; a fast-failing upstream can still see a high retry rate. A rate over a window states the guarantee in the same terms as the benchmark (retries/requests).
- **Retries outside the breaker (wrapping the whole chain).** Would let the breaker and limiter see every attempt; the breaker would then open on failures the client never saw, and a client would be charged several times by the limiter.
- **Hedge requests with bodies, or idempotent writes.** A hedge doubles a write and returns whichever answer comes first, which for DELETE or PUT need not be the answer of the copy that took effect; limited to safe methods without a body.
- **Hedge delay from the route's client-observed latency (the dashboard statistics).** Already maintained, but it mixes in requests the upstream never saw (`429`, breaker `503`, fault delays) and sibling routes under the same label; rejected for a small per-route engine of upstream time to headers.

## Consequences

- With hedging after p95, the tail of a route with occasional slow answers collapses to about p95 plus one service time, for a few percent of extra upstream load (see [m7-hedging.md](../benchmarks/m7-hedging.md)).
- Under a failing upstream, budgeted retries stay within `budget_ratio` + `min_per_second`/rate of the request rate (same benchmark).
- A retried request is buffered up to 64 KiB before forwarding; routes that need streaming uploads are unaffected (their bodies are not retried).
- The route timeout is per attempt, so worst-case latency is about `attempts` × timeout + back-off (at most 5 s per pause); keep `attempts` small and rely on the budget. A request costs at most `attempts` + `max_extra` upstream requests.
- The tail latency chart is a static SVG generated by the benchmark ([m7-hedging.svg](../benchmarks/m7-hedging.svg)); the live dashboard chart comes with the dashboard in P6.
- POST and PATCH are retried only after connect errors unless the client marks them with an idempotency key.
