# Architecture

Chokepoint is one reverse proxy core used three ways from one dashboard: as a gateway (routing, rate limiting, circuit breaking, live percentiles, hot-reloaded rules), as an inspector (capture, filter, edit and replay, diff) and as a chaos and load studio (fault injection, load runs, breaking-point reports).

This document describes the target design. The project is in phase P0 (skeleton): the proxy only forwards to a demo upstream, and the components below arrive phase by phase as listed in the [README](../README.md#project-status).

## Components

```mermaid
flowchart LR
  subgraph Clients
    APP["Client traffic"]
    LG["Load generator<br/>(Go, in-process or worker)"]
  end
  subgraph Proxy["Chokepoint proxy (Go)"]
    L["Listener<br/>HTTP/1.1"]
    subgraph Chain["Middleware chain"]
      RT["Router"]
      RL["Rate limiter"]
      CB["Circuit breaker"]
      FI["Fault injector<br/>delay, error, drop"]
      CAP["Capture tap"]
    end
    UP["Upstream pool<br/>keep-alive, timeouts"]
    STATS["Stats engine<br/>histograms per route, 1s buckets"]
    CFG["Config store<br/>atomic.Pointer snapshot"]
  end
  REDIS[("Redis<br/>shared limiter state")]
  CS[("Capture store<br/>ring + SQLite")]
  ADMIN["Admin API<br/>REST + WebSocket"]
  UI["Dashboard (Next.js)"]
  SVC["Demo upstream services<br/>(healthy, slow, flaky, degrading)"]
  OTEL["OTel → Prometheus / Tempo / Grafana"]

  APP --> L
  LG --> L
  L --> RT --> RL --> CB --> FI --> UP --> SVC
  UP --> CAP --> CS
  RL <--> REDIS
  Chain --> STATS
  ADMIN --> CFG
  CFG -. "hot reload" .-> Chain
  STATS -- "1s snapshots" --> ADMIN
  CS --> ADMIN
  ADMIN <-- WS --> UI
  ADMIN --> LG
  Proxy -.-> OTEL
```

The middleware chain runs in a fixed order: an outermost observe stage (status, duration and route of every request, recorded once the rest of the chain is done), route match, then the rate limiter, circuit breaker, fault injector and capture tap slots, and finally the forwarding step. The capture tap wraps the forwarding step, so it sees the upstream response. Since P1 the observe, route match and forward stages are implemented; the four policy slots pass requests through unchanged until their phases plug them in. The proxy exports traces and metrics over OTLP to an OpenTelemetry Collector, which fans out to Prometheus (metrics) and Tempo (traces); Grafana reads both through provisioned data sources and dashboards.

## Critical path: a request through the chain with a hot-reloaded rule

```mermaid
sequenceDiagram
  participant U as Dashboard
  participant A as Admin API
  participant P as Proxy chain
  participant S as Upstream
  U->>A: PUT /rules (v42: /orders limit 100 rps, inject 300ms on 10%)
  A->>A: validate, compile matchers
  A->>P: atomic swap config pointer (in-flight requests keep v41)
  Note over P: new request arrives
  P->>P: route match /orders, take token (Redis Lua, sliding window)
  alt limit exceeded
    P-->>U: 429 counted in stats
  else allowed
    P->>P: breaker closed? inject delay with p=0.1
    P->>S: forward
    S-->>P: response
    P->>P: record latency, capture pair, update breaker window
  end
  P-->>A: 1s stats snapshot (rps, codes, p50/p95/p99)
  A-->>U: WS push → charts move
```

## Packages

The Go module is `github.com/ayberkaarda/chokepoint/engine`. Binaries live under `engine/cmd/`, library code under `engine/internal/`.

| Package | Responsibility |
|---|---|
| `cmd/chokepoint` | Proxy data plane (`:8080`) and admin API (`:8081`) in one process |
| `cmd/upstream` | Demo upstream with `-mode healthy`, `slow` (lognormal latency), `flaky` (error rate knob) or `degrading` (latency grows with concurrency, giving a visible breaking point) |
| `internal/proxy` | `http.Server` and a tuned upstream transport; middleware as `func(Handler) Handler`; the forwarding loop itself, with no third-party proxy library and no `httputil.ReverseProxy` on the core path ([ADR-0001](adr/0001-own-forwarding-loop.md)) |
| `internal/limiter` | `TokenBucket` (lock-free on atomics) and `SlidingWindowCounter` (Redis Lua script, one round trip) |
| `internal/breaker` | Closed / open / half-open state machine with rolling buckets and a half-open probe quota |
| `internal/stats` | Per-route ring of one-second histograms, merged for 1-minute and 5-minute windows |
| `internal/capture` | Bounded ring buffer, body size cap, header redaction list (`Authorization`, `Cookie`), optional SQLite store |
| `internal/loadgen` | Open-model scheduler that fires at intended times and measures from the intended start; closed-model workers; ramp profiles |
| `internal/admin` | REST and WebSocket API, rule versions, run reports |
| `internal/config` | Rule parsing, validation and compilation into an immutable snapshot |
| `internal/telemetry` | OpenTelemetry setup (OTLP/HTTP), disabled cleanly when no endpoint is configured |

The dashboard in `web/` (Next.js) is planned to hold the traffic sparkline wall, per-route histograms, a rule editor validated against a JSON schema, a capture table with a filter language, a replay drawer with a diff view, and the load run page.

## Rule model

Rules are a versioned document (YAML or JSON). A new version is validated and compiled as a whole, then swapped in atomically.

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
```

- `match` selects a route by path prefix and methods.
- `rate_limit` picks the algorithm (`token_bucket` locally or `sliding_window` in Redis), the limit, the window and the key the limit is counted per.
- `breaker` opens when the error rate over the rolling window crosses `error_rate` after at least `min_requests`, stays open for `open_for`, then lets a quota of probes through half-open.
- `faults` are applied in order, each with its own probability.

The default rules file for the Compose stack is `deploy/chokepoint/rules.yaml`.

## Core engineering problems

| Problem | Chosen approach |
|---|---|
| Distributed rate limit with one round trip | Redis Lua sliding-window counter (weighted previous window) |
| Hot reload without dropping requests | Immutable compiled config behind `atomic.Pointer`, swapped whole |
| Percentiles at high RPS | Per-second histograms, mergeable; never store raw samples |
| Cascading failure | Circuit breaker with half-open probing; fail fast with 503 + `Retry-After` |
| Honest load numbers | Open-model generator measuring from intended send time (coordinated omission) |
| Capture leaking secrets | Redaction list, body cap, in-memory by default |

## Out of scope for the core

Full HTTPS interception, HTTP/2 and gRPC, service mesh features and a web application firewall are not part of the core phases.
