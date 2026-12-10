# Admin API

The proxy serves its control plane on the admin address (`CHOKEPOINT_ADMIN_LISTEN`, default `:8081`). The Compose stack publishes it on `127.0.0.1:8081` only, so it is reachable from the host and from other containers on the Compose network (the dashboard calls it server-side through `CHOKEPOINT_ADMIN_URL`), never from other machines. Design and trade-offs: [ADR-0004](adr/0004-versioned-rules-hot-reload.md).

## Conventions

- Bodies are JSON (`Content-Type: application/json`) unless stated otherwise. Durations in rules are strings such as `"250ms"` or `"10s"`; latencies in statistics are float milliseconds (`p99_ms`).
- Every error has the same shape, with `details` present when there is more to say (for example every validation problem):

  ```json
  {"error": "invalid rules", "details": ["routes[0]: match.path_prefix must start with /", "routes[0]: upstream is required"]}
  ```

- Responses carry `Cache-Control: no-store`.

### Authentication

When `CHOKEPOINT_ADMIN_TOKEN` is set, every endpoint except `GET /healthz` requires `Authorization: Bearer <token>`, reads included; the token is compared in constant time. A missing or wrong token gets `401` with `WWW-Authenticate: Bearer realm="chokepoint-admin"`. Without the variable the proxy logs a warning at start-up and the API is open to anyone who can reach the admin address, which is why Compose binds it to loopback (the Host check below still applies). The token is read from the environment only, never from a flag. Compose passes the same variable to the dashboard.

### Host names

Every request except `GET /healthz` must name an allowed host in its `Host` header (the port is ignored), or it gets `403`. The default list is `localhost`, `127.0.0.1`, `::1` and `proxy` (the Compose service name the dashboard uses); `CHOKEPOINT_ADMIN_HOSTS` replaces it with comma-separated names or patterns such as `admin.internal` or `*.example.com`. This defeats DNS rebinding: a web page whose name the attacker re-points at 127.0.0.1 still sends its own name as `Host`, so loopback binding alone would not protect an API without a token.

### Browser origins

State-changing endpoints and `/ws` refuse requests whose `Origin` header names another host (`403`), so a web page cannot use a visitor's browser to change the rules. Requests without `Origin` (curl, server-side code) and same-host origins are allowed; `CHOKEPOINT_ADMIN_ORIGINS` adds comma-separated patterns matched against the origin's host: a pattern without a port (`dashboard.example.com`, `*.example.com`) matches that host name on any port, a pattern with a port (`dashboard.example.com:3000`) only that port. `POST /rules/rollback/{n}` takes its base version only from `If-Match`, a header a cross-site form cannot send.

### Credentials in upstream URLs

Rules may carry credentials in upstream URLs (`http://user:pass@host`). The API never returns them: in every rules document it serves, the user information is replaced by `xxxxx` (`http://xxxxx@host`). The rules in force keep the real values. A document read from the API can be sent back unchanged: on `PUT /rules` (and `POST /rules/validate`) a URL whose user information is exactly `xxxxx` gets the real credentials of the base version restored, from the upstream of the same name (or, for a route's literal upstream URL, from the routes) with the same redacted URL. A placeholder that matches no stored URL (a new upstream, a changed host) is refused with `400`; send the real credentials then.

### Versions and optimistic concurrency

Every applied rule set is a version with a number assigned by the proxy: the rules file at start-up gets its own `version` (at least 1), and every later change gets the current number plus one. The `version` field in a submitted document is ignored. A write must name the version it was based on, either as `If-Match: "<n>"` (the `ETag` of `GET /rules`; a bare number is accepted, weak tags such as `W/"3"`, lists, `*` and malformed quoting get `400`) or, for `PUT /rules`, as a top-level `base_version` field in the body. A write without one gets `428`; a write whose base is no longer current gets `409` with the current version in `ETag`, and nothing changes: fetch the rules again, reapply the edit and retry.

The proxy keeps the last 50 versions (`CHOKEPOINT_RULES_HISTORY`) in memory. History is not persisted: after a restart the rules file is version 1 again (or its own `version`), and changes made through the API are gone unless they were also written to the file.

## Endpoints

"token" means the bearer token is required when `CHOKEPOINT_ADMIN_TOKEN` is set; "open" means never. The Host check applies to every endpoint but `/healthz`.

| Method and path | Auth | Purpose |
|---|---|---|
| `GET /healthz` | open | Liveness: `{"status":"ok"}` |
| `GET /rules` | token | The rule set in force, with its version |
| `PUT /rules` | token | Replace the rule set (YAML or JSON body) |
| `POST /rules/validate` | token | Dry run: decode and validate without applying |
| `GET /rules/versions` | token | Kept versions, newest first, without their rules |
| `GET /rules/versions/{n}` | token | One kept version with its rules |
| `POST /rules/rollback/{n}` | token | Apply version `n`'s rules again as a new version |
| `GET /stats?window=1m` | token | Snapshot of every route over a window |
| `GET /stats/routes/{route}?window=1m` | token | Snapshot of one route |
| `GET /stats/routes/{route}/series?seconds=60` | token | One point per second for one route |
| `GET /ws` | token | WebSocket: one statistics frame per second |

### `GET /rules`

Answers the version in force with `ETag: "<n>"`; `If-None-Match: "<n>"` with the current version answers `304`. With `?format=yaml` the body is the rules alone as YAML (`application/yaml`), ready to edit.

```json
{
  "version": 3,
  "created_at": "2026-12-10T10:15:02Z",
  "source": "api",
  "note": "limit /search",
  "routes": 6,
  "current": true,
  "rules": {
    "version": 3,
    "upstreams": {"healthy": {"url": "http://upstream-healthy:9001"}},
    "routes": [
      {"match": {"path_prefix": "/orders", "method": ["GET", "POST"]}, "upstream": "healthy",
       "rate_limit": {"algo": "sliding_window", "limit": 100, "window": "1s", "key": "header:X-Api-Key"}}
    ]
  }
}
```

`source` is `file` (start-up), `sighup` (file re-read on `SIGHUP`), `api` or `rollback`. The `rules` object can be sent back to `PUT /rules` unchanged.

### `PUT /rules`

The body is a complete rule set in YAML or JSON (the [rule model](ARCHITECTURE.md#rule-model)), at most 256 KiB (`413` beyond). Decoding is strict: unknown fields (a typo such as `rate_limt`), YAML anchors and aliases, more than one YAML document, and any list or mapping longer than 2000 entries are refused with `400` before the rules are built; a rule set may have at most 1000 routes, 1000 upstreams, 64 endpoints per upstream, 16 methods and 16 faults per route (`422` beyond). A `422` lists at most 50 problems and then one entry `…and N more problems`. The same strict decoding applies to the rules file at start-up and on `SIGHUP`. An optional `X-Chokepoint-Note` header (up to 200 bytes) is stored with the version.

```
curl -X PUT localhost:8081/rules \
  -H "Authorization: Bearer $TOKEN" -H 'If-Match: "3"' -H 'Content-Type: application/yaml' \
  -H 'X-Chokepoint-Note: limit /search' --data-binary @rules.yaml
```

| Status | Meaning |
|---|---|
| `200` | Applied; the body is the new version (as `GET /rules`), `ETag` its number |
| `400` | The body does not decode as YAML or JSON, has no `routes` field, carries a credential placeholder that matches no stored URL, or `If-Match` / `base_version` is malformed |
| `409` | The base version is not current; `ETag` names the current one |
| `413` | Body larger than 256 KiB |
| `422` | The rules decode but are invalid; `details` lists every problem |
| `428` | No base version given |

A document without a `routes` field (an empty body, a comment, `{}`, only `version`) is refused with `400`, so a client bug cannot remove every route by accident; send `routes: []` to do that on purpose. The new rule set is compiled and swapped in atomically: requests in flight finish on the route (and the limiter and breaker state) they started with, new requests see the new set. A route whose path prefix, methods and policy settings are unchanged keeps its limiter and breaker state and its statistics; statistics and cached metric labels of removed routes are dropped.

### `POST /rules/validate`

Same body and errors as `PUT /rules` (`400`, `413`, `422`), without a base version and without applying anything. A valid document answers `{"valid": true, "routes": 6, "upstreams": 4}`.

### `GET /rules/versions` and `GET /rules/versions/{n}`

```json
{"current": 4, "versions": [
  {"version": 4, "created_at": "…", "source": "rollback", "note": "rollback to version 2", "routes": 6, "current": true},
  {"version": 3, "created_at": "…", "source": "api", "routes": 7, "current": false}
]}
```

`GET /rules/versions/{n}` answers one version in the `GET /rules` shape (also with `?format=yaml`), or `404` when it is no longer kept.

### `POST /rules/rollback/{n}`

Applies version `n`'s rules again as a new version (source `rollback`), with `If-Match: "<current>"` required: `428` without it, `409` when stale, `404` when `n` is not kept. Answers like `PUT /rules`.

### `GET /stats?window=1m`

`window` is a Go duration from `1s` to `5m` (default `1m`; `400` outside), rounded up to whole seconds. A window is made of complete seconds and ends where the current, still running second begins, so `window=1s` is the last full second and every figure in a snapshot covers the same span. `rps` is the count divided by the window's seconds, or by the complete seconds since the route's first request when that is shorter. Lists every route in force, with zeros when it had no traffic, plus `unmatched` (requests no route matched) once it has data. Route labels are path prefixes.

```json
{
  "rules_version": 4,
  "window_s": 60,
  "routes": [
    {
      "route": "/orders", "window_s": 60, "count": 1200, "errors": 12, "rps": 20.0, "error_rate": 0.01,
      "p50_ms": 12.3, "p95_ms": 48.1, "p99_ms": 97.4, "max_ms": 210.6,
      "buckets": [{"le_ms": 1.024, "count": 3}, {"le_ms": 2.048, "count": 40}],
      "codes": {"2xx": 1188, "5xx": 12}
    }
  ]
}
```

`errors` counts `5xx` answers; `codes` counts by status class (`1xx` to `5xx`, `other` for statuses outside 100 to 599). `499`, recorded when the client left before the response was complete, is counted as `4xx`. `buckets` is a coarse latency histogram of at most 40 non-empty buckets, each counting latencies below `le_ms` and at or above the previous bound. Percentiles come from per-second log-linear histograms with a relative error of at most 1/64; a percentile at or above about 68.7 s (the histogram's last bucket) is reported as the exact maximum. Upgraded connections (WebSocket tunnels) are not part of the statistics, since their lifetime is not a latency.

### `GET /stats/routes/{route}` and `…/series`

`{route}` is the route's path prefix, path-escaped: `/stats/routes/%2Forders` (a missing leading slash is added, so `/stats/routes/orders` works too; `unmatched` names unmatched traffic). Unknown routes answer `404`. The snapshot has the shape of one `routes` entry above.

`…/series?seconds=60` (1 to 300, default 60) answers one point per second, oldest first and ending with the last complete second; seconds without traffic are zero:

```json
{"route": "/orders", "points": [{"time": "2026-12-10T10:15:02Z", "count": 20, "errors": 0, "p50_ms": 11.9, "p99_ms": 80.2}]}
```

### `GET /ws`

A WebSocket that pushes one text frame per second and expects nothing back (a data message from the client closes the connection):

```json
{
  "type": "stats",
  "time": "2026-12-10T10:15:02Z",
  "rules_version": 4,
  "routes": [{"route": "/orders", "second": { "…": "snapshot of the last complete second" }, "minute": { "…": "snapshot of the last 60 complete seconds" }}]
}
```

Frames are sent just after each wall-clock second ends (about 50 ms later), so `second` describes the second that has just finished. Each frame is built once and handed to every client without waiting. A client that falls two frames behind is closed with code `1008` (policy violation) instead of slowing the others; a frame that cannot be written within 5 s also ends the connection. At most 32 clients are served at once (`CHOKEPOINT_ADMIN_WS_MAX_CLIENTS`); more get `503`. On shutdown the clients get close code `1001` (going away). Browsers cannot set an `Authorization` header on a WebSocket, so with a token configured a browser reaches `/ws` through a server-side relay such as the dashboard's server.

## Reloading from the rules file

`SIGHUP` re-reads the rules file (`CHOKEPOINT_CONFIG`) and applies it as a new version (source `sighup`) without a base-version check, since the operator asked for it. An invalid file is logged and the rules in force stay. In Compose: `docker compose kill -s HUP proxy`.
