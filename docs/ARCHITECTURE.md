# Architecture

Chokepoint is one reverse proxy core used three ways from one dashboard: as a gateway (routing, rate limiting, circuit breaking, live percentiles, hot-reloaded rules), as an inspector (capture, filter, edit and replay, diff) and as a chaos and load studio (fault injection, load runs, breaking-point reports).

Everything described here is built: the core phases P0 to P6 and the modules M3 (breaking-point detection), M4 (comparative reports) and M7 (retry budgets and hedging), as listed in the [README](../README.md#project-status).

## Components

```mermaid
flowchart LR
  APP["Client traffic"]
  subgraph Proxy["Chokepoint proxy (Go, one process)"]
    L["Data plane :8080<br/>HTTP/1.1"]
    subgraph Chain["Middleware chain"]
      OBS["Observe<br/>status, duration, server span"]
      RT["Route match<br/>longest prefix"]
      RL["Rate limiter<br/>429"]
      CB["Circuit breaker<br/>503"]
      CAP["Capture tap"]
      FI["Fault injector<br/>delay, status, drop"]
      FW["Forward<br/>retries, hedges"]
    end
    UP["Upstream pools<br/>keep-alive, timeouts"]
    STATS["Stats engine<br/>1 s histograms per route"]
    CFG["Rule store<br/>versions, atomic swap"]
    LG["Load generator<br/>open and closed models"]
    ADMIN["Admin API :8081<br/>REST + WebSocket"]
  end
  REDIS[("Redis<br/>shared sliding windows")]
  CS[("Capture store<br/>ring + optional SQLite")]
  UI["Dashboard<br/>(Next.js)"]
  SVC["Demo upstreams<br/>healthy, slow, flaky,<br/>degrading, tail"]
  OTEL["OTel Collector<br/>→ Prometheus, Tempo<br/>→ Grafana"]

  APP --> L --> OBS --> RT --> RL --> CB --> CAP --> FI --> FW --> UP --> SVC
  RL <--> REDIS
  CAP --> CS
  OBS --> STATS
  ADMIN --> CFG
  CFG -. "compiled table" .-> RT
  STATS -- "1 s frames" --> ADMIN
  CS --> ADMIN
  UI <-- "REST + WS" --> ADMIN
  ADMIN --> LG
  LG -- "HTTP" --> L
  Proxy -. "OTLP" .-> OTEL
  SVC -. "OTLP" .-> OTEL
```

The middleware chain runs in a fixed order: an outermost observe stage (status, duration and route of every request, recorded once the rest of the chain is done), route match, then the rate limiter, circuit breaker, capture tap and fault injector slots, and finally the forwarding step. The capture tap wraps the fault injector and the forwarding step, so it records injected answers as well as upstream responses. The observe stage also feeds the per-route stats engine and, with tracing on, names and completes the request's server span. Retries and hedges happen inside the forwarding step, so every stage around it sees one request and one response. The load generator runs in the same process and sends to the data-plane listener like any client. The proxy, the demo upstreams and the load generator export traces and metrics over OTLP to an OpenTelemetry Collector, which fans out to Prometheus (metrics, with exemplars) and Tempo (traces); Grafana reads both through provisioned data sources and a provisioned dashboard ([observability](observability.md)).

## Critical path: a request through the chain with a hot-reloaded rule

```mermaid
sequenceDiagram
  autonumber
  participant D as Dashboard
  participant A as Admin API
  participant C as Client
  participant P as Proxy chain
  participant R as Redis
  participant S as Upstream
  D->>A: PUT /rules with If-Match "41" (v42: /orders 100 req/s, delay 300 ms on 10%)
  A->>A: strict decode, validate, compile
  A->>P: atomic swap of the routing table (requests in flight keep v41)
  A-->>D: 200, ETag "42"
  C->>P: GET /orders/7 (optional traceparent)
  P->>P: observe: server span; route match /orders
  P->>R: sliding window check (one Lua call)
  alt over the limit
    R-->>P: denied
    P-->>C: 429 + Retry-After (outcome rate_limited)
  else admitted
    R-->>P: allowed
    P->>P: breaker closed? capture tap; fault roll (300 ms delay with p = 0.1)
    P->>S: attempt 1 (client span, traceparent)
    opt slower than the route's p95 (hedge rule)
      P->>S: hedged attempt 2 to another endpoint; the first answer wins, the other is cancelled
    end
    S-->>P: response headers, streamed body
    P-->>C: response relayed as it arrives
    P->>P: breaker outcome, capture entry with trace_id, status and latency recorded
  end
  A-->>D: WebSocket frame every second (rate, codes, p50/p95/p99), charts move
```

## Packages

The Go module is `github.com/ayberkaarda/chokepoint/engine`. Binaries live under `engine/cmd/`, library code under `engine/internal/`.

| Package | Responsibility |
|---|---|
| `cmd/chokepoint` | Proxy data plane (`:8080`) and admin API (`127.0.0.1:8081`) in one process |
| `cmd/upstream` | Demo upstream with `-mode healthy`, `slow` (lognormal latency), `flaky` (error rate and status knobs), `degrading` (latency grows with concurrency, giving a visible breaking point) or `tail` (a fixed latency with a slow fraction, for hedging experiments) |
| `internal/proxy` | `http.Server` and a tuned upstream transport; middleware as `func(Handler) Handler`; the forwarding loop itself, with no third-party proxy library and no `httputil.ReverseProxy` on the core path ([ADR-0001](adr/0001-own-forwarding-loop.md)) |
| `internal/limiter` | `TokenBucket` (lock-free on atomics; per-key buckets in sharded LRUs, at most 65,536 keys) and `SlidingWindowCounter` (Redis Lua script, one round trip, local token bucket fallback with back-off when Redis cannot decide; [ADR-0003](adr/0003-sliding-window-rate-limit.md)) |
| `internal/budget` | Rolling-window retry budget: withdrawals capped at a ratio of deposits plus a per-second reserve ([ADR-0008](adr/0008-retry-budgets-and-hedging.md)) |
| `internal/breaker` | Closed / open / half-open state machine with rolling buckets and a half-open probe quota |
| `internal/policy` | Builds each route's limiter and breaker when the routing table is compiled and provides the limiter (`429`) and breaker (`503`) chain stages |
| `internal/stats` | Per-route ring of one-second log-linear latency histograms (relative error at most 1/64, no raw samples), merged on read for windows up to 5 minutes; lock-free and allocation-free on the record path |
| `internal/capture` | Capture store: bounded ring of exchanges in memory, body size cap, header redaction list (`Authorization`, `Cookie` and more), filter language, optional SQLite persistence ([ADR-0005](adr/0005-capture-and-replay.md)) |
| `internal/jsondiff` | Structural diff of two JSON documents (JSON-pointer paths) with a bounded line diff fallback for other text |
| `internal/faults` | Compiled per-route faults (delay with jitter, status answer, connection drop), drawn independently per request in rule order |
| `internal/loadgen` | Open-model scheduler that fires at intended times and measures from the intended start (coordinated omission corrected, bounded in-flight queue); closed-model workers; linear and stepped ramps; per-second series, stage summaries and SLO crossing in run reports ([ADR-0006](adr/0006-coordinated-omission.md)) |
| `internal/admin` | REST and WebSocket API ([reference](api.md)): rules, versions, rollback, statistics, a one-frame-per-second stats stream with load run progress, the capture explorer with replay and diff, load runs and their reports |
| `internal/rules` | Versioned rule store: validates, numbers and applies rule sets, keeps a bounded in-memory history, optimistic concurrency ([ADR-0004](adr/0004-versioned-rules-hot-reload.md)) |
| `internal/config` | Rule parsing (strict YAML/JSON decoding), validation, and the rule set's JSON Schema generated from the model (`GET /rules/schema`) |
| `internal/telemetry` | OpenTelemetry setup (OTLP/HTTP), the proxy's metric instruments, a JSON logger that stamps `trace_id`; nothing is exported when no endpoint is configured |

The dashboard in `web/` (Next.js) holds the live traffic wall, per-route latency histograms with limiter and breaker state, the rule editor (Monaco, validated against the rules' JSON Schema), the capture explorer with its filter language, the replay drawer with the diff view, and the load run page; it talks to the admin API only.

## Rule model

Rules are a versioned document (YAML or JSON). A new version is validated and compiled as a whole, then swapped in atomically. Version numbers are assigned by the proxy (the `version` field of a submitted document is ignored).

```yaml
version: 42
routes:
  - match: { path_prefix: /orders, method: [GET, POST] }
    upstream: orders
    rate_limit: { algo: sliding_window, limit: 100, window: 1s, key: header:X-Api-Key }
    breaker: { error_rate: 0.5, min_requests: 20, open_for: 10s }
    faults:
      - { type: delay, ms: 300, probability: 0.1 }
      - { type: status, code: 503, probability: 0.02 }
    retry: { attempts: 3, budget_ratio: 0.1, min_per_second: 5, on: [connect_error, 502, 503, 504], backoff: 25ms }
    hedge: { after: p95, max_extra: 1, budget_ratio: 0.05 }
```

- `match` selects a route by path prefix and methods. Before matching, the data plane refuses `CONNECT` with `405` (it does not tunnel) and answers `400` for a path that has a `.` or `..` segment as any upstream might read it: the path is split on `/`, and each segment is checked as sent and after each of up to four rounds of percent-decoding, split again on `/` and `\` (so `%2F`, `%5C` and a literal backslash count) with a `;` path parameter cut off and trailing spaces trimmed. `/a/../b`, `/a/%2e%2e/b`, `/a%2F..%2Fb`, `/a%5C..`, `/a/..;/b`, `/a/..%20/b` and `/a/%252e%252e/b` are refused; an encoded slash that forms no dot segment (`/files/a%2Fb`) is forwarded unchanged. In the path the upstream sees (decoded once), a control byte (`%00` to `%1F`, `%7F`) or an overlong UTF-8 sequence (such as `%c0%ae`, `%e0%80%ae`) also gets `400`: upstreams cut at NUL, trim white space and decode overlong forms to `.` or `/` differently. Deeper decodings are checked for dot segments only, so `/q/%2500` and `/q/%25E9` (the texts `%00` and `%E9`) pass. Other bytes that are not UTF-8 are allowed: a path in a legacy encoding such as `/caf%E9` cannot form a dot segment or a separator. This deliberately over-blocks some legitimate paths: a segment that carries an encoded relative path or URL with a dot segment (`/files/.%2Fsrc%2Fmain.go`, `/open/https%3A%2F%2Fexample.com%2Fa%2F..%2Fb`), a segment that is `.` or `..` before a `;` (`/t/.;`), and a Latin-1 `À`/`Á` (`%C0`, `%C1`) directly followed by a byte from `%80` to `%BF`. An API that takes a path as one encoded segment must send it without dot segments.
- `rate_limit` picks the algorithm (`token_bucket` locally or `sliding_window` in Redis), the limit, the window and the key the limit is counted per.
- `breaker` opens when the error rate over the rolling window crosses `error_rate` after at least `min_requests`, stays open for `open_for`, then lets a quota of probes through half-open. Probes are preferably requests without a body or with a small body the proxy reads before admitting them; a request whose body streams is admitted only when no such probe came for `open_for`, one at a time and with a deadline, so a client trickling its upload cannot hold the breaker half-open.
- `faults` are applied in order, each with its own probability: `delay` (`ms`, optional `jitter_ms`), `status` (`code`, optional `body`) or `drop`.
- `retry` resends a failed attempt (up to `attempts` in all, on the conditions in `on`) within a budget of `budget_ratio` × successful requests plus `min_per_second`, over a rolling 10 s window.
- `hedge` sends one extra copy (`max_extra`) of a safe request (GET, HEAD, OPTIONS) without a body when no response headers arrived after `after` (a duration or a percentile such as `p95` of the route's upstream time to headers), within a budget of `budget_ratio` × requests.

The default rules file for the Compose stack is `deploy/chokepoint/rules.yaml`.

## Rate limiting and circuit breaking

Per-route policy state is built while the routing table is compiled and stored in the compiled route, so a rule change swaps routes, limiters and breakers in one atomic step and in-flight requests finish with the state they started with. A route whose ID (path prefix plus methods) and policy settings are unchanged keeps its limiter and breaker across a reload; a changed or new route starts fresh.

- **Rate limiter stage.** The key selector picks the bucket: empty for one bucket per route, `ip` for the connection's peer address with IPv6 reduced to its /64 (`X-Forwarded-For` is ignored because clients can forge it), or `header:<Name>` (requests without the header share one bucket). Long key values are replaced by a fixed-size digest before they reach memory or Redis. `token_bucket` is local to each replica; `sliding_window` is shared by all replicas through Redis (`REDIS_ADDR`) with a single-round-trip Lua script that reads the Redis clock. A rejected request gets `429` with `Retry-After`; decided responses carry `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (replacing any the upstream sent). When Redis fails, exceeds `CHOKEPOINT_REDIS_TIMEOUT` (default 100 ms) or has no free pooled connection, a local per-key token bucket with the same limit decides instead (the limit then holds per replica), the request is counted in `chokepoint_ratelimit_backend_errors_total`, and after a backend failure Redis is skipped for one second. `REDIS_USERNAME`, `REDIS_PASSWORD`, `REDIS_TLS` and `CHOKEPOINT_REDIS_POOL_SIZE` configure the client; the script needs a single Redis node (standalone or Sentinel). Without `REDIS_ADDR`, `sliding_window` routes use a local token bucket. Design and accuracy: [ADR-0003](adr/0003-sliding-window-rate-limit.md).
- **Circuit breaker stage.** While a route's breaker is open the request gets `503` with `Retry-After` and the upstream is not contacted. Otherwise the request is forwarded and its outcome recorded as soon as the response status is known (headers written or `101` hijack), so a long stream or WebSocket tunnel never holds a half-open probe slot for its lifetime. A failure is a `5xx` caused by the upstream, sent by it or generated by the proxy (`502`, `504`); `4xx` and `101` are successes; requests that end without a status (the client left, `499`) and the proxy's own refusals (shutting down, upgrade impossible) are ignored: they free their slot without being counted. After `open_for` the breaker lets a quota of probes through half-open and closes when they succeed. A probe should not depend on its own client: once the breaker would take probes, a request body of known length up to 64 KiB is read in full (under the body idle timeout) before the request may take a probe slot. The bytes read are charged as they arrive to a budget of the route (8 MiB) and of the process (64 MiB), so uploads that announce a length and trickle it hold almost nothing; a body that does not fit streams as usual. A trickled upload therefore waits outside the slots, and such a probe keeps its slot until the upstream answers or the route timeout fires, however slow a healthy upstream is. A request whose body streams (chunked, longer than 64 KiB, or over budget) is a probe only as a last resort: when no other probe was admitted for `open_for`, one such request at a time takes a slot, which is freed after the route timeout or `open_for`, whichever is longer; if that request still finishes within the same half-open period, its success counts as a passed probe (and its failure reopens), so uploads longer than the hold time can close the breaker. A route that only receives streamed uploads therefore recovers, and a client that never finishes its upload holds that one slot for a bounded time. Known limitation: on a route that receives nothing but streamed uploads, a client that keeps starting trickled uploads can win that single slot most of the time and delay recovery for as long as it keeps sending. Rate-limit such a route (the limiter runs before the breaker), or send a bodiless request to it (a health check): bodiless and small requests are always preferred as probes and close the breaker.
- **Metrics.** `chokepoint_ratelimit_rejected_total{route}`, `chokepoint_ratelimit_backend_errors_total` and `chokepoint_breaker_state{route}` (0 closed, 1 open, 2 half-open, observed from the live routes only, so removed routes disappear), next to the P1 request metrics.

## Versioned rules and hot reload

The rules file is version 1 (or its own `version`) at start-up. `PUT /rules` on the admin API, `POST /rules/rollback/{n}` and `SIGHUP` (re-read the file) each apply a new version: the rule store validates it, assigns the next number, compiles the routing table and stores it in the proxy's `atomic.Pointer`, then forgets per-route state of removed routes (stats rings, cached metric labels). Requests in flight keep the route they matched, with its timeouts, pool, limiter and breaker. A write names the version it is based on (`If-Match` or `base_version`) and is refused with `409` when another write came first. The last 50 versions are kept in memory, not persisted: a restart starts from the rules file. Details: [ADR-0004](adr/0004-versioned-rules-hot-reload.md); acceptance (2000 req/s with a rule change every 250 ms, no 5xx): [benchmark](benchmarks/p3-hot-reload.md).

## Statistics and the admin API

Every finished request (not upgraded tunnels) is recorded by the stats engine under its route label, the same label the metrics use: the route's path prefix, or `unmatched`. Each route keeps a ring of one-second slots with counts, status classes, the exact maximum and a log-linear latency histogram; a window snapshot (count, 5xx, request rate, error rate, p50/p95/p99, max, a coarse histogram and status classes) merges the slots on read. The admin API serves snapshots and per-second series over REST and pushes one frame per second over a WebSocket, with slow clients dropped instead of blocking the others. Every endpoint but `/healthz` checks the `Host` header against an allowlist (against DNS rebinding) and requires a bearer token when `CHOKEPOINT_ADMIN_TOKEN` is set; state-changing endpoints and the WebSocket refuse foreign browser origins; upstream URLs with credentials are refused at validation (the proxy would not send them); rules documents are decoded strictly (no YAML aliases, no unknown fields) and size-capped; Compose binds the admin port to loopback. Snapshots and frames cover complete seconds only. Reference: [docs/api.md](api.md).

## Capture and replay

With `CHOKEPOINT_CAPTURE=true` (on in the Compose demo, off by default otherwise) the capture tap records every exchange that reaches forwarding. It wraps the forwarding step: the request body is copied as the forwarding loop reads it and the response as it is written, each into a buffer that keeps the first `CHOKEPOINT_CAPTURE_BODY_LIMIT` bytes (default 64 KiB) and counts the rest, so streamed responses are still flushed chunk by chunk and nothing is buffered in front of the client. The request buffer is sealed before the entry is built, since the transport may still be sending a body the upstream did not wait for; such a body is flagged incomplete. A WebSocket handshake is one entry, recorded when the `101` is relayed; tunnelled bytes are not recorded. Each entry holds method, host, path, query, headers, bodies with their real sizes, status, duration, route, upstream endpoint and error. Header values on the redaction list and credential-like query parameters are masked before the entry is stored, and the path, query and headers share a per-entry budget (`CHOKEPOINT_CAPTURE_HEADER_LIMIT`, default 16 KiB). The store is a ring of `CHOKEPOINT_CAPTURE_CAPACITY` entries (default 1000) in memory, at most about 144 MiB with the defaults; `CHOKEPOINT_CAPTURE_SQLITE` adds persistence to a SQLite file (mode 0600, asynchronous batched writes, failures counted and logged). Filters run outside the store lock with linear-time text search and a time budget per listing, so the explorer cannot stall the data plane. Requests refused before forwarding (`429`, `503` from an open breaker) are counted by the statistics but not captured.

The admin API lists entries with a filter (route, method, status, latency above a threshold, text search), returns one entry, clears the store, diffs the responses of two entries and replays an entry with edits (method, path, query, headers, body). A replay is built in-process and passed to the proxy's own handler, through the whole chain, so the routing table in force decides the upstream and limits, breaker and faults apply; the caller cannot name a host, and absolute URLs are refused. The replay is captured as a new entry linked to the original, and the answer carries the diff of the two responses: status, headers and the body through `internal/jsondiff` (JSON pointer paths for JSON, a bounded line diff otherwise). Redacted header values were never stored, so they are left out of a replay unless the edits supply them. Design: [ADR-0005](adr/0005-capture-and-replay.md); overhead: [benchmark](benchmarks/p4-capture-overhead.md); endpoints: [API](api.md#captures).

## Fault injection

A route's `faults` are compiled with the routing table (recompiled on every reload, so a change applies to the next request while an unchanged limiter and breaker carry over) and drawn independently per request, in order. `delay` holds the request for `ms ± jitter_ms` and then forwards it (a client that leaves during the delay ends it at once, recorded as `499`); `status` answers with a code and body without contacting the upstream; `drop` closes the client connection without an answer, recorded as `444` by the statistics and the capture. The first `status` or `drop` that fires ends the evaluation. Injected answers carry `X-Chokepoint-Fault`, which is removed from upstream responses so only the proxy can set it. A drop hijacks and closes the HTTP/1.1 connection; on a connection that cannot be hijacked (HTTP/2, not served today) the handler would be aborted instead, and the drop would reach the breaker but not the statistics or the capture. The fault stage runs after the breaker, so faults look like the upstream's own behaviour to it: injected `5xx` answers and drops count as failures and can open it, while an open breaker answers `503` before any fault runs. Metric: `chokepoint_faults_injected_total{route,type}`. Reference: [API](api.md#faults).

## Retries and hedging

`retry` and `hedge` act inside the forwarding step, so the limiter, breaker, faults, capture and statistics see one request and one response: the limiter charges the client once, the breaker records the final outcome, the capture records the answer the client got with its number of attempts, and latencies are client-observed. Retries are decided on response headers, never after a byte reached the client; upgrades, streamed request bodies (unknown length or above 64 KiB) and bodies sent with `Expect: 100-continue` are never retried or hedged; other bodies up to 64 KiB are buffered (within a proxy-wide 32 MiB budget) so they can be resent. Idempotent requests (or requests with an `Idempotency-Key`) are retried on any listed condition, others only after a connect error; hedges are sent only for safe requests (GET, HEAD, OPTIONS) without a body, and only in the first attempt round, so a request costs at most `attempts` + `max_extra` upstream requests. Retries and hedges go to another endpoint of the pool when there is one. The retry budget is fed by successful requests only, so when an upstream fails outright retries fall back to the `min_per_second` reserve instead of multiplying its load. A hedge race takes the first non-retryable response headers and cancels the other attempts, each of which releases its own response. `after: p95` follows the p95 of the route's upstream time to response headers over the last 10 s (a separate per-route engine, so `429`s, breaker refusals and fault delays do not count), clamped to [`min_delay`, `max_delay`] and re-read once a second; `max_delay` is used while there are fewer than 50 samples. Budgets carry over a reload when the route and its rule are unchanged. Responses after more than one attempt carry `X-Chokepoint-Attempts`, a marker removed from every upstream response. Metrics: `chokepoint_retries_total{route, reason}`, `chokepoint_hedges_total{route, outcome}` (`won`, `lost`, `cancelled`) and `chokepoint_retry_budget_exhausted_total{route, kind}`. Routes without these rules forward through the unchanged path. Design: [ADR-0008](adr/0008-retry-budgets-and-hedging.md); results: [m7-hedging.md](benchmarks/m7-hedging.md).

## Load generator

`POST /loadgen/runs` starts a scenario: a path on this proxy, method, headers, body, a list of stages and an optional SLO. Open stages send at a constant, linearly ramped or stepped rate; every send has an intended time fixed in advance, and its latency is measured from that time, so a target that stalls cannot make the generator quietly stop asking (coordinated omission). At most `max_in_flight` requests are outstanding; sends due while all slots are busy wait in a bounded queue and keep their intended time, sends that waited longer than the timeout count as timeouts without being sent, and a full queue counts as missed (an error, with no latency). The HTTP client never retries a request, so dropped connections are reported as errors and the target sees exactly the sends the report counts. Closed stages run a fixed, ramped or stepped number of workers with optional think time. Each second keeps counters and two mergeable histograms (latency from the intended time and service time from the actual send, `stats.Histogram`); stage and run summaries merge them, and the SLO evaluation names the first second (with stage and offered rate) at which the chosen percentile crossed the objective and stayed above it. Runs connect to the data-plane listener of this process whatever the URL says, follow no redirects, refuse dot segments and client-address headers, and other targets need the operator's `CHOKEPOINT_LOADGEN_TARGETS` allowlist; the generator is off unless the admin API has a token or `CHOKEPOINT_LOADGEN=true` is explicit; rates, concurrency, duration, timeout and body are capped, one run is active at a time by default and the last 20 reports are kept in memory. Progress of active runs rides on the `/ws` frames. Design: [ADR-0006](adr/0006-coordinated-omission.md); accuracy against a reference tool: [benchmark](benchmarks/p5-loadgen-accuracy.md); acceptance on the degrading upstream: [benchmark](benchmarks/p5-degrading-ramp.md); reference: [API](api.md#load-runs).

## Observability

With `OTEL_EXPORTER_OTLP_ENDPOINT` set, every request gets a server span (route, upstream, attempts, outcome, and the limiter, breaker, fault, retry and hedge decisions as events) and every upstream attempt a client span whose `traceparent` is sent to the upstream; losing hedges end as `cancelled`. Capture entries and log lines carry the trace ID, and request duration samples carry it as an exemplar. Load runs are a span each, with a sample of their requests traced from the generator through the proxy. With the variable empty nothing is created and the hot path is unchanged. Spans, metrics, the Grafana dashboard and the end-to-end check: [observability.md](observability.md).

## Core engineering problems

| Problem | Chosen approach |
|---|---|
| Distributed rate limit with one round trip | Redis Lua sliding-window counter (weighted previous window) |
| Hot reload without dropping requests | Immutable compiled config behind `atomic.Pointer`, swapped whole |
| Percentiles at high RPS | Per-second histograms, mergeable; never store raw samples |
| Cascading failure | Circuit breaker with half-open probing; fail fast with 503 + `Retry-After` |
| Honest load numbers | Open-model generator measuring from intended send time (coordinated omission) |
| Capture leaking secrets | Redaction list, body cap, in-memory by default |
| Retries amplifying an outage | Retry budget fed by successful requests (ratio plus a small reserve) over a rolling window; hedges capped by their own budget |

## Out of scope for the core

Full HTTPS interception, HTTP/2 and gRPC, service mesh features and a web application firewall are not part of the core phases.
