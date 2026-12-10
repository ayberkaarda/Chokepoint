# Observability

The proxy, the demo upstreams and the load generator export traces and metrics over OTLP/HTTP to an OpenTelemetry Collector, which sends metrics to Prometheus and traces to Tempo; Grafana shows both from provisioned data sources and a provisioned dashboard. Logs are JSON on stdout and carry `trace_id` and `span_id` whenever a request is traced.

```mermaid
flowchart LR
  LG["Load generator<br/>(run span, sampled request spans)"] -- "traceparent" --> P
  C["Client"] -- "traceparent (optional)" --> P
  P["Proxy<br/>server span per request<br/>client span per upstream attempt"] -- "traceparent" --> U["Demo upstream<br/>server span"]
  P -- "OTLP/HTTP" --> OC["OpenTelemetry Collector"]
  U -- "OTLP/HTTP" --> OC
  OC -- "metrics + exemplars" --> PR[("Prometheus")]
  OC -- "traces" --> T[("Tempo")]
  PR --> G["Grafana<br/>Chokepoint overview"]
  T --> G
```

Everything is off when `OTEL_EXPORTER_OTLP_ENDPOINT` is empty (the default outside Compose): no spans are created, no `traceparent` is added, and the hot path pays nothing for it. The P1 gate is measured both ways ([tracing overhead](benchmarks/p6-tracing-overhead.md)). Sampling follows the standard SDK variables: by default every request is traced (parent-based, always on), and `OTEL_TRACES_SAMPLER=parentbased_traceidratio` with `OTEL_TRACES_SAMPLER_ARG=0.1` keeps one trace in ten.

## Traces

One request through the proxy is one trace:

| Span | Kind | Name | What it carries |
|---|---|---|---|
| Request | server | `GET /orders` (method and route) | `http.request.method`, `url.scheme`, `url.path` (the path, without the query), `server.address` (the request's `Host`), `client.address`, `user_agent.original`, `network.protocol.version`, `http.response.status_code`, `http.route`, `chokepoint.route`, `chokepoint.upstream`, `chokepoint.attempts`, `chokepoint.outcome`, `chokepoint.status`, `chokepoint.faults`; events for the limiter, breaker, fault, retry and hedge decisions |
| Upstream attempt | client | `GET healthy` (method and upstream name; for an inline URL its scheme and host, never credentials) | `chokepoint.attempt` (1 for the first), `chokepoint.hedge`, `chokepoint.attempt.outcome`, `server.address`, `server.port`, `url.full` (without the query, which may carry credentials), `http.response.status_code` |
| Upstream | server | `upstream-healthy` | the demo upstream's own span, a child of the attempt |

The server span continues the caller's trace when the request carries a W3C `traceparent`; each upstream attempt sends its own `traceparent`, so the upstream's span is a child of the attempt that reached it. A method outside the standard set (GET, HEAD, POST, PUT, DELETE, CONNECT, OPTIONS, TRACE, PATCH) is named `OTHER` in span names and recorded as `http.request.method = _OTHER` with `http.request.method_original`, so clients cannot mint a span name per request. Replays from the capture explorer go through the same traced handler as client traffic.

**Inbound trace context is trusted, as the OpenTelemetry default for a service:** a caller's valid `traceparent` sets the trace ID and the sampling decision (parent-based sampler), so a caller can keep its requests out of traces (flag `00`) or join an existing trace. Two rules limit what that can do. A capture entry records `trace_id` only when the proxy recorded the trace, never a caller-chosen ID of an unsampled one. The caller's `tracestate` goes upstream only together with a `traceparent` the proxy accepted; when the trace is restarted (no or an invalid `traceparent`), the proxy drops it. `baggage` is not read and passes through as an ordinary header. At an edge that must not let callers steer sampling, set a sampler that ignores remote parents, for example `OTEL_TRACES_SAMPLER=traceidratio`.

`chokepoint.outcome` says how the request ended:

| Outcome | Meaning |
|---|---|
| `forwarded` | The upstream's answer was relayed (whatever its status) |
| `upgraded` | A protocol switch (WebSocket) was relayed |
| `rate_limited` | `429` from the rate limiter (event `rate_limit.rejected` with `limit` and `retry_after_ms`) |
| `breaker_open` | `503` from an open circuit breaker; the upstream was not contacted (event `breaker.rejected`) |
| `fault_status`, `fault_drop` | A status fault answered, or a drop fault closed the connection (event `fault.injected` with `type`, also for delays) |
| `upstream_error` | Forwarding failed: `502`, or `504` on a timeout; the error is recorded on the span |
| `client_gone` | The client left before the answer (`499`) |
| `no_route`, `invalid_path`, `refused` | `404` without a route, `400` for dot segments, or a refusal of the proxy's own (shutting down, `405` for `CONNECT`, a stalled or malformed request body) |

Spans are bounded whatever the client sends: the proxy cuts `url.path`, `server.address`, `user_agent.original`, `url.full` and recorded error messages to 1 KiB, and the tracer provider limits every span to 32 attributes of at most 1 KiB, 24 events of at most 4 attributes and 4 links (`OTEL_SPAN_*` and `OTEL_ATTRIBUTE_*` variables do not lift these). Batches of at most 100 spans are exported, so a batch stays below the collector's default 20 MiB request limit and one large span cannot get other spans refused.

Other events on the server span: `rate_limit.backend_error` (Redis could not answer, the replica-local fallback decided), `breaker.probe` (a half-open probe was let through), `retry` (with the attempt number and the reason), `retry.budget_exhausted`, `hedge` (a hedged copy was sent, with the delay) and `hedge.budget_exhausted`.

### Retries and hedges

Every attempt is its own client span under the request's server span, numbered by `chokepoint.attempt`, so a retried or hedged request shows each try side by side. `chokepoint.attempt.outcome` tells them apart:

| Attempt outcome | Meaning |
|---|---|
| `won` | Its answer went to the client (set when the request had more than one attempt) |
| `retried` | Its answer was retryable and a retry followed |
| `lost` | It finished, but another attempt's answer was used |
| `cancelled` | It was still in flight when another attempt won; it was cancelled on purpose, so the span is not marked as an error |

An attempt that ends because the client left is not an upstream error either: its status stays unset and it gets an event `cancelled` with `reason = client_gone`. A route timeout is an error (`upstream timeout`).

A hedged copy also has `chokepoint.hedge = true`. The client span of the answer that was used ends once the response body has been relayed, so its duration covers the whole transfer.

### Load runs

With tracing on, a load run started through `POST /loadgen/runs` is a `loadgen run` span (run ID, name, path, stages, and at the end status, sent, responses, achieved rate and error rate, with one event per phase). Its requests are sampled: at most 10 per wall-clock second (exactly, also under contention) get a client span `GET loadgen`, each the root of its own trace with a link to the run span, and their `traceparent` reaches the proxy, so a sampled request is followed from the generator through the proxy to the upstream. Every other request carries a `traceparent` with the sampled flag off, so the proxy's parent-based sampler records nothing for it either. The run span's `url.path` leaves out the query. Tracing every request of a run at thousands per second would flood the trace backend and change what is being measured.

### Captures and logs

Each capture entry of a recorded trace has `trace_id` (in the summaries of `GET /captures` too), so an exchange in the capture explorer opens straight into its trace. Log lines written for a traced request (`upstream error`, `request` at debug level and others) carry `trace_id` and `span_id`.

## Metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `chokepoint_requests_total` | counter | `route`, `code` | Requests handled, by status (444 drop and 499 client gone are recorded, never sent) |
| `chokepoint_request_duration_seconds` | histogram | `route` | Request duration, 1 ms to 10 s buckets, with exemplars |
| `chokepoint_ratelimit_rejected_total` | counter | `route` | Requests refused with `429` |
| `chokepoint_ratelimit_backend_errors_total` | counter | | Checks Redis could not answer (decided by the local fallback) |
| `chokepoint_breaker_state` | gauge | `route` | 0 closed, 1 open, 2 half-open |
| `chokepoint_faults_injected_total` | counter | `route`, `type` | Faults injected (`delay`, `status`, `drop`) |
| `chokepoint_retries_total` | counter | `route`, `reason` | Retries sent (`connect_error` or the status) |
| `chokepoint_hedges_total` | counter | `route`, `outcome` | Hedged copies (`won`, `lost`, `cancelled`) |
| `chokepoint_retry_budget_exhausted_total` | counter | `route`, `kind` | Retries and hedges refused by the budget |

The `route` label is the route's path prefix (`unmatched` for requests no route matched). The proxy starts its server spans itself rather than through the generic OpenTelemetry HTTP instrumentation, which would wrap every request body and response writer and record a second set of `http.server.*` metrics; the demo upstreams use that instrumentation. Captures and load runs have no metrics of their own: their counters are in the admin API (`GET /captures` reports the store's counters, `GET /loadgen/runs/{id}` the run's report).

Exemplars: a histogram sample recorded while a sampled span is active keeps that span's trace ID. The collector exposes them in the OpenMetrics format (`enable_open_metrics`), Prometheus stores them (`--enable-feature=exemplar-storage`), and the Prometheus data source in Grafana links their `trace_id` to Tempo.

## Grafana dashboard

[`deploy/observability/grafana/dashboards/chokepoint-overview.json`](../deploy/observability/grafana/dashboards/chokepoint-overview.json) is provisioned as **Chokepoint overview** (read-only, refreshed every 5 s, a `route` selector):

- **Overview:** request rate, 5xx ratio (thresholds at 1% and 5%), p99 latency (250 ms and 1 s) and the number of open breakers.
- **Traffic:** request rate per route, status codes stacked, 5xx ratio per route.
- **Latency:** p50, p95 and p99 per route with exemplars (a dot opens its trace), and a latency heatmap from the histogram buckets.
- **Rate limits, breakers and faults:** `429` rejections, Redis fallback decisions, faults by route and type, and a state timeline of every breaker (closed, open, half-open).
- **Retries and hedging:** retries by reason, hedges by outcome, budget refusals, and retries plus hedges as a share of requests (the extra upstream load).
- **Traces:** two Tempo tables from TraceQL: proxy requests slower than 250 ms, and requests whose outcome is not `forwarded`.

**Access.** Grafana is published on `127.0.0.1:3001` only. Anonymous visitors get the Viewer role for the local demo, and a Viewer can query every trace and metric (paths, client addresses, user agents). The admin password comes from `GRAFANA_ADMIN_PASSWORD`, or is generated at random on every start: there is no default `admin` password. Before exposing Grafana, set `GF_AUTH_ANONYMOUS_ENABLED=false` and `GF_AUTH_DISABLE_LOGIN_FORM=false` and log in as admin.

Prometheus (`127.0.0.1:9090`), Tempo (`127.0.0.1:3200`) and the collector (`127.0.0.1:4317`, `4318`, `13133`) are published on loopback only and have no authentication: any local process can read every metric and trace or send OTLP data. Prometheus runs without `--web.enable-lifecycle`, so `/-/reload` and `/-/quit` are off and a page in a local browser cannot stop or reconfigure it; restart the container to load a changed `prometheus.yml`. Keep these ports on loopback, or put an authenticating proxy in front before publishing them.

The Tempo data source links a span back to its route's request rate and p99 in Prometheus (`tracesToMetrics` on `chokepoint.route`).

## Checking it end to end

[`scripts/trace-check.sh`](../scripts/trace-check.sh) proves the pipeline through the Compose stack. With `--compose` it starts the observability stack, Redis, the demo upstreams and the proxy in a throwaway Compose project on ephemeral loopback ports (so it never clashes with a running demo), and removes it afterwards; without it, it checks a running stack on the default ports. It:

1. sends background traffic and one `GET /orders/42` with a known `traceparent`;
2. fetches that trace from Tempo (`GET /api/traces/<id>`) and checks that the caller's span is the parent of the proxy's server span (route `/orders`, outcome `forwarded`), which is the parent of the attempt's client span, which is the parent of the upstream's server span;
3. checks that the capture entry of the request carries the same `trace_id`;
4. finds proxy traces by route with a TraceQL search;
5. checks that Grafana provisioned the dashboard without errors, that every panel query (PromQL and TraceQL) runs through Grafana without an error, and that the Prometheus data source is healthy;
6. checks that Prometheus holds `chokepoint_requests_total` and exemplars with a `trace_id` on the duration histogram.

A run on 2026-12-10 printed this trace (durations from one development machine):

```text
chokepoint-proxy: GET /orders (0.91 ms) route=/orders outcome=forwarded upstream=healthy attempts=1 response.status_code=200
  chokepoint-proxy: GET healthy (0.51 ms) attempt=1 response.status_code=200
    chokepoint-upstream-healthy: upstream-healthy (0.05 ms) response.status_code=200
```

In the running demo the same trace is in Grafana: open **Explore**, pick **Tempo** and search `{ resource.service.name = "chokepoint-proxy" }`, or click an exemplar on a latency panel.
