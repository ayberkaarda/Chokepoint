<div align="center">

# Chokepoint

**A reverse proxy, rate limiter and load generator written in Go from the HTTP layer up, driven from one dashboard to throttle, break and replay traffic and to show exactly where a service falls over.**

English | [Türkçe](README.tr.md)

[![CI](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml/badge.svg)](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

<img src="docs/images/design/01-traffic-wall.png" alt="Design mockup of the Chokepoint traffic wall: one card per route with a live request-rate sparkline, status code mix and p50/p95/p99 latency lines" width="900">

</div>

> **Pre-release.** Phase P0 (skeleton) is in progress: the Go module, the Next.js dashboard shell, the Docker Compose stack with demo upstreams and observability, and CI. The proxy routes requests by path prefix to the demo upstreams per `deploy/chokepoint/rules.yaml`; everything else described below as a mode or a feature is planned per phase and is not built yet. The images are design mockups. See [Project status](#project-status).

**Worth a look:**

- **Its own forwarding loop, not `httputil.ReverseProxy`.** The core path is written directly on `net/http`: a tuned upstream transport with connection pooling and timeouts, hop-by-hop header removal, `X-Forwarded-*`, streamed bodies, and middleware as plain `func(Handler) Handler`, so every step of a request is visible and measurable ([ADR-0001](docs/adr/0001-own-forwarding-loop.md)).
- **A distributed rate limit in one Redis round trip.** The shared limiter is a sliding-window counter that weights the previous window, executed as a single Lua script, so several proxy replicas can share one limit without a read-modify-write race. A lock-free token bucket on atomics covers the local case.
- **Rules reloaded without dropping a request.** A rule change is validated and compiled into an immutable snapshot that replaces the old one whole behind an `atomic.Pointer`: requests already in flight finish on the version they started with, new requests see the new one.
- **Percentiles without raw samples.** Each route keeps a ring of one-second histograms that merge into 1-minute and 5-minute windows, so p50/p95/p99 stay cheap at high request rates and the dashboard gets a fresh snapshot every second.
- **Load numbers that do not lie.** The open-model load generator fires each request at its intended time and measures latency from that intended start, which corrects coordinated omission; a closed model with fixed concurrency and ramp profiles sits next to it.
- **Captures that do not leak secrets.** The capture tap keeps request/response pairs in a bounded in-memory ring with a body size cap and a redaction list (`Authorization`, `Cookie`) applied before anything is stored.

## Demo

The recording arrives in P6.

## Features

All three modes share one proxy core and one dashboard. Apart from path-prefix routing, they are planned, not built yet; the phase that delivers each part is listed in [Project status](#project-status).

- **Gateway mode.** Routing by path prefix and method, rate limiting (local token bucket or Redis sliding window keyed by a header), a circuit breaker (closed, open, half-open with a probe quota, `503` with `Retry-After` when open), live per-route latency percentiles, and versioned rules changed at runtime without a restart.
- **Inspect mode.** Capture of request/response pairs, a filter over the live stream (route, status, latency above a threshold, text search), edit and replay of a captured request, and a JSON diff of two responses.
- **Chaos/Load mode.** Fault injection by rule (delay, error status, dropped connection, each with a probability), load runs against a target with open and closed models and ramps, and a run report with request rate, error rate and the latency distribution over time, marking where p99 crosses the SLO.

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

A request is planned to pass the chain in this order: route match, rate limit, circuit breaker, fault injection, upstream, capture. The admin API validates a rule change, compiles it and swaps the config pointer; the stats engine pushes a one-second snapshot through the admin API to the dashboard over WebSocket. The request sequence with a hot-reloaded rule, the package layout, the rule model and the core engineering problems are in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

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

Every service has a healthcheck, and dependents wait for their dependencies to be healthy. In P0 the data plane on `:8080` routes requests by path prefix per [`deploy/chokepoint/rules.yaml`](deploy/chokepoint/rules.yaml): `/orders` to `upstream-healthy`, `/search` to `upstream-slow`, `/payments` to `upstream-flaky` (about 20% of answers are `500` on purpose), `/reports` to `upstream-degrading`, and everything else to `upstream-healthy`. The `rate_limit`, `breaker` and `faults` fields are parsed and validated but not enforced yet.

| Service (compose name) | Host port | Health |
|---|---|---|
| `proxy` data plane | 8080 | `GET /healthz` on the admin port |
| `proxy` admin API | 8081 | `GET /healthz` → 200 `{"status":"ok"}` |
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

The proxy reads its settings from flags or the environment: `CHOKEPOINT_LISTEN` (`:8080`), `CHOKEPOINT_ADMIN_LISTEN` (`:8081`), `CHOKEPOINT_CONFIG` (rules file, default `/etc/chokepoint/rules.yaml`, which is where Compose mounts `deploy/chokepoint/rules.yaml`), `CHOKEPOINT_FALLBACK_UPSTREAM`, `REDIS_ADDR`, `OTEL_EXPORTER_OTLP_ENDPOINT` and `OTEL_SERVICE_NAME`. Telemetry export is off when `OTEL_EXPORTER_OTLP_ENDPOINT` is empty. The dashboard reaches the admin API through `CHOKEPOINT_ADMIN_URL`.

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

Later phases add property tests for the limiters ("never admits more than limit plus burst in any window"), goroutine leak checks with `goleak`, and a two-replica limiter accuracy test.

### CI

Pull requests and pushes to `main` run one workflow, `ci.yml`, with four jobs: `engine` (gofmt check, golangci-lint, `go test -race ./...`), `web` (`pnpm install --frozen-lockfile`, lint, format check, typecheck, tests, build), `images` (Docker build of the engine and web images) and `smoke` (after the others: the Compose stack up with `--wait`, `scripts/smoke.sh`, then `down -v`). A pull request is merged only when CI is green. There is no benchmark workflow yet: benchmarks arrive with P1 (proxy overhead) and P6 (published numbers) and will run in a separate manual workflow, never as a pull request gate.

## Benchmarks

No numbers yet. The benchmarks planned for publication, each with the machine it ran on and how to reproduce it:

- **Proxy overhead:** p50 and p99 latency added by the proxy compared with direct calls to the healthy upstream.
- **Throughput:** maximum requests per second per core.
- **Limiter accuracy across replicas:** how closely two proxy replicas sharing a 100 rps limit hold it under load.
- **Load generator accuracy:** Chokepoint's open-model generator compared with a reference load tool.

## Project status

| Phase | Scope | Status |
|---|---|---|
| P0 | Skeleton: Go module, Next.js dashboard shell, Compose stack with demo upstreams and observability, CI | In progress |
| P1 | Forwarding core: listener, router, upstream pool, timeouts, streaming, header hygiene, graceful shutdown | Planned |
| P2 | Limiters and breaker: token bucket, Redis sliding window, circuit breaker, property tests | Planned |
| P3 | Stats and admin: per-route stats engine, admin REST and WebSocket, versioned rules with hot reload | Planned |
| P4 | Capture and replay: capture ring, filters, edit and replay, response diff | Planned |
| P5 | Fault injection and load generator: delay, status and drop faults, open and closed models, ramps, run reports | Planned |
| P6 | Dashboard and observability polish: traffic wall, histograms, rule editor, load run view, traces through the proxy, Grafana dashboard, demo recording, benchmarks | Planned |

The current phase, open pull request, last CI result and next step are tracked in [docs/STATUS.md](docs/STATUS.md).

### Known limitations

- **Skeleton only:** in P0 the proxy only routes by path prefix and forwards; rate limits, breakers and faults in the rules are parsed and validated but not enforced, and capture and load runs do not exist yet.
- **HTTP/1.1 only:** HTTP/2, gRPC and HTTPS interception are out of the core scope.
- **Mockups, not screenshots:** the design preview shows the planned dashboard, not the running one.
- **No benchmark numbers:** they are published with P6.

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
| [docs/adr/](docs/adr/) | Architecture decision records: [0001](docs/adr/0001-own-forwarding-loop.md) own forwarding loop instead of `httputil.ReverseProxy` |
| [docs/STATUS.md](docs/STATUS.md) | Current phase, open pull request, last CI result, next step |

## License

Released under the [MIT License](LICENSE).
