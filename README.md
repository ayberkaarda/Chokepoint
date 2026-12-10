<div align="center">

# Chokepoint

**A reverse proxy, rate limiter and load generator written in Go from the HTTP layer up, driven from one dashboard to throttle, break and replay traffic and to show exactly where a service falls over.**

English | [Türkçe](README.tr.md)

[![CI](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml/badge.svg)](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

<img src="docs/images/design/01-traffic-wall.png" alt="Design mockup of the Chokepoint traffic wall: one card per route with a live request-rate sparkline, status code mix and p50/p95/p99 latency lines" width="900">

</div>

> **Pre-release.** Phases P0 (skeleton), P1 (forwarding core), P2 (limiters and breaker), P3 (stats and admin), P4 (capture and replay) and P5 (fault injection and load generator) are done: the Go module, the Next.js dashboard shell, the Docker Compose stack with demo upstreams and observability, CI, the proxy's own forwarding loop with routing, upstream pools, timeouts, streaming, WebSocket passthrough and graceful shutdown, per-route rate limiting and circuit breaking, per-route latency statistics, the admin API with versioned, hot-reloaded rules, capture with filtering, edit and replay, and response diffs, fault injection by rule, and load runs with coordinated-omission-corrected reports. Everything else described below as a mode or a feature is planned per phase and is not built yet. The images are design mockups. See [Project status](#project-status).

**Worth a look:**

- **Its own forwarding loop, not `httputil.ReverseProxy`.** The core path is written directly on `net/http`: a tuned upstream transport with connection pooling and timeouts, hop-by-hop header removal, `X-Forwarded-*`, streamed bodies, and middleware as plain `func(Handler) Handler`, so every step of a request is visible and measurable ([ADR-0001](docs/adr/0001-own-forwarding-loop.md)).
- **A distributed rate limit in one Redis round trip.** The shared limiter is a sliding-window counter that weights the previous window, executed as a single Lua script, so several proxy replicas can share one limit without a read-modify-write race. A lock-free token bucket on atomics covers the local case.
- **Rules reloaded without dropping a request.** A rule change is validated and compiled into an immutable snapshot that replaces the old one whole behind an `atomic.Pointer`: requests already in flight finish on the version they started with, new requests see the new one.
- **Percentiles without raw samples.** Each route keeps a ring of one-second histograms that merge into 1-minute and 5-minute windows, so p50/p95/p99 stay cheap at high request rates and the dashboard gets a fresh snapshot every second.
- **Load numbers that do not lie.** The open-model load generator fires each request at its intended time and measures latency from that intended start, which corrects coordinated omission; a closed model with fixed concurrency and ramp profiles sits next to it.
- **Captures that do not leak secrets.** The capture tap keeps request/response pairs in a bounded in-memory ring with a body size cap and a redaction list (`Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key` and more) applied before anything is stored; a replay always goes through the proxy's own routing table, never to a host the caller names.

## Demo

The recording arrives in P6.

## Features

All three modes share one proxy core and one dashboard. The forwarding core under them is built (P1); the gateway features (P2, P3), inspect mode (P4) and the chaos/load engine (P5) are built, and their dashboard views come in P6; the phase that delivers each part is listed in [Project status](#project-status).

- **Gateway mode.** Built: longest-prefix routing matched at path segment boundaries (`/orders` matches `/orders/1`, not `/orderszzz`) with optional methods, round-robin over an upstream's endpoints, per-route upstream inactivity timeout (`504`) and request body idle timeout (`408`), paths with dot segments refused with `400`, streamed and chunked responses, WebSocket passthrough, and graceful drain on shutdown; rate limiting with a lock-free local token bucket or a Redis sliding window shared by all replicas, keyed per route, client IP or header (`429` with `Retry-After` and `X-RateLimit-*`; if Redis is unavailable each replica enforces the limit locally); a circuit breaker per route (closed, open, half-open with a probe quota, `503` with `Retry-After` when open, the upstream not contacted); live per-route statistics (request rate, 5xx rate, p50/p95/p99 from one-second histograms) over REST and a one-frame-per-second WebSocket; versioned rules changed at runtime through the admin API without a restart or a failed request, with history, rollback and optimistic concurrency ([API](docs/api.md)); per-route retries capped by a budget (a share of successful requests plus a small reserve, so a failing upstream is not flooded) and hedged requests sent after the route's p95, which cut the tail latency for a few percent of extra load ([API](docs/api.md#retries-and-hedging), [ADR-0008](docs/adr/0008-retry-budgets-and-hedging.md), [results and tail latency chart](docs/benchmarks/m7-hedging.md), [chart](docs/benchmarks/m7-hedging.svg); the live dashboard chart comes in P6).
- **Inspect mode.** Built: capture of request/response pairs (bounded in-memory ring, optional SQLite, capped bodies, redacted credential headers, streaming unchanged), a filter language over the captures (route, path, method, host, upstream, status or status class, latency above a threshold, text search, negation), edit and replay of a captured request through the proxy's own chain (method, path, query, headers, body), and a diff of two responses: status, headers, and the body as a structural JSON diff with JSON-pointer paths or a line diff ([API](docs/api.md#captures), [ADR-0005](docs/adr/0005-capture-and-replay.md)).
- **Chaos/Load mode.** Built: fault injection by rule (delay, error status, dropped connection, each with a probability), load runs against a target with open and closed models and ramps, and a run report with request rate, error rate and the latency distribution over time, marking where p99 crosses the SLO and where the breaking point is (the knee of goodput against offered rate and the highest rate sustained within the SLO, [ADR-0007](docs/adr/0007-breaking-point-detection.md)); latency is measured from each request's intended send time ([ADR-0006](docs/adr/0006-coordinated-omission.md)), and runs are started, followed, stopped and compared side by side (JSON, or a self-contained HTML report with inline charts) through the [admin API](docs/api.md#load-runs). The dashboard view of load runs comes in P6.

## Architecture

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

A request passes the chain in this order: route match, rate limit, circuit breaker, capture, fault injection, upstream (capture sits before faults so injected answers are recorded too). The admin API validates a rule change, compiles it and swaps the config pointer; the stats engine pushes a one-second snapshot through the admin API to the dashboard over WebSocket. The request sequence with a hot-reloaded rule, the package layout, the rule model and the core engineering problems are in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Design preview

These are design mockups of the planned dashboard; real screenshots replace them as the phases land.

### Traffic wall

One card per route with a live request-rate sparkline, the status code mix and p50/p95/p99 lines.

<img src="docs/images/design/01-traffic-wall.png" alt="Traffic wall mockup" width="900">

### Route detail

The latency histogram of one route over a sliding window, with its limiter and breaker state.

<img src="docs/images/design/02-route-detail.png" alt="Route detail mockup" width="900">

### Rule editor

The versioned rule set edited against its JSON schema, with validation before the atomic swap.

<img src="docs/images/design/03-rule-editor.png" alt="Rule editor mockup" width="900">

### Capture explorer

Captured request/response pairs with a filter language over route, status, latency and text.

<img src="docs/images/design/04-capture-explorer.png" alt="Capture explorer mockup" width="900">

### Replay and diff

A captured request edited and replayed, with a JSON diff of the original and the new response.

<img src="docs/images/design/05-replay-diff.png" alt="Replay and diff mockup" width="900">

### Load run

A ramp against the degrading upstream: request rate, error rate and p99 over time, with the point where p99 crosses the SLO.

<img src="docs/images/design/06-load-run.png" alt="Load run mockup" width="900">

## Tech stack

| Component | Path | Stack |
|---|---|---|
| engine | [`engine`](engine) | Go 1.24 module: `cmd/chokepoint` (proxy data plane and admin API) and `cmd/upstream` (demo upstream with `healthy`, `slow`, `flaky` and `degrading` modes); `log/slog` JSON logs, OpenTelemetry over OTLP/HTTP |
| web | [`web`](web) | Next.js (App Router, standalone output), TypeScript strict, pnpm, ESLint, Prettier, Vitest |
| deploy | [`deploy`](deploy) | Docker Compose: proxy, Redis, four demo upstreams, web, OpenTelemetry Collector, Prometheus, Tempo, Grafana with provisioned dashboards |
| CI | [`.github/workflows`](.github/workflows) | GitHub Actions: engine, web, image build and compose smoke test jobs |

## Quick start

Requirements: Docker with Compose v2. Nothing else is needed on the host, and no external API keys.

```sh
git clone https://github.com/ayberkaarda/Chokepoint.git
cd Chokepoint
docker compose -f deploy/docker-compose.yml up --build
```

Every service has a healthcheck, and dependents wait for their dependencies to be healthy. The data plane on `:8080` routes each request to the route with the longest matching path prefix, matched at segment boundaries, per [`deploy/chokepoint/rules.yaml`](deploy/chokepoint/rules.yaml): `/orders` to `upstream-healthy`, `/search` to `upstream-slow`, `/payments` to `upstream-flaky` (about 20% of answers are `500` on purpose), `/reports` to `upstream-degrading`, and everything else to `upstream-healthy`. Rate limits and breakers are enforced: `/limited` admits five requests per 10 s per client IP (the sixth gets `429`), and the breaker of `/payments` opens under steady traffic and answers `503` until its probes succeed. Faults in the rules are enforced (`delay`, `status`, `drop`; see the comments in the rules file), and `POST /loadgen/runs` on the admin API drives load at a route, for example a ramp on `/reports` with `scripts/demo-p5.sh`.

| Service (compose name) | Host port | Health |
|---|---|---|
| `proxy` data plane | 8080 | `GET /healthz` on the admin port |
| `proxy` admin API ([reference](docs/api.md)), loopback only | 8081 | `GET /healthz` → 200 `{"status":"ok"}` |
| `upstream-healthy` | 9001 | `GET /healthz` |
| `upstream-slow` | 9002 | `GET /healthz` |
| `upstream-flaky` | 9003 | `GET /healthz` |
| `upstream-degrading` | 9004 | `GET /healthz` |
| `redis` | 6379 | `redis-cli ping` |
| `web` (dashboard) | 3000 | `GET /api/health` → 200 |
| `otel-collector` | 4317 (gRPC), 4318 (HTTP), 13133 (health) | `GET :13133/` |
| `prometheus` | 9090 | `GET /-/ready` |
| `tempo` | 3200 | `GET /ready` |
| `grafana` | 3001 (container 3000) | `GET /api/health` |

Then open the dashboard (a placeholder page in P0) at <http://localhost:3000> and Grafana at <http://localhost:3001>, and send a request through the proxy:

```sh
curl -i http://localhost:8080/
scripts/smoke.sh   # checks every health endpoint and one proxied request
```

## Building from source

Requirements: Go 1.24 or later, Node.js 22 with pnpm, and Docker for the images. Run each block from the repository root.

**Engine.** Start the four demo upstreams, each in its own terminal:

```sh
cd engine
go build ./...
go run ./cmd/upstream -mode healthy   -listen :9001
go run ./cmd/upstream -mode slow      -listen :9002
go run ./cmd/upstream -mode flaky     -listen :9003
go run ./cmd/upstream -mode degrading -listen :9004
```

The Compose rules file names the upstreams by their container host names (`upstream-healthy:9001` and so on), which the host cannot resolve. Write a local copy that points at `localhost` and start the proxy with it:

```sh
cd engine
sed 's#//upstream-[a-z]*:#//localhost:#' ../deploy/chokepoint/rules.yaml > "${TMPDIR:-/tmp}/chokepoint-rules.yaml"
go run ./cmd/chokepoint -config "${TMPDIR:-/tmp}/chokepoint-rules.yaml"   # proxy on :8080, admin API on :8081
curl -i http://localhost:8080/orders
```

Without a rules file the proxy starts with no routes and answers every request with `502 no route`; `-fallback-upstream http://localhost:9001` (or `CHOKEPOINT_FALLBACK_UPSTREAM`) sends unmatched requests to one upstream instead.

**Web and images:**

```sh
cd web
pnpm install
pnpm build
cd ..
docker build -t chokepoint-engine engine
docker build -t chokepoint-web web
```

The proxy reads its settings from flags or the environment: `CHOKEPOINT_LISTEN` (`:8080`), `CHOKEPOINT_ADMIN_LISTEN` (`:8081`), `CHOKEPOINT_CONFIG` (rules file, default `/etc/chokepoint/rules.yaml`, which is where Compose mounts `deploy/chokepoint/rules.yaml`), `CHOKEPOINT_FALLBACK_UPSTREAM`, `REDIS_ADDR`, `OTEL_EXPORTER_OTLP_ENDPOINT` and `OTEL_SERVICE_NAME`. Telemetry export is off when `OTEL_EXPORTER_OTLP_ENDPOINT` is empty. The dashboard reaches the admin API through `CHOKEPOINT_ADMIN_URL`. `CHOKEPOINT_ADMIN_TOKEN` (environment only; Compose passes it to the proxy and the dashboard) requires a bearer token on every admin API endpoint except `/healthz`; the admin API answers only to the host names in `CHOKEPOINT_ADMIN_HOSTS` (default `localhost`, `127.0.0.1`, `::1` and `proxy`); `CHOKEPOINT_RULES_HISTORY`, `CHOKEPOINT_ADMIN_WS_MAX_CLIENTS` and `CHOKEPOINT_ADMIN_ORIGINS` tune the rule history, the WebSocket client cap and the allowed browser origins ([API](docs/api.md)). `CHOKEPOINT_CAPTURE` turns capture on (off by default, on in Compose), `CHOKEPOINT_CAPTURE_CAPACITY` (1000 exchanges) and `CHOKEPOINT_CAPTURE_BODY_LIMIT` (65536 bytes per body) bound it, `CHOKEPOINT_CAPTURE_SQLITE` names a SQLite file to persist captures (empty keeps them in memory; in Compose add `-f deploy/docker-compose.capture-sqlite.yml`) `CHOKEPOINT_CAPTURE_HEADER_LIMIT` (16384 bytes of path, query and headers per exchange) bounds it further, and `CHOKEPOINT_CAPTURE_REDACT` and `CHOKEPOINT_CAPTURE_REDACT_QUERY` replace the lists of redacted headers and query parameters. With capture on and no admin token, as in the Compose demo, anything that can reach the admin address (loopback on the host, `proxy:8081` on the Compose network) can read the captures: set `CHOKEPOINT_ADMIN_TOKEN` when the traffic matters. `CHOKEPOINT_LOADGEN` enables load runs (default `auto`: on only when `CHOKEPOINT_ADMIN_TOKEN` is set; Compose sets `true`, with the admin port on loopback), which go only to the proxy's own data plane unless `CHOKEPOINT_LOADGEN_TARGETS` lists other base URLs; `CHOKEPOINT_LOADGEN_MAX_RPS` (5000), `CHOKEPOINT_LOADGEN_MAX_CONCURRENCY` (1000), `CHOKEPOINT_LOADGEN_MAX_DURATION` (10m), `CHOKEPOINT_LOADGEN_MAX_RUNS` (1) and `CHOKEPOINT_LOADGEN_HISTORY` (20 reports) bound them. `SIGHUP` re-reads the rules file.

## Testing and quality gates

| Gate | Command | What it runs |
|---|---|---|
| Go format | `gofmt -l engine` | Fails when any Go file is not formatted |
| Go lint | `golangci-lint run ./...` (in `engine`) | The linters configured for the module |
| Go tests | `go test -race ./...` (in `engine`) | Unit tests with the race detector |
| web lint | `pnpm lint` and `pnpm format:check` (in `web`) | ESLint and Prettier |
| web types | `pnpm typecheck` (in `web`) | `tsc --noEmit`, strict |
| web tests | `pnpm test` (in `web`) | Vitest |
| web build | `pnpm build` (in `web`) | Next.js production build |
| smoke | `docker compose -f deploy/docker-compose.yml up -d --build --wait` then `scripts/smoke.sh` | The whole stack, every health endpoint and one proxied request |

The Go tests check for leaked goroutines with `goleak`. The limiters have property tests over seeded random arrival patterns ("never admits more than limit plus burst in any window"); the Redis tests run against a real Redis named by `CHOKEPOINT_TEST_REDIS` (CI starts one) and are skipped when it is unset.

### CI

Pull requests and pushes to `main` run one workflow, `ci.yml`, with four jobs: `engine` (gofmt check, golangci-lint, `go test -race ./...`), `web` (`pnpm install --frozen-lockfile`, lint, format check, typecheck, tests, build), `images` (Docker build of the engine and web images) and `smoke` (after the others: the Compose stack up with `--wait`, `scripts/smoke.sh`, the capture and replay demo, a short load ramp against the degrading upstream that must report its SLO crossing, then `down -v`). A pull request is merged only when CI is green. Benchmarks run in a separate `bench` workflow, on demand and weekly, never as a pull request gate ([Benchmarks](#benchmarks)).

## Benchmarks

P1 forwarding overhead, recorded on 2026-12-09 with [`scripts/bench-p1.sh`](scripts/bench-p1.sh). Closed-loop load, median of three 10 s runs after a 3 s warm-up; upstream, proxy and load generator share one machine over loopback. Why the gate uses an upstream with a 2 ms service time is explained in [ADR-0002](docs/adr/0002-benchmark-methodology.md); full tables are in [docs/benchmarks/p1-forwarding.md](docs/benchmarks/p1-forwarding.md).

| Measurement | Direct | Through Chokepoint | Result |
|---|---:|---:|---|
| **Gate:** throughput, 2 ms upstream, 64 connections | 23,752 req/s | 20,690 req/s | 12.9% overhead (limit 15%): **PASS** |
| Added latency, zero-latency upstream, 8 connections | p50 0.214 ms, p99 0.788 ms | p50 0.464 ms, p99 1.411 ms | p50 **+0.250 ms**, p99 **+0.623 ms** |
| Throughput per core, proxy pinned to `GOMAXPROCS=1`, 64 connections | | 14,451 req/s | reported, no gate |
| Throughput, zero-latency upstream, 64 connections | 82,890 req/s | 47,957 req/s | 42.1% overhead, no gate |

The zero-latency ratio mostly measures the extra network hop, not proxy cost: with an upstream that does no work, every proxied request crosses two connections (client to proxy, proxy to upstream) where the direct call crosses one, so any proxy loses about that much. The gate therefore uses an upstream with real service time, and the zero-latency figure is published so the cost of the hop stays visible.

**Machine:** AMD Ryzen 5 7600 (6 cores, 12 threads), Linux 6.18 (WSL2, x86_64) in a container with 12 CPUs visible, Go 1.24.13; default `GOMAXPROCS` everywhere except the per-core run.

**Reproduce:** run `scripts/bench-p1.sh` from the repository root (a Linux container is recommended for stable numbers). It builds the binaries, runs the four measurements, rewrites `docs/benchmarks/p1-forwarding.md` and exits non-zero when the gate fails; `SERVICE_TIME`, `CONC`, `DUR` and `RUNS` override the defaults. The `bench` workflow runs the same script on demand and weekly, never as a pull request gate.

P2 limiter accuracy across replicas, recorded on 2026-12-10 with [`scripts/bench-p2-limiter.sh`](scripts/bench-p2-limiter.sh): two proxy replicas share a 100 req/s `sliding_window` limit in Redis under 400 req/s of open-model load for 40 s. They admitted **100.00 req/s** with evenly spaced arrivals and **99.97 req/s** with Poisson arrivals (gate 95 to 105: **PASS**); a local token bucket in the same setup admits 200 req/s. Full table: [docs/benchmarks/p2-limiter-accuracy.md](docs/benchmarks/p2-limiter-accuracy.md); design and trade-offs: [ADR-0003](docs/adr/0003-sliding-window-rate-limit.md). Load generator accuracy against a reference tool (P5) follows with its phase.

P3 hot reload under load, recorded on 2026-12-10 with [`scripts/bench-p3-reload.sh`](scripts/bench-p3-reload.sh): 2000 req/s of open-model load to one route for 40 s while the rule set is replaced through `PUT /rules` every 250 ms (159 changes: limiter, breaker, timeout and upstream toggles, a route added and removed), against an upstream that never answers 5xx. All 80,000 requests were answered 200: **0 5xx** from the proxy (gate: zero, **PASS**); a stress run with a change every 20 ms (1999 changes) gave the same result. Full table: [docs/benchmarks/p3-hot-reload.md](docs/benchmarks/p3-hot-reload.md); design: [ADR-0004](docs/adr/0004-versioned-rules-hot-reload.md).

P4 capture overhead, recorded on 2026-12-10 with [`scripts/bench-p4-capture.sh`](scripts/bench-p4-capture.sh): the P1 gate (GET, 2 ms upstream, 64 connections) with every request captured costs **12.8%** of direct throughput in memory and 12.5% with SQLite (limit 15%, **PASS**), against 12.1% with capture off. With a 2 KiB JSON POST body echoed back (reported, not gated) the proxy is already at 17.0% without capture and at 17.9% (memory) and 19.3% (SQLite) with it: capture adds one to two points for the two body copies. Full table: [docs/benchmarks/p4-capture-overhead.md](docs/benchmarks/p4-capture-overhead.md); design: [ADR-0005](docs/adr/0005-capture-and-replay.md).

P5 load generator, recorded on 2026-12-10: a 50 to 800 req/s open-model ramp on `/reports` against the degrading upstream ([`scripts/demo-p5.sh`](scripts/demo-p5.sh)) reports p99 crossing 250 ms at second 17, **378 req/s offered** (359 req/s was the last second within the SLO; the upstream has no steady state above about 400 req/s) ([results](docs/benchmarks/p5-degrading-ramp.md)). Against vegeta v12.12.0 at 500, 2000 and 5000 req/s ([`scripts/bench-p5-loadgen.sh`](scripts/bench-p5-loadgen.sh)) the generator holds the rate within 0.01% and its service-time percentiles agree with vegeta's within about 1%; latency from the intended send time is 0.4 to 0.6 ms higher at the median ([results](docs/benchmarks/p5-loadgen-accuracy.md); design: [ADR-0006](docs/adr/0006-coordinated-omission.md)).

## Project status

| Phase | Scope | Status |
|---|---|---|
| P0 | Skeleton: Go module, Next.js dashboard shell, Compose stack with demo upstreams and observability, CI | Done |
| P1 | Forwarding core: listener, router, upstream pool, timeouts, streaming, header hygiene, graceful shutdown | Done |
| P2 | Limiters and breaker: token bucket, Redis sliding window, circuit breaker, property tests | Done |
| P3 | Stats and admin: per-route stats engine, admin REST and WebSocket, versioned rules with hot reload | Done |
| P4 | Capture and replay: capture ring, filters, edit and replay, response diff | Done |
| P5 | Fault injection and load generator: delay, status and drop faults, open and closed models, ramps, run reports | Done |
| P6 | Dashboard and observability polish: traffic wall, histograms, rule editor, load run view, traces through the proxy, Grafana dashboard, demo recording, benchmarks | Planned |
| M7 | Retry budgets and hedging: budgeted retries, hedged requests after the route's p95, tail latency benchmark | Done |

The current phase, open pull request, last CI result and next step are tracked in [docs/STATUS.md](docs/STATUS.md).

### Known limitations

- **Engine first, dashboard later:** faults and load runs work through the rules and the admin API; their dashboard views come in P6. Load runs share the proxy's process and CPU, and their reports are kept in memory only. Requests refused by the limiter or breaker are not captured, and redaction covers headers only, not bodies, paths or query strings. Rule versions live in memory: changes made through the admin API are lost on restart and apply to one replica.
- **HTTP/1.1 only:** HTTP/2, gRPC and HTTPS interception are out of the core scope.
- **Mockups, not screenshots:** the design preview shows the planned dashboard, not the running one.
- **Benchmarks cover forwarding, limiter accuracy, hot reload, capture overhead and the load generator:** the numbers come from one development machine.

## Project structure

```text
Chokepoint/
├── engine/                Go module: cmd/chokepoint (proxy + admin API), cmd/upstream (demo upstreams), internal/ packages
├── web/                   Next.js dashboard
├── deploy/
│   ├── docker-compose.yml One-command stack
│   ├── chokepoint/        Default rules file
│   └── observability/     OpenTelemetry Collector, Prometheus, Tempo, Grafana provisioning
├── scripts/smoke.sh       Health and proxy smoke test used by CI
├── docs/                  Architecture, status, ADRs, design mockups
└── .github/workflows/     CI
```

## Documentation

| Document | Contents |
|---|---|
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Component and request sequence diagrams, packages, rule model, core engineering problems |
| [docs/adr/](docs/adr/) | Architecture decision records: [0001](docs/adr/0001-own-forwarding-loop.md) own forwarding loop instead of `httputil.ReverseProxy`, [0002](docs/adr/0002-benchmark-methodology.md) benchmark methodology for forwarding overhead, [0003](docs/adr/0003-sliding-window-rate-limit.md) weighted sliding-window counter in Redis for shared rate limits, [0004](docs/adr/0004-versioned-rules-hot-reload.md) versioned rules with atomic hot reload, [0005](docs/adr/0005-capture-and-replay.md) capture and in-process replay, [0006](docs/adr/0006-coordinated-omission.md) coordinated omission in the load generator |
| [docs/benchmarks/](docs/benchmarks/) | Recorded benchmark results: [P1 forwarding](docs/benchmarks/p1-forwarding.md), [P2 limiter accuracy](docs/benchmarks/p2-limiter-accuracy.md), [P3 hot reload](docs/benchmarks/p3-hot-reload.md), [P4 capture overhead](docs/benchmarks/p4-capture-overhead.md), [P5 degrading ramp](docs/benchmarks/p5-degrading-ramp.md), [P5 load generator accuracy](docs/benchmarks/p5-loadgen-accuracy.md) |
| [docs/api.md](docs/api.md) | Admin API: rules, versions, rollback, statistics, WebSocket stream, captures, replay and diff, authentication |
| [docs/STATUS.md](docs/STATUS.md) | Current phase, open pull request, last CI result, next step |

## License

Released under the [MIT License](LICENSE).
