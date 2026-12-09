# Status

| Item | State |
|---|---|
| Current phase | P0, skeleton (in progress) |
| Branch | `feat/p0-skeleton` |
| Open pull request | None yet |
| Last CI result | None yet (the workflow arrives with this phase) |
| Next step | Finish P0: Go module with the proxy and demo upstream binaries, Next.js dashboard shell, Compose stack with observability, CI with lint, race-enabled tests, image builds and the smoke test; open the P0 pull request and merge it when CI is green. Then start P1, the forwarding core. |

## P0 scope

- Go module `engine/` with `cmd/chokepoint` (path-prefix routing to the demo upstreams per `deploy/chokepoint/rules.yaml`, with an optional fallback upstream; `rate_limit`, `breaker` and `faults` are parsed and validated but not enforced; admin `GET /healthz`) and `cmd/upstream` (`healthy`, `slow`, `flaky`, `degrading` modes), structured JSON logs and optional OTLP export.
- Next.js dashboard placeholder in `web/` with `GET /api/health`.
- `deploy/docker-compose.yml`: proxy, Redis, four demo upstreams, web, OpenTelemetry Collector, Prometheus, Tempo and Grafana, every service with a healthcheck.
- `.github/workflows/ci.yml`: `engine`, `web`, `images` and `smoke` jobs.
- Documentation: README (English and Turkish), architecture, this status file, ADR 0001.
