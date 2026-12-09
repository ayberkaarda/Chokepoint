# ADR-0001: Write the forwarding loop instead of wrapping httputil.ReverseProxy

- Status: Accepted
- Date: 2026-12-09
- Phase: P0 (decision), P1 (implementation)

## Context

Chokepoint is a reverse proxy whose value lies in what happens around each forwarded request: route matching, rate limiting, circuit breaking, fault injection, capture and per-route latency statistics. The project also has to publish honest numbers for the latency the proxy adds (p50 and p99 over direct calls) and has a P1 acceptance target of proxied throughput within 15% of direct calls on the healthy upstream, with no goroutine leaks.

Go's standard library ships `net/http/httputil.ReverseProxy`, which already forwards requests correctly and is the obvious starting point. It hides the forwarding loop behind a few hooks (`Rewrite`/`Director`, `ModifyResponse`, `ErrorHandler`, `Transport`, `FlushInterval`, `BufferPool`). Several things this project needs sit awkwardly behind those hooks:

- **Timing.** Separating time to the upstream connection, time to first byte and body streaming time for the stats engine needs access inside the loop, not only before and after it.
- **Capture.** The capture tap has to tee request and response bodies under a size cap and apply redaction while the body streams, without buffering whole bodies.
- **Faults.** A `drop` fault must close or abandon the client connection mid-exchange, and a `delay` fault must sit at a defined point of the exchange; both are hard to express through `ModifyResponse` and `ErrorHandler`.
- **Errors.** The proxy must answer its own failures (limit exceeded, breaker open, upstream timeout) with a precise status, `Retry-After` and a stats record, and must tell them apart from upstream errors.
- **Learning goal.** The project is meant to show the HTTP layer from the inside: hop-by-hop headers, `X-Forwarded-*`, connection reuse, streaming and timeouts.

## Decision

The core path does not use `httputil.ReverseProxy` and no third-party proxy library. `internal/proxy` implements the forwarding loop on `net/http` directly:

- An `http.Server` with explicit read, write and idle timeouts on the client side.
- A tuned `http.Transport` per upstream pool (keep-alive, `MaxIdleConnsPerHost`, dial and response header timeouts) used as the `RoundTripper`.
- Outgoing request construction with hop-by-hop header removal (including headers named in `Connection`), `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host`, and context propagation so a cancelled client cancels the upstream call.
- Response streaming with explicit flushing, trailer handling and a pooled copy buffer.
- Middleware as `func(Handler) Handler`, with the forwarding loop as the innermost handler, so router, limiter, breaker, fault injector and capture are ordinary composable stages.

`httputil.ReverseProxy` may still appear in tests or benchmarks as a reference point for correctness and overhead.

## Consequences

- Every stage of a request is visible and measurable, which the stats engine, capture and fault injection rely on.
- The project owns correctness details the standard library already handles: hop-by-hop headers, `Connection` header tokens, `100-continue`, trailers, protocol upgrades, flushing of streamed responses and error mapping. These need dedicated tests in P1, including a comparison against `httputil.ReverseProxy` on the same inputs and `goleak` checks for leaked goroutines.
- Protocol upgrades (WebSocket through the proxy) and HTTP/2 are not handled by the core loop at first; they are out of the core scope or added explicitly later.
- The P1 benchmark (proxied versus direct throughput, added p50 and p99 latency) is the check that the custom loop costs no more than the standard one.

## Alternatives considered

- **Wrap `httputil.ReverseProxy`.** Least code and battle-tested header handling, but timing, streaming capture, mid-exchange drops and precise error accounting would have to be bolted on through hooks or wrapped `ResponseWriter`s and `RoundTripper`s, and the forwarding loop itself would stay opaque. Rejected for the core path; kept as a test reference.
- **Third-party proxy framework** (an existing gateway or proxy library). Brings features this project wants to build and measure itself, adds dependencies, and hides the same loop. Rejected.
- **Raw TCP or a custom HTTP parser.** Maximum control, but reimplementing HTTP/1.1 parsing adds risk without serving the project's goals; `net/http` already provides a solid server and client. Rejected.
