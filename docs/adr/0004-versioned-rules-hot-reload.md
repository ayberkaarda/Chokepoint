# ADR-0004: Versioned rules with atomic hot reload

- Status: Accepted
- Date: 2026-12-10
- Phase: P3

## Context

Rules change at runtime from the admin API (and the dashboard's rule editor) without a restart. The P3 acceptance target is "changing a rule under 2k rps load causes zero 5xx from the proxy itself". Three things make that harder than swapping a struct:

- A request reads the routing table once at route match, but its limiter, breaker, timeouts and upstream pool are used for the rest of its life, possibly seconds later and after several more changes.
- Limiter tokens and breaker windows are state. Resetting them on every unrelated edit would let a burst through a limited route or close an open breaker.
- Two editors (two dashboard tabs, a script and a person) can change the rules at the same time; the second must not silently undo the first.

## Decision

**One immutable snapshot, swapped whole.** A rule set is validated, then compiled into a routing table: routes in match order, each with its upstream pool, timeouts and policy state (limiter, breaker). The table is never modified after compilation; the proxy holds it behind an `atomic.Pointer` and route match loads it once per request. A request keeps the `*Route` it matched, so it finishes with the timeouts, pool, limiter and breaker of the version it started on, while the next request sees the new table. Nothing is drained, closed or locked on the request path:

- Upstream pools are endpoint lists with a round-robin counter. Connections belong to the one shared transport, keyed by host, so a reload neither opens nor closes a connection.
- Compilation runs under a mutex that serialises writers only; readers never take it.

**State carries over by route identity.** A route's identity is its path prefix plus its sorted, de-duplicated methods. When a new table is compiled, a route whose identity and policy settings are unchanged takes over the previous route's limiter and breaker objects; a changed or new route starts fresh, and a removed route's breaker stops being reported. Timeouts and upstream changes do not reset policy state. This is the P2 mechanism (`proxy.Policies`), now driven by the rule store.

**A rule store with versions.** `internal/rules.Store` holds the version in force and a bounded history (50 versions by default, `CHOKEPOINT_RULES_HISTORY`). Each version records its number, time, source (`file`, `sighup`, `api`, `rollback`), an optional note and the rule set. Applying a rule set validates it, assigns the next number, compiles and swaps it, appends it to the history and then runs a hook, all under the store's lock, so versions are applied strictly in order. Rollback re-applies a kept version's rules as a new version rather than moving the pointer back, so the history stays linear and every state the proxy was in has a number. The `version` field of a submitted document is ignored: numbers are assigned by the store, so they cannot collide or go backwards.

**Optimistic concurrency.** Every write names the version it was based on (`If-Match: "<n>"`, the `ETag` of `GET /rules`, or `base_version` in a `PUT` body). The store compares it with the current number under its lock: a stale write gets `409` with the current version and changes nothing; a write without a base gets `428`. A reload from the rules file on `SIGHUP` skips the check, since the operator asked for exactly that file. Rollback accepts its base only in `If-Match`, which a cross-site HTML form cannot send.

**Forgetting removed routes.** After each swap the hook drops state kept per route label for labels no longer in force: the stats engine's per-route ring (`stats.Forget`) and the cached metric attribute sets of the request and policy metrics (`Prune`, the deferred P1 review item). A request still in flight on a removed route may record once more after that; the next reload sweeps such leftovers, and the admin API lists only routes in force, so they are never reported. (The OpenTelemetry SDK keeps its own series for labels it has seen; that is bounded by the SDK's cardinality limit and is not this cache.)

**History is in memory only.** Changes made through the API are not written back to the rules file, and the history is lost on restart: the proxy starts from the file again. Persisting versions (to the file, to Redis or to SQLite) is left for later; for a single-node demo and a development tool the file stays the source of truth, and the API is the live editor on top of it. Each replica has its own store, so in a multi-replica deployment an API change applies to the replica that received it; sharing rules between replicas needs the persistence above.

**Admin API surface.** REST for rules, versions, rollback and statistics, plus a WebSocket that pushes one statistics frame per second ([API reference](../api.md)). The WebSocket library is `github.com/coder/websocket`, pinned to v1.8.15: it is maintained, has origin checking and context-aware writes, and v1.8.15 is the newest release that builds with Go 1.24 (v1.8.16 requires Go 1.26). Frames are timed just after each wall-clock second ends and carry the last complete second and the last minute of complete seconds: the stats engine never reports the running second, whose partial count would otherwise scale "requests per second" by the moment the frame happened to be built. The frame is encoded once per tick and offered to every client without blocking; a client two frames behind is closed with `1008` (a bounded close handshake on that client's own goroutine), a write that takes over 5 s ends the connection, the number of clients is capped, and shutdown closes them with `1001` (the hijacked connections are not tracked by `http.Server.Shutdown`, so the admin handler drains them itself). 

**Admin API protection.** Loopback binding alone does not protect a local HTTP API from the browser of the developer running it: under DNS rebinding a malicious page's own host name resolves to 127.0.0.1, and its requests carry that name in both `Origin` and `Host`. So every request except `GET /healthz` must name an allowed `Host` (loopback names and the Compose service name `proxy` by default, `CHOKEPOINT_ADMIN_HOSTS` to change them); with `CHOKEPOINT_ADMIN_TOKEN` set every request except `GET /healthz` also needs the bearer token (compared in constant time), reads included, since rules reveal internal topology; state-changing endpoints and `/ws` refuse foreign browser origins in any case; Compose publishes the admin port on loopback only. Credentials in upstream URLs are never served: the user information is replaced by `xxxxx` in every rules document the API returns, and a document sent back with that placeholder gets the stored credentials of the same upstream restored (a placeholder that matches nothing is refused), so the read-edit-write round trip of a rule editor keeps them.

**Bounded rule documents.** A rules document is decoded strictly: YAML anchors and aliases are refused before decoding (one anchored list referenced a few hundred times turns 16 KB into hundreds of thousands of endpoints and gigabytes of allocation), every list or mapping is capped at 2000 entries and the tree at 131,072 nodes before anything is re-encoded or decoded into rules, the request body at 256 KiB and decoding runs one document at a time (a flat list in a large body would otherwise cost about a thousand times its size in memory), unknown fields are refused (a typo must not silently drop a policy), only one document is read, a `PUT` without a `routes` field is refused (an empty body must not remove every route), and a rule set is capped at 1000 routes, 1000 upstreams, 64 endpoints per upstream, and 16 methods and 16 faults per route. Validation reports at most 50 problems plus a count of the rest. The same decoder reads the rules file at start-up and on `SIGHUP`, which is registered before anything else so an early signal cannot kill the process.

## Verification

- `internal/rules` has a race-detector test that swaps among three rule sets more than 300 times while 16 clients send requests to a route present in all of them, with limiter and breaker toggles, an upstream definition change and a route added and removed; every request must be answered 200, and the route's statistics must count every request across all swaps.
- `scripts/bench-p3-reload.sh` runs the acceptance in Docker: 2000 req/s of open-model load to one route for 40 s while the rule set is replaced through `PUT /rules` every 250 ms (and, in a second run, every 20 ms), with a healthy upstream that never answers 5xx. It also proves the data plane really switched: after every applied change it probes a route that exists in two of the three rule sets and must get 200 or 404 accordingly, the rule version must advance by exactly the number of changes, and the `/ws` frames must see the version move. Results: [docs/benchmarks/p3-hot-reload.md](../benchmarks/p3-hot-reload.md).

## Consequences

- A reload costs one compilation (microseconds for tens of routes) and one pointer store; it never waits for in-flight requests, and an old table is freed by the garbage collector when its last request finishes.
- Changing a route's policy settings resets that route's limiter or breaker by design. Editing timeouts or upstreams does not.
- API changes do not survive a restart and are per replica until rules are persisted.
- Route labels in statistics and metrics are path prefixes. Two routes that share a prefix and differ in methods share one label, as in P2's metrics.
