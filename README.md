<div align="center">

# Chokepoint

**A reverse proxy, rate limiter and load generator written in Go from the HTTP layer up, driven from one dashboard to throttle, break and replay traffic and to show exactly where a service falls over.**

English | [Türkçe](README.tr.md)

[![CI](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml/badge.svg)](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

<img src="docs/images/demo.gif" alt="Chokepoint demo: the traffic wall with live routes, a rule change that injects latency, a circuit breaker opening and closing, a captured request replayed with a diff, and a load ramp marking its breaking point" width="900">

</div>

Chokepoint is one proxy core used three ways: as a **gateway** (routing, rate limits shared across replicas, circuit breakers, retries and hedging, live percentiles, rules changed at runtime), as an **inspector** (capture, filter, edit and replay, diff) and as a **chaos and load studio** (fault injection, open- and closed-model load runs, breaking-point reports). Every request is traced through the proxy to the upstream with OpenTelemetry, and the Next.js dashboard drives all of it through the admin API.

**Worth a look:**

- **Its own forwarding loop, not `httputil.ReverseProxy`.** The core path is written directly on `net/http`: a tuned upstream transport with connection pooling and timeouts, hop-by-hop header removal, `X-Forwarded-*`, streamed bodies, WebSocket passthrough and middleware as plain `func(Handler) Handler`, so every step of a request is visible and measurable. It adds **+0.25 ms at p50 and +0.62 ms at p99** ([ADR-0001](docs/adr/0001-own-forwarding-loop.md), [benchmark](docs/benchmarks/p1-forwarding.md)).
- **A distributed rate limit in one Redis round trip.** The shared limiter is a sliding-window counter that weights the previous window, run as one Lua script on the Redis clock, so replicas share one limit without a read-modify-write race: two replicas sharing 100 req/s admitted **100.00 req/s** under 400 req/s of load ([ADR-0003](docs/adr/0003-sliding-window-rate-limit.md)). If Redis fails, each replica falls back to a local token bucket, never to "unlimited".
- **Rules reloaded without dropping a request.** A rule change is validated and compiled into an immutable snapshot that replaces the old one whole behind an `atomic.Pointer`; limiter and breaker state carry over for unchanged routes. 1999 rule changes under 2000 req/s produced **0 5xx** ([ADR-0004](docs/adr/0004-versioned-rules-hot-reload.md)).
- **Load numbers that do not lie.** The open-model generator fires each request at its intended time and measures latency from that intended start, which corrects coordinated omission; it holds its rate within 0.01% of vegeta's and finds the knee of a degrading service automatically ([ADR-0006](docs/adr/0006-coordinated-omission.md), [ADR-0007](docs/adr/0007-breaking-point-detection.md)).
- **Tail latency cut by hedging, inside a budget.** A hedged copy after the route's p95 brings p99 from **301 ms to 23 ms** for 5% extra upstream load; retries are capped by a budget fed by successful requests, so a dead upstream gets +2.9% load instead of +200% ([ADR-0008](docs/adr/0008-retry-budgets-and-hedging.md)).
- **Every decision visible in a trace.** One server span per request carries the route, upstream, attempts and outcome, with the limiter, breaker, fault, retry and hedge decisions as events; each upstream attempt is a child span (losing hedges marked `cancelled`) whose `traceparent` reaches the upstream. With tracing off, nothing is created at all ([observability](docs/observability.md)).
- **Captures that do not leak secrets.** Request/response pairs live in a bounded ring with a body cap and a redaction list applied before anything is stored; a replay always goes through the proxy's own routing table, never to a host the caller names ([ADR-0005](docs/adr/0005-capture-and-replay.md)).

## Demo

<img src="docs/images/demo.gif" alt="Chokepoint demo recording" width="900">

The recording follows the 60-second demo script on the Compose stack:

1. **Traffic wall:** routes flowing, p99 lines steady.
2. **Edit a rule live:** inject 300 ms on 10% of `/orders`; its latency histogram grows a second hump within a second.
3. **Make `flaky` fail:** the breaker of `/payments` opens (the card turns red), half-open probes go through, it closes again.
4. **Replay:** pick a captured request, change a field, replay it, read the diff.
5. **Load run:** a ramp against `degrading`; the report marks where p99 crosses the SLO and the breaking point.

## Features

- **Gateway mode.** Longest-prefix routing at path segment boundaries (`/orders` matches `/orders/1`, not `/orderszzz`) with optional methods; round-robin over an upstream's endpoints; per-route upstream inactivity timeout (`504`) and request body idle timeout (`408`); paths with dot segments refused with `400`; streamed and chunked responses, trailers and WebSocket passthrough; graceful drain on shutdown. Rate limiting with a lock-free local token bucket or a Redis sliding window shared by all replicas, keyed per route, client IP or header (`429` with `Retry-After` and `X-RateLimit-*`). A circuit breaker per route (closed, open, half-open with a probe quota; `503` with `Retry-After` while open, the upstream not contacted). Budgeted retries (on connect errors or chosen 5xx statuses, only where safe) and hedged requests after a latency percentile ([API](docs/api.md#retries-and-hedging)). Live per-route statistics (request rate, status codes, p50/p95/p99 from one-second histograms) over REST and a one-frame-per-second WebSocket. Versioned rules changed at runtime with history, rollback, optimistic concurrency and a JSON Schema for editors ([API](docs/api.md)).
- **Inspect mode.** Capture of request/response pairs (bounded in-memory ring, optional SQLite, capped bodies, redacted credential headers and query parameters, streaming unchanged), a filter language (route, path, method, host, upstream, status or class, latency, text, negation), edit and replay through the proxy's own chain, and a diff of two responses: status, headers, and the body as a structural JSON diff with JSON-pointer paths or a line diff ([API](docs/api.md#captures)). Each capture carries the `trace_id` of its trace.
- **Chaos/Load mode.** Faults by rule (delay with jitter, error status, dropped connection, each with a probability), load runs with open and closed models, constant rates, linear ramps and steps, and a run report with offered and achieved rate, goodput, error rate, missed sends and the latency distribution over time; the report marks where p99 crosses the SLO, the knee of goodput against offered rate and the highest rate sustained within the SLO. Two runs compare side by side as JSON or a self-contained HTML report ([API](docs/api.md#load-runs)).
- **Observability.** OpenTelemetry traces and metrics over OTLP to a Collector, Prometheus and Tempo; a provisioned Grafana dashboard for every proxy metric with exemplars that open the trace behind a latency sample; structured JSON logs with `trace_id` ([observability](docs/observability.md)).
- **Dashboard.** A Next.js app over the admin API: a live traffic wall, per-route latency histograms with limiter and breaker state, a rule editor validated against the rules' JSON Schema, a capture explorer with replay and diff, and the load run view.

## Screens

### Traffic wall

One card per route with a live request-rate sparkline, the status code mix and p50/p95/p99 lines.

<img src="docs/images/screens/01-traffic-wall.png" alt="Traffic wall: one card per route with request rate, status codes and latency percentiles" width="900">

### Route detail

The latency histogram of one route over a sliding window, with its limiter and breaker state.

<img src="docs/images/screens/02-route-detail.png" alt="Route detail: latency histogram, percentiles, limiter and breaker state of one route" width="900">

### Rule editor

The versioned rule set edited against its JSON Schema, validated before the atomic swap, with history and rollback.

<img src="docs/images/screens/03-rule-editor.png" alt="Rule editor: the rule set in a schema-aware editor with validation and version history" width="900">

### Capture explorer

Captured request/response pairs with the filter language over route, status, latency and text.

<img src="docs/images/screens/04-capture-explorer.png" alt="Capture explorer: a filtered table of captured exchanges" width="900">

### Replay and diff

A captured request edited and replayed, with a JSON diff of the original and the new response.

<img src="docs/images/screens/05-replay-diff.png" alt="Replay and diff: an edited request replayed and the structural diff of both responses" width="900">

### Load run

A ramp against the degrading upstream: offered and achieved rate, errors and p99 over time, with the SLO crossing and the breaking point marked.

<img src="docs/images/screens/06-load-run.png" alt="Load run: rate, errors and p99 over a ramp with the SLO crossing and breaking point marked" width="900">

## Architecture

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

The chain runs in this order: observe (outermost: records status, duration and route once the rest is done, and owns the request's server span), route match, rate limiter, circuit breaker, capture tap, fault injector and forwarding. The capture tap wraps the faults and forwarding, so injected answers are captured too; the breaker sits outside the faults, so an injected 5xx counts as a failure. Retries and hedges happen inside forwarding: the stages around it see one request and one response. A rule change is validated, compiled and swapped in whole; the load generator runs in the same process and sends to the data plane like any client.

A request through the chain while a rule is hot-reloaded:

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

Packages, the rule model and the core engineering problems are in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md); traces, metrics and the Grafana dashboard in [docs/observability.md](docs/observability.md).

## Tech stack

| Component | Path | Stack |
|---|---|---|
| engine | [`engine`](engine) | Go 1.26 module: `cmd/chokepoint` (proxy data plane, admin API, load generator), `cmd/upstream` (demo upstream with `healthy`, `slow`, `flaky`, `degrading` and `tail` modes), `cmd/bench` (load driver for the benchmarks); `log/slog` JSON logs, OpenTelemetry over OTLP/HTTP, Redis, pure-Go SQLite |
| web | [`web`](web) | Next.js (App Router, standalone output), TypeScript strict, pnpm, ESLint, Prettier, Vitest, Playwright |
| deploy | [`deploy`](deploy) | Docker Compose: proxy, Redis, five demo upstreams, web, OpenTelemetry Collector, Prometheus, Tempo, Grafana with provisioned data sources and dashboard |
| CI | [`.github/workflows`](.github/workflows) | GitHub Actions: engine, web, image build and Compose smoke jobs on every pull request; benchmarks on demand and weekly |

## Run it in one command

Requirements: Docker with Compose v2. Nothing else is needed on the host, and no external API keys.

```sh
git clone https://github.com/ayberkaarda/Chokepoint.git
cd Chokepoint
docker compose -f deploy/docker-compose.yml up --build
```

Every service has a healthcheck, and dependents wait for their dependencies to be healthy. Then open the dashboard at <http://localhost:3000> and Grafana at <http://localhost:3001> (dashboard **Chokepoint overview**), and send requests through the proxy:

```sh
curl -i http://localhost:8080/orders
scripts/smoke.sh         # every health endpoint and one proxied request
scripts/demo-p4.sh       # capture, filter, replay with an edit, diff
scripts/demo-p5.sh       # a load ramp against the degrading upstream and its breaking point
scripts/trace-check.sh   # a request traced to Tempo, the Grafana dashboard, exemplars
```

The data plane on `:8080` routes by [`deploy/chokepoint/rules.yaml`](deploy/chokepoint/rules.yaml): `/orders` to `upstream-healthy` (100 req/s per `X-Api-Key`, shared in Redis), `/search` to `upstream-slow`, `/payments` to `upstream-flaky` (about 20% of answers are `500` on purpose, so its breaker opens under steady traffic), `/reports` to `upstream-degrading` (latency grows with concurrency), `/catalog` to `upstream-tail` (2% of answers take 300 ms; hedged after the route's p95, with budgeted retries), `/limited` (five requests per 10 s per client IP) and everything else to `upstream-healthy`.

| Service (compose name) | Host port | Health |
|---|---|---|
| `proxy` data plane | 8080 | `GET /healthz` on the admin port |
| `proxy` admin API ([reference](docs/api.md)), loopback only | 8081 | `GET /healthz` → 200 `{"status":"ok"}` |
| `web` (dashboard), loopback only | 3000 | `GET /api/health` → 200 |
| `grafana`, loopback only | 3001 (container 3000) | `GET /api/health` |
| `prometheus` | 9090 | `GET /-/ready` |
| `tempo` | 3200 | `GET /ready` |
| `otel-collector` | 4317 (gRPC), 4318 (HTTP), 13133 (health) | `GET :13133/` |
| `redis`, password required | 6379 | `redis-cli ping` (with `REDISCLI_AUTH`) |
| `upstream-healthy`, `-slow`, `-flaky`, `-degrading`, `-tail` | 9001 to 9005 | `GET /healthz` |

Every port except the data plane is published on loopback only. Grafana lets anonymous visitors in as Viewer for the local demo (a Viewer can read every trace and metric, including paths and client addresses); its admin password comes from `GRAFANA_ADMIN_PASSWORD` or is generated at random on every start. Redis requires a password: `REDIS_PASSWORD` when set, otherwise a random one generated on the first start and kept in the `redis-auth` volume, which only Redis and the proxy mount (`docker compose -f deploy/docker-compose.yml exec redis cat /run/redis-auth/password` shows it; `down -v` discards it). Before publishing Grafana or the dashboard beyond loopback, set `CHOKEPOINT_ADMIN_TOKEN`, `GF_AUTH_ANONYMOUS_ENABLED=false` and `GF_AUTH_DISABLE_LOGIN_FORM=false`, and put an authenticating proxy in front.

## Building from source

Requirements: Go 1.26 or later, Node.js 22 with pnpm, and Docker for the images. Run each block from the repository root.

**Engine.** Start the demo upstreams, each in its own terminal:

```sh
cd engine
go build ./...
go run ./cmd/upstream -mode healthy   -listen :9001
go run ./cmd/upstream -mode slow      -listen :9002
go run ./cmd/upstream -mode flaky     -listen :9003
go run ./cmd/upstream -mode degrading -listen :9004
go run ./cmd/upstream -mode tail      -listen :9005
```

The Compose rules file names the upstreams by their container host names, which the host cannot resolve. Write a local copy that points at `localhost` and start the proxy with it:

```sh
cd engine
sed 's#//upstream-[a-z]*:#//localhost:#' ../deploy/chokepoint/rules.yaml > "${TMPDIR:-/tmp}/chokepoint-rules.yaml"
go run ./cmd/chokepoint -config "${TMPDIR:-/tmp}/chokepoint-rules.yaml"   # proxy on :8080, admin API on 127.0.0.1:8081
curl -i http://localhost:8080/orders
```

Without a rules file the proxy starts with no routes and answers every request with `404 no route`; `-fallback-upstream http://localhost:9001` (or `CHOKEPOINT_FALLBACK_UPSTREAM`) sends unmatched requests to one upstream instead.

**Web and images:**

```sh
cd web
pnpm install
pnpm build
cd ..
docker build -t chokepoint-engine engine
docker build -t chokepoint-web web
```

### Configuration

The proxy reads flags or the environment (`chokepoint -h` lists every flag):

| Area | Variables |
|---|---|
| Listeners and rules | `CHOKEPOINT_LISTEN` (`:8080`), `CHOKEPOINT_ADMIN_LISTEN` (`127.0.0.1:8081`; another address needs a token or `CHOKEPOINT_ADMIN_INSECURE=true`), `CHOKEPOINT_CONFIG` (`/etc/chokepoint/rules.yaml`, re-read on `SIGHUP`), `CHOKEPOINT_FALLBACK_UPSTREAM`, `CHOKEPOINT_UPSTREAM_TIMEOUT`, `CHOKEPOINT_BODY_TIMEOUT`, `CHOKEPOINT_SHUTDOWN_GRACE` |
| Admin API | `CHOKEPOINT_ADMIN_TOKEN` (environment only: a bearer token on every endpoint but `/healthz`), `CHOKEPOINT_ADMIN_INSECURE` (allow an admin API without a token on a non-loopback address), `CHOKEPOINT_ADMIN_HOSTS` (Host allowlist against DNS rebinding), `CHOKEPOINT_ADMIN_ORIGINS`, `CHOKEPOINT_RULES_HISTORY`, `CHOKEPOINT_ADMIN_WS_MAX_CLIENTS` |
| Redis | `REDIS_ADDR` (empty: sliding windows enforced per replica), `REDIS_USERNAME`, `REDIS_PASSWORD`, `REDIS_TLS`, `CHOKEPOINT_REDIS_TIMEOUT`, `CHOKEPOINT_REDIS_POOL_SIZE` |
| Capture | `CHOKEPOINT_CAPTURE` (off by default, on in Compose), `CHOKEPOINT_CAPTURE_CAPACITY` (1000), `CHOKEPOINT_CAPTURE_BODY_LIMIT` (65536), `CHOKEPOINT_CAPTURE_HEADER_LIMIT` (16384), `CHOKEPOINT_CAPTURE_SQLITE` (a file to persist to; in Compose add `-f deploy/docker-compose.capture-sqlite.yml`), `CHOKEPOINT_CAPTURE_REDACT`, `CHOKEPOINT_CAPTURE_REDACT_QUERY` |
| Load generator | `CHOKEPOINT_LOADGEN` (`auto`: on only with an admin token; Compose sets `true` with the admin port on loopback), `CHOKEPOINT_LOADGEN_TARGETS`, `CHOKEPOINT_LOADGEN_MAX_RPS` (5000), `_MAX_CONCURRENCY` (1000), `_MAX_DURATION` (10m), `_MAX_RUNS` (1), `_HISTORY` (20) |
| Telemetry | `OTEL_EXPORTER_OTLP_ENDPOINT` (empty: tracing and metric export off), `OTEL_SERVICE_NAME`, `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` (default: every request traced), `LOG_LEVEL` |

With capture on and no admin token, as in the Compose demo, anything that can reach the admin address can read the captures: set `CHOKEPOINT_ADMIN_TOKEN` when the traffic matters. The dashboard reaches the admin API through `CHOKEPOINT_ADMIN_URL` and the same token.

The dashboard (`web`) reads its own environment:

| Variable | Meaning |
|---|---|
| `CHOKEPOINT_ADMIN_URL` | Admin API address (`http://127.0.0.1:8081`; `http://proxy:8081` in the image) |
| `CHOKEPOINT_ADMIN_TOKEN` | Added server-side to every admin call, never sent to the browser. Withheld, with an error in the log, while the server listens beyond loopback and neither `CHOKEPOINT_WEB_HOSTS` nor `CHOKEPOINT_WEB_ORIGINS` is set: the dashboard's own checks stop browsers, not programs that send `Host: localhost` |
| `HOSTNAME`, `PORT` | Listen address and port. `pnpm start` and `pnpm dev` listen on `127.0.0.1` unless `-H` names another address; the standalone server and the image listen on `0.0.0.0` |
| `CHOKEPOINT_WEB_HOSTS` | Host names answered besides `localhost`, `127.0.0.1` and `::1` (`*.example.com` patterns allowed; `*`, single-label and public-suffix wildcards are refused) |
| `CHOKEPOINT_WEB_ORIGINS` | Public origins browsers use behind a reverse proxy that rewrites `Host` |
| `CHOKEPOINT_WEB_IN_CONTAINER` | Set to `1` by the image: in a container the port mapping decides who can reach the server, so the loopback condition above does not apply. Compose publishes `127.0.0.1:3000` only |
| `CHOKEPOINT_PROMETHEUS_URL` | Optional: limiter, fault, breaker, retry and hedge figures on the flow canvas |
| `CHOKEPOINT_PROXY_URL` | The data-plane address "Copy as curl" targets (never the captured `Host`) |

Relayed admin reads need `Sec-Fetch-Site: same-origin` or `none`; a client that sends no `Sec-Fetch-Site` is served on a loopback `Host` only. Writes need a same-origin request with a JSON body. "Copy as curl" offers a bash command (sh, bash, zsh) and a PowerShell command (`curl.exe`); neither is meant for cmd.exe.

## Testing and quality gates

| Gate | Command | What it runs |
|---|---|---|
| Go format | `gofmt -l engine` | Fails when any Go file is not formatted |
| Go lint | `golangci-lint run ./...` (in `engine`) | The linters configured for the module |
| Go tests | `go test -race ./...` (in `engine`) | Unit, property and fuzz-seed tests with the race detector and `goleak` |
| web lint | `pnpm lint` and `pnpm format:check` (in `web`) | ESLint and Prettier |
| web types | `pnpm typecheck` (in `web`) | `tsc --noEmit`, strict |
| web tests | `pnpm test` (in `web`) | Vitest component tests |
| web build | `pnpm build` (in `web`) | Next.js production build |
| smoke | `docker compose -f deploy/docker-compose.yml up -d --build --wait`, then the scripts below | The whole stack end to end |

The limiters have property tests over seeded random arrival patterns ("never admits more than limit plus burst in any window"); the Redis tests run against a real Redis named by `CHOKEPOINT_TEST_REDIS` (CI starts one) and are skipped when it is unset. The retry budget, breaking-point detection and the JSON diff have property or fuzz tests; the rule set's JSON Schema is generated from the rule model and a test fails when they drift.

### CI

Pull requests and pushes to `main` run `ci.yml`: `engine` (gofmt check, golangci-lint, `go test -race ./...` with Redis), `web` (install, lint, format check, typecheck, tests, build), `images` (Docker build of the engine and web images) and `smoke` (the Compose stack up with `--wait`, then `scripts/smoke.sh`, the capture and replay demo, a 15 s load ramp that must report its SLO crossing, and `scripts/trace-check.sh`, which follows one request through the proxy to the upstream in Tempo, checks every Grafana panel query and the exemplars in Prometheus). A pull request is merged only when CI is green. Benchmarks run in the separate `bench` workflow, on demand and weekly, never as a pull request gate, and upload their result files.

## Benchmarks

Recorded with the scripts in [`scripts/`](scripts) on one development machine: AMD Ryzen 5 7600 (6 cores, 12 threads), Linux 6.18 (WSL2, x86_64) in containers with 12 CPUs visible, Go 1.24.13. Load generator, proxy and upstreams share the machine, so the numbers compare configurations; they are not capacity claims. Method and caveats: [ADR-0002](docs/adr/0002-benchmark-methodology.md); every result file with its date and command: [docs/benchmarks](docs/benchmarks/README.md).

| What | Result | Details |
|---|---|---|
| Proxy overhead, added latency (zero-latency upstream, 8 connections) | p50 **+0.250 ms**, p99 **+0.623 ms** | [P1 forwarding](docs/benchmarks/p1-forwarding.md) |
| Throughput vs direct, 2 ms upstream, 64 connections (gate ≤ 15%) | **12.9%** lower (20,690 vs 23,752 req/s): PASS | [P1 forwarding](docs/benchmarks/p1-forwarding.md) |
| Max throughput per core (proxy at `GOMAXPROCS=1`) | **14,451 req/s** | [P1 forwarding](docs/benchmarks/p1-forwarding.md) |
| Tracing cost (P1 gate, every request traced and exported) | tracing off: no measurable cost (P1 gate 12.0% and 10.4%: PASS); every request traced: **4 to 18 points** more throughput overhead (18.8% to 28.8% below direct), **20% to 27%** less per core, p99 +1.0 to +1.2 ms | [P6 tracing overhead](docs/benchmarks/p6-tracing-overhead.md) |
| Limiter accuracy, two replicas sharing 100 req/s in Redis (gate ±5%) | **100.00 req/s** even arrivals, **99.97 req/s** Poisson: PASS | [P2 limiter accuracy](docs/benchmarks/p2-limiter-accuracy.md) |
| Hot reload under 2000 req/s (gate: zero 5xx) | 80,000 of 80,000 answered 200 with 159 and with 1999 rule changes: PASS | [P3 hot reload](docs/benchmarks/p3-hot-reload.md) |
| Capture overhead (P1 gate with every request captured) | **12.8%** in memory, 12.5% with SQLite, against 12.1% with capture off: PASS | [P4 capture overhead](docs/benchmarks/p4-capture-overhead.md) |
| Load generator against vegeta v12.12.0 at 500 to 5000 req/s | rate within **0.01%**, service-time p50/p90/p99 within about **1%** | [P5 load generator accuracy](docs/benchmarks/p5-loadgen-accuracy.md) |
| Breaking point of the degrading upstream (ramp 50 to 800 req/s) | p99 crosses 250 ms at **378 req/s** offered; knee 378 req/s, highest sustained within the SLO 341 req/s | [P5 degrading ramp](docs/benchmarks/p5-degrading-ramp.md) |
| Hedging after p95 against a 2% / 300 ms tail | p99 **301 → 23 ms**, p99.9 **302 → 24 ms** for **+5.0%** upstream load | [M7 hedging](docs/benchmarks/m7-hedging.md) |
| Retries against a dead upstream | **+2.9%** upstream load with the budget, +200% without | [M7 hedging](docs/benchmarks/m7-hedging.md) |

![Latency by percentile with and without hedging](docs/benchmarks/m7-hedging.svg)

The zero-latency throughput ratio (42% in the P1 table) mostly measures the extra network hop, not proxy cost: with an upstream that does no work every proxied request crosses two connections where the direct call crosses one. The gate therefore uses an upstream with a 2 ms service time, and the zero-latency figure is published so the cost of the hop stays visible.

**Reproduce:** `scripts/bench-p1.sh` (add `OTLP_ENDPOINT` for the traced run), `scripts/bench-p2-limiter.sh`, `scripts/bench-p3-reload.sh`, `scripts/bench-p4-capture.sh`, `scripts/bench-p5-loadgen.sh`, `scripts/demo-p5.sh --compose` and `scripts/bench-m7.sh`, from the repository root. Each rewrites its result file and exits non-zero when its gate fails. The `bench` workflow runs P1 (with and without tracing), P2, P3 and the P5 ramp weekly.

## Design decisions

| ADR | Decision |
|---|---|
| [0001](docs/adr/0001-own-forwarding-loop.md) | Own forwarding loop on `net/http` instead of `httputil.ReverseProxy` |
| [0002](docs/adr/0002-benchmark-methodology.md) | Benchmark methodology: the overhead gate uses an upstream with real service time |
| [0003](docs/adr/0003-sliding-window-rate-limit.md) | Weighted sliding-window counter in Redis, one Lua round trip, local fallback |
| [0004](docs/adr/0004-versioned-rules-hot-reload.md) | Versioned rules swapped atomically, state carried over for unchanged routes |
| [0005](docs/adr/0005-capture-and-replay.md) | Capture with redaction before storage, replay only through the proxy's own chain |
| [0006](docs/adr/0006-coordinated-omission.md) | Open-model load measured from the intended send time (coordinated omission) |
| [0007](docs/adr/0007-breaking-point-detection.md) | Breaking point as the knee of goodput against offered rate |
| [0008](docs/adr/0008-retry-budgets-and-hedging.md) | Retry budgets fed by successes, hedging after a latency percentile |

## Project status

| Phase | Scope | Status |
|---|---|---|
| P0 | Skeleton: Go module, Next.js dashboard shell, Compose stack with demo upstreams and observability, CI | Done |
| P1 | Forwarding core: listener, router, upstream pool, timeouts, streaming, header hygiene, graceful shutdown | Done |
| P2 | Limiters and breaker: token bucket, Redis sliding window, circuit breaker, property tests | Done |
| P3 | Stats and admin: per-route stats engine, admin REST and WebSocket, versioned rules with hot reload | Done |
| P4 | Capture and replay: capture ring, filters, edit and replay, response diff | Done |
| P5 | Fault injection and load generator: delay, status and drop faults, open and closed models, ramps, run reports | Done |
| P6 | Dashboard and observability: traffic wall, histograms, rule editor, load run view, traces through the proxy, Grafana dashboard, demo recording, benchmarks | Done |
| M3 | Breaking-point detection: knee of goodput, maximum sustainable rate within the SLO | Done |
| M4 | Comparative reports: two load runs side by side, JSON and self-contained HTML | Done |
| M7 | Retry budgets and hedging: budgeted retries, hedged requests after the route's p95, tail latency benchmark | Done |

The current phase, open pull request, last CI result and next step are tracked in [docs/STATUS.md](docs/STATUS.md).

### Known limitations

- **One process per replica:** rule versions, load run reports and in-memory captures live in the process; changes made through the admin API are lost on restart and apply to the replica that received them. Load runs share the proxy's CPU.
- **What is not captured:** requests refused by the limiter or breaker are counted and traced but not captured; redaction covers headers and query parameters, not bodies or paths.
- **HTTP/1.1 only:** HTTP/2, gRPC and HTTPS interception are out of the core scope.
- **Benchmarks from one machine:** the numbers compare configurations on a development machine where load, proxy and upstreams share the CPUs.

## Project structure

```text
Chokepoint/
├── engine/                Go module: cmd/chokepoint (proxy, admin API, load generator), cmd/upstream, cmd/bench, internal/ packages
├── web/                   Next.js dashboard
├── deploy/
│   ├── docker-compose.yml One-command stack
│   ├── chokepoint/        Default rules file
│   ├── bench/             Compose files and rules for the benchmarks
│   └── observability/     OpenTelemetry Collector, Prometheus, Tempo, Grafana provisioning and dashboard
├── scripts/               Smoke test, demos, trace check, benchmarks, link check
├── docs/                  Architecture, API, observability, ADRs, benchmarks, status, images
└── .github/workflows/     CI and benchmarks
```

## Documentation

| Document | Contents |
|---|---|
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Component and request sequence diagrams, packages, rule model, core engineering problems |
| [docs/api.md](docs/api.md) | Admin API: rules, schema, versions, rollback, statistics, WebSocket stream, captures, replay and diff, faults, retries and hedging, load runs, authentication |
| [docs/observability.md](docs/observability.md) | Traces (spans, attributes, events, outcomes), metrics, the Grafana dashboard, the end-to-end trace check |
| [docs/adr/](docs/adr/) | Architecture decision records 0001 to 0008 (see [Design decisions](#design-decisions)) |
| [docs/benchmarks/](docs/benchmarks/README.md) | Every recorded benchmark with its method, date and command |
| [docs/STATUS.md](docs/STATUS.md) | Current phase, open pull request, last CI result, next step, what each phase delivered |

## License

Released under the [MIT License](LICENSE).
