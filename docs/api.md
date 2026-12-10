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
| `GET /captures?q=&limit=&before=` | token | Captured exchanges, newest first, filtered |
| `GET /captures/{id}` | token | One captured exchange with headers and bodies |
| `DELETE /captures` | token | Remove every captured exchange |
| `POST /captures/{id}/replay` | token | Replay a captured request with optional edits; answers the new entry and a diff |
| `GET /captures/{a}/diff/{b}` | token | Diff of the responses of two captured exchanges |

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

## Captures

Capture is off unless the proxy runs with `CHOKEPOINT_CAPTURE=true` (the Compose demo turns it on); while it is off every `/captures` endpoint answers `404` with `{"error": "capture is disabled"}`. The capture tap records every exchange that reaches forwarding, after route match, limiter and breaker: a request refused with `429` or `503` by those stages is counted in the statistics but not captured. Each body keeps its first `CHOKEPOINT_CAPTURE_BODY_LIMIT` bytes (default 65536) and records its real size and whether it was cut. The path, the query and the headers of both directions share a budget of `CHOKEPOINT_CAPTURE_HEADER_LIMIT` bytes per exchange (default 16384): the path and the query may use an eighth of it each and are cut beyond that, and headers that do not fit are left out whole, which sets `req_header_truncated` or `resp_header_truncated`. The store keeps the newest `CHOKEPOINT_CAPTURE_CAPACITY` exchanges (default 1000) in memory, so it holds at most capacity × (2 × body limit + header limit) of exchange data, about 144 MiB with the defaults; `CHOKEPOINT_CAPTURE_SQLITE` also writes them to a SQLite file (created with mode 0600). Header values on the redaction list are stored as `[REDACTED]` before anything is stored, so no endpoint can return them: by default `Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, `Api-Key`, `X-Auth-Token`, `X-Access-Token`, `X-Refresh-Token`, `X-Session-Token`, `X-Csrf-Token`, `X-Xsrf-Token`, `X-Amz-Security-Token`, `X-Goog-Api-Key`, `X-Vault-Token`, `X-Hub-Signature` and `X-Hub-Signature-256` (`CHOKEPOINT_CAPTURE_REDACT`, comma-separated, replaces the list). The values of these query parameters are redacted the same way in the stored query: `access_token`, `refresh_token`, `id_token`, `token`, `api_key`, `apikey`, `key`, `password`, `passwd`, `secret`, `client_secret`, `signature`, `sig`, `x-amz-signature`, `x-amz-security-token`, `x-amz-credential`, `x-goog-signature`, `x-goog-credential`, `session`, `sessionid` and `auth` (`CHOKEPOINT_CAPTURE_REDACT_QUERY` replaces the list). The query strings of `Referer`, `Location` and `Content-Location` values get the same query redaction. The header budget is measured after redaction, so a large redacted cookie or token costs only the marker. Bodies and paths are not redacted. A WebSocket handshake is one entry with status `101`, recorded as soon as the `101` has been relayed, with the time to upgrade as its duration; the tunnel's lifetime and bytes are not recorded. Paths are stored in their escaped form. Design: [ADR-0005](adr/0005-capture-and-replay.md).

### `GET /captures?q=<filter>&limit=100&before=<id>`

Summaries, newest first. `limit` is 1 to 1000 (default 100). `before` continues a listing: pass the `next_before` of the previous page. `stored` is the number of exchanges in the store, and `store` the store's counters: `len`, `capacity`, `dropped` (entries the SQLite writer refused because it was closing), `skipped` (entries the SQLite queue replaced with newer ones before a flush: the queue holds max(1024, capacity) entries and is written once per second, so the skipped ones are entries the ring has evicted too), `write_errors` (entries lost because a SQLite write failed; the proxy also logs it), `last_error` and `persistent`.

Matching a filter has a time budget of 250 ms per request; the store is never locked while a filter runs, so a listing cannot hold up the data plane. When the budget runs out before the page is full the answer has `"partial": true` and `next_before` names the last entry examined: ask again with `before=<next_before>` to continue with older entries.

`q` is a filter: terms separated by spaces, all of which must match (an empty filter matches everything):

| Term | Matches |
|---|---|
| `route:/orders` | Route label, exact; `*` matches any run of characters |
| `path:/orders/*` | Request path, exact; `*` allowed |
| `method:POST`, `method:GET,POST` | Request method, case-insensitive; any of several |
| `host:api.local`, `upstream:healthy` | Request host or upstream name, case-insensitive; `*` allowed |
| `status:503`, `status:5xx`, `status:>=400` | Exact status, a status class, or a comparison (`>`, `>=`, `<`, `<=`) |
| `latency:>300ms`, `latency:>=1s` | Duration comparison; a bare number is milliseconds |
| `timeout`, `"order 42"` | Free text: case-insensitive substring of the path, query or either body; quote text with spaces or a colon (`\"` and `\\` escape inside quotes) |
| `-status:2xx` | A leading `-` negates any term |

A filter is at most 1024 bytes and 32 terms.

```json
{"captures": [{"id": "18a2b3c4d5e6f708", "time": "2026-12-10T10:15:02.123456789Z", "route": "/orders", "method": "POST", "host": "localhost:8080", "path": "/orders", "status": 200, "duration_ms": 1.84, "req_size": 46, "resp_size": 131, "req_truncated": false, "resp_truncated": false}], "count": 1, "stored": 214, "next_before": "…"}
```

A filter that does not parse answers `400` with the reason in `details`.

### `GET /captures/{id}`

One exchange. IDs are 16 hex digits that sort in capture order. A body is a string when it is UTF-8 text and otherwise base64 with `"req_body_encoding": "base64"` (or `resp_body_encoding`) next to it. `req_size` and `resp_size` are the body sizes seen; `req_truncated` and `resp_truncated` say whether the stored body is not the whole body: it was cut at the body limit or, for a request, the upstream answered before the proxy had read the body to its end (then `req_size` counts what was read). `req_header_truncated` and `resp_header_truncated` (present when true) say that the header budget cut the path, the query or a header. Request headers are the client's, before hop-by-hop removal and `X-Forwarded-*`. `upstream` is the upstream's name from the rules (for a route with a literal URL, its scheme and host); `error` says why forwarding failed, when it did, next to the status the client got (`502`, `504`, or `499` when the client left). `replay_of` names the entry a replay was made from. Unknown IDs answer `404`.

```json
{
  "id": "18a2b3c4d5e6f708", "time": "2026-12-10T10:15:02.123456789Z", "route": "/orders", "method": "POST",
  "host": "localhost:8080", "path": "/orders", "upstream": "healthy",
  "req_header": {"Authorization": ["[REDACTED]"], "Content-Type": ["application/json"]},
  "req_body": "{\"item\":\"widget\",\"qty\":2}", "req_truncated": false, "req_size": 28,
  "status": 200, "resp_header": {"Content-Type": ["application/json"]},
  "resp_body": "{…}", "resp_truncated": false, "resp_size": 131, "duration_ms": 1.84
}
```

### `DELETE /captures`

Removes every stored exchange (also from the SQLite file) and answers `{"cleared": 214}`. A state-changing endpoint: foreign browser origins get `403`.

### `POST /captures/{id}/replay`

Sends the captured request again, optionally edited, and answers the new entry and the diff of its response against the original. The body is optional; every field of it is optional too, and an absent field keeps the captured value:

```json
{
  "method": "PUT",
  "path": "/orders/7",
  "query": "verbose=1",
  "headers": {"set": {"Authorization": "Bearer …", "X-Trace": "1"}, "remove": ["X-Debug"]},
  "body": {"item": "widget", "qty": 5}
}
```

- `body` replaces the request body: a JSON string is sent as its text (`"body": "a=1&b=2"`, and `""` sends no body), any other JSON value as its JSON encoding. An absent `body` and `"body": null` keep the captured body. `Content-Length` is computed.
- Each header name may appear once in `headers.set` (names are case-insensitive; `422` otherwise).
- **Where a replay goes.** The request is built in-process and passed to the proxy's own handler, through the whole chain: the routing table in force picks the route and upstream for the method and path, and limits, breaker and faults apply as to live traffic. There is no way to name a target: `path` must be an origin-form path starting with a single `/` (absolute URLs, `//host…`, `?`, `#` and control characters are refused; send the query in `query`), and `Host` cannot be set. Framing and connection headers (`Content-Length`, `Transfer-Encoding`, `Connection`, `Upgrade`, `Te`, `Trailer`, `Keep-Alive`, `Expect`) and forwarding headers (`Forwarded`, `X-Forwarded-*`, which would let an edit spoof the client address to the upstream and to an IP-keyed limit) cannot be set either. The same headers are dropped from the captured request and set again by the proxy where it sets them, so a replayed WebSocket handshake is a plain request and a captured `Expect: 100-continue` does not delay the replay. `CONNECT` is refused.
- **Redacted values.** Their real values were never stored, so they cannot be replayed: redacted headers are left out and listed in `dropped_headers`, redacted query parameters are left out and listed in `dropped_query`. Supply a value under `headers.set`, or the whole query in `query`, to send one. The answer never contains redacted values, supplied ones included: the new entry is redacted like live traffic.
- A request whose captured body is incomplete (`req_truncated`) needs a `body` in the edits, and one whose path, query or headers were cut by the header budget (`req_header_truncated`) cannot be replayed at all (`422` either way): the stored copy is not the request that was sent.

The replay is recorded as a new entry with `replay_of` set. When an earlier stage answers first (an unknown path, a `429`, an open breaker) the entry is recorded all the same, with that answer.

```json
{
  "entry": {"id": "18a2b3c4d5e6f9a0", "route": "/orders", "method": "POST", "path": "/orders", "status": 200, "duration_ms": 1.6, "replay_of": "18a2b3c4d5e6f708", "…": "…"},
  "replay_of": "…",
  "dropped_headers": ["Authorization"],
  "dropped_query": null,
  "diff": {
    "equal": false,
    "body": {"kind": "json", "equal": false, "from_size": 131, "to_size": 131,
             "changes": [{"op": "change", "path": "/echo/qty", "from": 2, "to": 5}]}
  }
}
```

| Status | Meaning |
|---|---|
| `200` | Replayed (whatever the replay's own status); the body is as above |
| `400` | The edits are not a JSON object of the fields above (unknown fields are refused) |
| `404` | No such capture, or capture is disabled |
| `413` | Edits larger than 1 MiB |
| `422` | The edits are invalid (path, query, method or header problems, a header set twice, a truncated body without a replacement) or the captured request line or headers were cut; `details` lists every problem |
| `429` | Four replays are already running; `Retry-After: 1` |

Each replay is bounded by 30 s. A state-changing endpoint: foreign browser origins get `403`.

### `GET /captures/{a}/diff/{b}`

The diff of two entries' responses, from `a` to `b`: `{"from": "a", "to": "b", "diff": {…}}`, with `diff` as in the replay answer. Its fields:

- `equal`: status, headers and body are all equal.
- `status`: `{"from": 200, "to": 503}`, present when the statuses differ.
- `headers`: one `{"name", "from", "to"}` per response header whose values differ (`Date` is ignored); `from` or `to` is absent when the header is missing on that side.
- `body`: `kind` is `json` when both bodies are JSON documents, `text` for other UTF-8 text and `binary` otherwise (then only `equal` and the sizes). A JSON diff lists `changes`, each an `op` (`add`, `remove`, `change`), a JSON pointer `path` (RFC 6901; `""` is the whole document; arrays are compared by index) and the `from` and `to` values. A text diff lists `lines`, each `{"op": "equal" | "add" | "remove", "text"}` with three unchanged lines of context around each change and `{"op": "skip", "count": n}` for the unchanged lines left out. The work is bounded: each body is compared on its first 256 KiB, a JSON diff descends 32 levels (a deeper difference is one change of the whole subtree) and reports at most 200 changes, a text diff at most 400 lines, and when two long texts have little in common the differing middle is shown as removed and added as a whole (`"approximate": true`). `truncated` is set when any of these caps cut the result.
- `body_truncated`: either stored body was cut by the capture body limit, so the body diff covers the stored part only.

## Reloading from the rules file

`SIGHUP` re-reads the rules file (`CHOKEPOINT_CONFIG`) and applies it as a new version (source `sighup`) without a base-version check, since the operator asked for it. An invalid file is logged and the rules in force stay. In Compose: `docker compose kill -s HUP proxy`.
