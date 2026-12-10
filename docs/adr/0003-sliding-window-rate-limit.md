# ADR-0003: Weighted sliding-window counter in Redis for shared rate limits

- Status: Accepted
- Date: 2026-12-10
- Phase: P2

## Context

A route's `rate_limit` must hold across every proxy replica: "two proxy replicas share a 100 rps limit within ±5% under load" is the P2 acceptance target. Each replica sees only part of the traffic, so the count has to live in shared state, and the check sits on the hot path of every limited request. Four designs were considered:

| Design | Shared state per key | Round trips per request | Accuracy |
|---|---|---|---|
| Fixed window counter (`INCR` + `EXPIRE`) | 1 integer | 1 | Up to 2x the limit across a window boundary |
| Sliding window log (sorted set of timestamps) | 1 entry per admitted request | 1 (Lua) | Exact, but memory and CPU grow with the limit |
| Token bucket or GCRA in Redis | 1-2 values | 1 (Lua) | Exact for its own model |
| Weighted sliding-window counter | 2 integers | 1 (Lua) | Approximate, bounded, exact under steady load |

A plain `GET` then `INCR` from the proxy would also race between replicas: two of them can read the same count and both admit.

## Decision

The shared limiter (`algo: sliding_window`) is a weighted sliding-window counter evaluated by one Lua script, so the whole decision is a single atomic round trip (`EVALSHA`, falling back to `EVAL` once per connection when the script is not cached).

- Time is cut into fixed windows of the configured length. Redis keeps one counter per window per key; each counter expires after two windows plus a second.
- The estimate for the sliding window that ends now is `previous * (window - elapsed) / window + current`, where `elapsed` is how far into the current window we are. A request is admitted, and the current counter incremented, when the estimate is below the limit.
- The script reads the Redis server clock (`TIME`), so every replica uses the same window boundaries whatever its own clock says. Tests pass their own time instead to drive the script deterministically.
- Keys are `chokepoint:rl:<route id>:w<window in µs>:{<key>}:<window index>`. The route ID is the path prefix plus the sorted, de-duplicated methods, so method order in the rule file does not change it. Key parts go through one normalisation used by both limiters: `r:<value>` when the value is at most 32 bytes, otherwise `s:<hex of the first 16 bytes of its SHA-256>`. The two prefixes keep the raw and the hashed forms apart, so they can never collide, and no client-supplied value makes a key longer than a few dozen bytes.
- Every counter expires two windows plus one second after its last increment, so it is still there when it is read as the previous window, and Redis memory is bounded by time: at most two counters per active key.
- The script builds the second window key itself instead of receiving it in `KEYS`, so it targets a single Redis node (standalone or behind Sentinel), not Redis Cluster.
- The script also returns the remaining budget, the time until a request would be admitted (for `Retry-After`) and the time until the window resets.
- Client IPs (`key: ip`) are the connection's peer address; IPv6 addresses are reduced to their /64, the block one client typically controls, so rotating addresses inside it does not buy fresh budgets.

The local limiter (`algo: token_bucket`) needs no shared state. It is a token bucket in its equivalent theoretical-arrival-time form (GCRA): one `int64` per key advanced with compare-and-swap, so it is lock-free. The burst is the limit and the bucket refills `limit` tokens per window. Per-key buckets live in 64 independently locked shards, each a small LRU; at most 65,536 keys are kept and the least recently used one is dropped when a shard is full. A dropped key starts again with a full bucket, so a flood of new keys can make the limiter more lenient for the keys it evicts, but never makes it reject a client it has not seen.

Rejected requests get `429` with `Retry-After` (whole seconds, at least 1). Every decided request carries `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (seconds until the limit is fully replenished).

### Failure mode: degrade to a local limit

When Redis errors, does not answer within the timeout (`CHOKEPOINT_REDIS_TIMEOUT`, default 100 ms) or no pooled connection is free within that time, the request is decided by a local fallback in the replica: a per-key token bucket with the same limit and window. The limit is never lifted. While degraded it holds per replica instead of across all of them, so N replicas admit up to N times the limit between them, and a replica's local count starts from zero.

Each such request increments `chokepoint_ratelimit_backend_errors_total`, and a warning is logged at most once every 10 seconds with the number of suppressed repeats. After a backend failure the limiter skips Redis for one second (each call during that time is decided locally and counted), so an outage costs one timeout per second per route instead of one per request. A pool timeout does not start the back-off: it means this replica is busy, not that Redis is down. The proxy's own `408` and `400` for a stalled or malformed request body, like its `503` while draining, are ignored by the breaker. A cancelled client request is not counted as a backend failure.

Two simpler choices were rejected. Failing closed (429 for everyone) turns a Redis outage into a full outage of every limited route. Failing open (admit everything) can be triggered by the load the limiter exists to stop: an earlier version did that, and a review showed that about 8,000 concurrent callers exhausting a 10-connection pool were enough to make it admit 36,151 of 40,000 requests against a limit of 100. With the local fallback the same flood is still held to the per-replica limit; a test drives 4,000 concurrent callers through a 2-connection pool and checks that at most twice the limit is admitted (shared plus local).

The client pool is sized explicitly (`CHOKEPOINT_REDIS_POOL_SIZE`, default the larger of 64 and 10 per CPU) and waits for a connection at most half the call timeout, so a saturated pool surfaces as a pool timeout (no back-off) well before the call deadline. `REDIS_USERNAME`, `REDIS_PASSWORD` and `REDIS_TLS` cover managed instances that require authentication or TLS.

When no Redis address is configured at all (`REDIS_ADDR` empty), `sliding_window` routes use a local token bucket per replica and the proxy logs a warning at start-up.

### Redis requirements

Use a dedicated Redis (or database) for limiter state with `maxmemory-policy volatile-ttl` or `allkeys-lru`. Every key has a TTL, so either policy only ever drops counters that are about to expire anyway. With `noeviction`, a memory limit reached under a key flood turns into write errors, and the limiter degrades to local limits until memory frees up. Header keys (`key: header:<Name>`) are meant for authenticated identities such as API keys: an anonymous client can invent values, and each value costs two small counters in Redis for two windows.

## Accuracy

The weighted counter assumes the previous window's requests were spread evenly. Its bounds:

- No fixed window ever counts more than the limit (the estimate includes the current count in full), so no interval of one window length admits more than twice the limit. A property test against a real Redis checks both bounds over seeded random arrival patterns with bursts and idle gaps.
- Under sustained overload the estimate settles at exactly the limit per window: the previous window contributes `limit * (1 - elapsed/window)`, so the current window admits `limit * elapsed/window`, evenly spread.
- The error comes from uneven traffic: a burst at the end of one window followed by a burst at the start of the next can admit more or less than the limit over that sliding interval. Cloudflare's published analysis of the same algorithm found about 0.003% of requests wrongly allowed or limited on real traffic.

Measured in the two-replica benchmark ([results](../benchmarks/p2-limiter-accuracy.md), `scripts/bench-p2-limiter.sh`): 400 req/s offered, alternating between two replicas, for 40 s with 5 s of warm-up. Both evenly spaced and Poisson arrivals are measured, and both must land within 95 to 105 admitted requests per second. A local token bucket in the same setup admits about 200 req/s (100 per replica), which is why the shared limit needs Redis.

The first implementation admitted while `estimate + 1 <= limit`. Under overload that settled one request short of the limit each window (99 req/s), because the weighted previous count is fractional just before the window ends. The admission rule is now `estimate < limit`, which keeps the fixed-window bound and settles at exactly the limit.

## Consequences

- One Redis round trip and two small integers per key and window; memory does not grow with the limit.
- The limit is approximate for bursty traffic at window boundaries and exact under steady load; the bounds above are tested.
- A Redis outage turns the shared limit into a per-replica limit for its duration but never blocks traffic and never lifts the limit; operators watch `chokepoint_ratelimit_backend_errors_total`.
- Limiter and breaker state are built when the routing table is compiled and live in the compiled route, so they are swapped atomically with the rules. A route whose ID (path prefix and methods) and policy settings are unchanged keeps its limiter and breaker across a reload.
