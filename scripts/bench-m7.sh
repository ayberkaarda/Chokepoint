#!/usr/bin/env bash
# M7 retry budget and hedging benchmark. Two experiments, open-loop load
# (Poisson arrivals, latency measured from the scheduled send time):
#   1. hedging: a heavy-tailed upstream pair (TAIL_RATE of requests take
#      TAIL_LATENCY, the rest BASE_LATENCY); the same load without hedging,
#      hedged after the route's p95 and hedged after a fixed delay. Reports
#      p50/p95/p99/p99.9 and the extra upstream load.
#   2. retry budget: a failing upstream (503) with no retries, unbudgeted
#      retries and budgeted retries. Reports retries/requests against the
#      budget (GATE: budgeted retries/requests <= ratio + reserve/rate).
# Env: RATE, DUR, WARMUP, RETRY_RATE, RETRY_DUR, BASE_LATENCY, TAIL_RATE,
#      TAIL_LATENCY, FIXED_AFTER
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RATE="${RATE:-1000}"
DUR="${DUR:-65s}"
WARMUP="${WARMUP:-5s}"
RETRY_RATE="${RETRY_RATE:-200}"
RETRY_DUR="${RETRY_DUR:-35s}"
BASE_LATENCY="${BASE_LATENCY:-10ms}"
TAIL_RATE="${TAIL_RATE:-0.02}"
TAIL_LATENCY="${TAIL_LATENCY:-300ms}"
FIXED_AFTER="${FIXED_AFTER:-20ms}"
BUDGET_RATIO=0.1
BUDGET_MIN=5
OUT="$ROOT/docs/benchmarks/m7-hedging.md"
SVG="$ROOT/docs/benchmarks/m7-hedging.svg"
HP95_RULE="hedge: { after: p95, max_extra: 1, budget_ratio: 0.1, min_delay: 5ms, max_delay: 200ms }"
HFIX_RULE="hedge: { after: $FIXED_AFTER, max_extra: 1, budget_ratio: 0.1 }"

EXE=""
case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=".exe" ;; esac

WORK="$(mktemp -d)"
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null || true; done
  rm -rf "$WORK"
}
trap cleanup EXIT

cd "$ROOT/engine"
go build -o "$WORK/chokepoint$EXE" ./cmd/chokepoint
go build -o "$WORK/upstream$EXE" ./cmd/upstream
go build -o "$WORK/bench$EXE" ./cmd/bench

TAIL1="127.0.0.1:19101"
TAIL2="127.0.0.1:19102"
FAIL100="127.0.0.1:19103"   # every request 503
FAIL20="127.0.0.1:19104"    # 20% of requests 503

up() { # listen mode args...
  local addr="$1" mode="$2"; shift 2
  UPSTREAM_LISTEN="$addr" "$WORK/upstream$EXE" -mode "$mode" "$@" >"$WORK/up-$addr.log" 2>&1 &
  PIDS+=($!)
}
up "$TAIL1" tail -latency "$BASE_LATENCY" -tail-rate "$TAIL_RATE" -tail-latency "$TAIL_LATENCY"
up "$TAIL2" tail -latency "$BASE_LATENCY" -tail-rate "$TAIL_RATE" -tail-latency "$TAIL_LATENCY"
up "$FAIL100" flaky -error-rate 1 -error-code 503
up "$FAIL20" flaky -error-rate 0.2 -error-code 503

# proxy name port policy-yaml upstream-endpoints
PORT=18100
proxy() {
  local name="$1" policy="$2" eps="$3"
  PORT=$((PORT + 2))
  cat > "$WORK/$name.yaml" <<YAML
version: 1
upstreams:
  pool: { endpoints: [$eps] }
routes:
  - match: { path_prefix: / }
    upstream: pool
$policy
YAML
  CHOKEPOINT_LISTEN="127.0.0.1:$PORT" CHOKEPOINT_ADMIN_LISTEN="127.0.0.1:$((PORT + 1))" \
    CHOKEPOINT_CONFIG="$WORK/$name.yaml" "$WORK/chokepoint$EXE" >"$WORK/proxy-$name.log" 2>&1 &
  PIDS+=($!)
  eval "PX_$name=127.0.0.1:$PORT"
}
TAILS="\"http://$TAIL1\", \"http://$TAIL2\""
proxy hoff  "" "$TAILS"
proxy hp95  "    $HP95_RULE" "$TAILS"
proxy hfix  "    $HFIX_RULE" "$TAILS"
proxy r0    "" "\"http://$FAIL100\""
proxy rfree "    retry: { attempts: 3, budget_ratio: 1, min_per_second: 1000, on: [503], backoff: 1ms }" "\"http://$FAIL100\""
proxy rbud  "    retry: { attempts: 3, budget_ratio: $BUDGET_RATIO, min_per_second: $BUDGET_MIN, on: [503], backoff: 1ms }" "\"http://$FAIL100\""
proxy r20   "" "\"http://$FAIL20\""
proxy rb20  "    retry: { attempts: 3, budget_ratio: $BUDGET_RATIO, min_per_second: $BUDGET_MIN, on: [503], backoff: 1ms }" "\"http://$FAIL20\""

for a in "$TAIL1" "$TAIL2" "$FAIL100" "$FAIL20" "$PX_hoff" "$PX_hp95" "$PX_hfix" "$PX_r0" "$PX_rfree" "$PX_rbud" "$PX_r20" "$PX_rb20"; do
  ok=0
  for _ in $(seq 1 50); do
    if curl -fsS -o /dev/null "http://$a/healthz" 2>/dev/null; then ok=1; break; fi
    sleep 0.2
  done
  [ "$ok" = 1 ] || { echo "not ready: $a"; cat "$WORK"/*.log; exit 1; }
done

B="$WORK/bench$EXE"
TMO=""
command -v timeout >/dev/null 2>&1 && TMO="timeout"
guard() { local s="$1"; shift; if [ -n "$TMO" ]; then timeout "$((s+30))" "$@"; else "$@"; fi; }
field() { sed -n "s/.*\"$1\":\([0-9.eE+-]*\).*/\1/p"; }
code() { sed -n "s/.*\"codes\":{[^}]*\"$1\":\([0-9]*\).*/\1/p"; }
served() { # upstream addresses... -> total requests they answered
  local n=0 s
  for a in "$@"; do
    s="$(curl -fsS "http://$a/healthz" | sed -n 's/.*"served":\([0-9]*\).*/\1/p')"
    n=$((n + s))
  done
  echo "$n"
}

# run proxy rate dur upstreams... -> "sent upstream p50 p95 p99 p999 max ok5xx_errors n2xx n5xx"
run() {
  local px="$1" rate="$2" dur="$3"; shift 3
  local before after j
  before="$(served "$@")"
  j="$(guard "${dur%s}" "$B" -url "http://$px/item" -rate "$rate" -d "$dur" -warmup "$WARMUP" -seed 7 -max-inflight 4096 -json)"
  after="$(served "$@")"
  local n2 n5
  n2="$(echo "$j" | code 200)"
  n5="$(echo "$j" | code 503)"
  echo "$(echo "$j" | field sent) $((after - before)) $(echo "$j" | field p50_ms) $(echo "$j" | field p95_ms) \
$(echo "$j" | field p99_ms) $(echo "$j" | field p999_ms) $(echo "$j" | field max_ms) $(echo "$j" | field errors) \
${n2:-0} ${n5:-0} $(echo "$j" | field skipped)"
}
pct() { awk -v s="$1" -v u="$2" 'BEGIN{printf "%.1f", (u-s)/s*100}'; }
ms() { awk -v v="$1" 'BEGIN{printf "%.1f", v}'; }

echo "hedging: off..." >&2
read -r H0_S H0_U H0_50 H0_95 H0_99 H0_999 H0_MAX H0_E H0_OK H0_5 H0_SK <<<"$(run "$PX_hoff" "$RATE" "$DUR" "$TAIL1" "$TAIL2")"
echo "hedging: after p95..." >&2
read -r H1_S H1_U H1_50 H1_95 H1_99 H1_999 H1_MAX H1_E H1_OK H1_5 H1_SK <<<"$(run "$PX_hp95" "$RATE" "$DUR" "$TAIL1" "$TAIL2")"
echo "hedging: after $FIXED_AFTER..." >&2
read -r H2_S H2_U H2_50 H2_95 H2_99 H2_999 H2_MAX H2_E H2_OK H2_5 H2_SK <<<"$(run "$PX_hfix" "$RATE" "$DUR" "$TAIL1" "$TAIL2")"

echo "retries: none..." >&2
read -r R0_S R0_U _ _ _ _ _ R0_E R0_OK R0_5 _ <<<"$(run "$PX_r0" "$RETRY_RATE" "$RETRY_DUR" "$FAIL100")"
echo "retries: unbudgeted..." >&2
read -r R1_S R1_U _ _ _ _ _ R1_E R1_OK R1_5 _ <<<"$(run "$PX_rfree" "$RETRY_RATE" "$RETRY_DUR" "$FAIL100")"
echo "retries: budgeted..." >&2
read -r R2_S R2_U _ _ _ _ _ R2_E R2_OK R2_5 _ <<<"$(run "$PX_rbud" "$RETRY_RATE" "$RETRY_DUR" "$FAIL100")"
echo "retries: none, 20% failing..." >&2
read -r R3_S R3_U _ _ _ _ _ R3_E R3_OK R3_5 _ <<<"$(run "$PX_r20" "$RETRY_RATE" "$RETRY_DUR" "$FAIL20")"
echo "retries: budgeted, 20% failing..." >&2
read -r R4_S R4_U _ _ _ _ _ R4_E R4_OK R4_5 _ <<<"$(run "$PX_rb20" "$RETRY_RATE" "$RETRY_DUR" "$FAIL20")"

# Gate 1: budgeted retries/requests <= ratio + reserve/rate (both rows).
LIMIT="$(awk -v r="$BUDGET_RATIO" -v m="$BUDGET_MIN" -v q="$RETRY_RATE" 'BEGIN{printf "%.1f", (r + m/q)*100}')"
# Gate 2 (dead upstream): no successes feed the budget, so only the reserve
# is left: min_per_second over the run plus one window of 10 s. A budget fed
# by every request would allow about ratio + reserve/rate (Gate 1's limit).
DEAD_LIMIT="$(awk -v m="$BUDGET_MIN" -v d="${RETRY_DUR%s}" -v s="$R2_S" 'BEGIN{printf "%.1f", m*(d+10)/s*100}')"
STATUS="PASS"
for row in "$R2_S $R2_U" "$R4_S $R4_U"; do
  set -- $row
  awk -v s="$1" -v u="$2" -v l="$LIMIT" 'BEGIN{exit !((u-s)/s*100 > l)}' && STATUS="FAIL"
done
DEAD_STATUS="PASS"
awk -v s="$R2_S" -v u="$R2_U" -v l="$DEAD_LIMIT" 'BEGIN{exit !((u-s)/s*100 > l)}' && DEAD_STATUS="FAIL"

# Tail latency chart: latency by percentile, log scale, one line per rule.
svg() {
  awk -v a="$H0_50 $H0_95 $H0_99 $H0_999" -v b="$H1_50 $H1_95 $H1_99 $H1_999" -v c="$H2_50 $H2_95 $H2_99 $H2_999" \
      -v fixed="$FIXED_AFTER" -v rate="$RATE" -v tail="$TAIL_RATE" -v tl="$TAIL_LATENCY" -v base="$BASE_LATENCY" '
  function y(v) { return T + H - (log(v) - log(lo)) / (log(hi) - log(lo)) * H }
  function x(i) { return L + 40 + i * (W - 80) / 3 }
  function series(vals, color, label, dash, below,   v, n, i, d) {
    n = split(vals, v, " ")
    d = ""
    for (i = 1; i <= n; i++) d = d (i == 1 ? "M" : " L") sprintf("%.1f %.1f", x(i - 1), y(v[i]))
    printf "<path d=\"%s\" fill=\"none\" stroke=\"%s\" stroke-width=\"2.5\"%s/>\n", d, color, dash
    for (i = 1; i <= n; i++) {
      printf "<circle cx=\"%.1f\" cy=\"%.1f\" r=\"4\" fill=\"%s\"/>\n", x(i - 1), y(v[i]), color
      printf "<text x=\"%.1f\" y=\"%.1f\" class=\"val\" fill=\"%s\" text-anchor=\"middle\">%.0f</text>\n", x(i - 1), y(v[i]) + (below ? 18 : -9), color, v[i]
    }
    printf "<text x=\"%.1f\" y=\"%.1f\" class=\"lab\" fill=\"%s\">%s</text>\n", x(n - 1) + 12, y(v[n]) + 4, color, label
  }
  BEGIN {
    Wd = 720; Ht = 400; L = 64; T = 64; W = 470; H = 270; lo = 5; hi = 500
    printf "<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 %d %d\" width=\"%d\" height=\"%d\" role=\"img\" aria-labelledby=\"t d\">\n", Wd, Ht, Wd, Ht
    printf "<title id=\"t\">Tail latency with and without hedging</title>\n"
    printf "<desc id=\"d\">Latency at p50, p95, p99 and p99.9 for %s req/s against upstreams where %s of requests take %s; generated by scripts/bench-m7.sh.</desc>\n", rate, tail, tl
    print "<style>text{font-family:system-ui,-apple-system,Segoe UI,sans-serif;fill:#3c4043}.ax{font-size:12px;fill:#5f6368}.val{font-size:11px;font-weight:600}.lab{font-size:12px;font-weight:600}.h{font-size:15px;font-weight:600;fill:#202124}.s{font-size:12px;fill:#5f6368}</style>"
    printf "<rect width=\"%d\" height=\"%d\" fill=\"#ffffff\"/>\n", Wd, Ht
    printf "<text x=\"%d\" y=\"26\" class=\"h\">Hedging cuts the tail: latency by percentile (ms, log scale)</text>\n", L - 40
    printf "<text x=\"%d\" y=\"46\" class=\"s\">%s req/s open loop; upstreams answer in %s, %s%% of requests take %s</text>\n", L - 40, rate, base, tail * 100, tl
    split("5 10 20 50 100 200 500", g, " ")
    for (i = 1; i <= 7; i++) {
      printf "<line x1=\"%d\" x2=\"%d\" y1=\"%.1f\" y2=\"%.1f\" stroke=\"#e8eaed\"/>\n", L, L + W, y(g[i]), y(g[i])
      printf "<text x=\"%d\" y=\"%.1f\" class=\"ax\" text-anchor=\"end\">%s</text>\n", L - 8, y(g[i]) + 4, g[i]
    }
    split("p50 p95 p99 p99.9", pl, " ")
    for (i = 1; i <= 4; i++) printf "<text x=\"%.1f\" y=\"%d\" class=\"ax\" text-anchor=\"middle\">%s</text>\n", x(i - 1), T + H + 22, pl[i]
    printf "<line x1=\"%d\" x2=\"%d\" y1=\"%d\" y2=\"%d\" stroke=\"#9aa0a6\"/>\n", L, L + W, T + H, T + H
    series(a, "#80868b", "no hedging", " stroke-dasharray=\"6 4\"", 0)
    series(c, "#e37400", "hedge after " fixed, "", 0)
    series(b, "#1a73e8", "hedge after p95", "", 1)
    print "</svg>"
  }'
}
svg > "$SVG"
okp() { awk -v o="$1" -v f="$2" 'BEGIN{printf "%.1f", (o+f > 0) ? o/(o+f)*100 : 0}'; }

CPU="unknown"
if [ -r /proc/cpuinfo ]; then
  CPU="$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ *//')"
fi
CORES="$(nproc 2>/dev/null || echo "${NUMBER_OF_PROCESSORS:-?}")"
RUNTIME="host"
if [ -f /.dockerenv ] || grep -qs docker /proc/1/cgroup 2>/dev/null; then RUNTIME="container ($CORES CPUs visible)"; fi
GOV="$(go version | awk '{print $3}')"
DATE="$(date -u +%Y-%m-%d)"

mkdir -p "$(dirname "$OUT")"
cat > "$OUT" <<MD
# M7 retry budgets and hedging

Date: $DATE. Design: [ADR-0008](../adr/0008-retry-budgets-and-hedging.md).

Open-loop load with Poisson arrivals (seed 7); latency is measured from each request's scheduled send time to the end of its body, so queueing in the generator is not hidden ([ADR-0006](../adr/0006-coordinated-omission.md)). The first $WARMUP of every run is not counted. Upstreams, proxies and the load generator share one machine over loopback. Extra upstream load is (requests the upstreams answered − requests sent) / requests sent, read from the upstreams' own counters.

## Hedging against a heavy tail

![Latency by percentile with and without hedging](m7-hedging.svg)

The chart is generated by the benchmark from the table below (a static SVG; the live per-route chart comes with the dashboard in P6).

Two \`tail\` upstreams behind one route: each request takes $BASE_LATENCY, except ${TAIL_RATE} of them ($(awk -v t="$TAIL_RATE" 'BEGIN{printf "%g", t*100}')%) that take $TAIL_LATENCY. $RATE req/s for $DUR, same load in every row; the hedge goes to the other endpoint.

| Route rule | p50 (ms) | p95 (ms) | p99 (ms) | p99.9 (ms) | max (ms) | extra upstream load | 2xx | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| no hedging | $(ms "$H0_50") | $(ms "$H0_95") | $(ms "$H0_99") | $(ms "$H0_999") | $(ms "$H0_MAX") | $(pct "$H0_S" "$H0_U")% | $H0_OK | $H0_E |
| \`$HP95_RULE\` | $(ms "$H1_50") | $(ms "$H1_95") | $(ms "$H1_99") | $(ms "$H1_999") | $(ms "$H1_MAX") | $(pct "$H1_S" "$H1_U")% | $H1_OK | $H1_E |
| \`$HFIX_RULE\` | $(ms "$H2_50") | $(ms "$H2_95") | $(ms "$H2_99") | $(ms "$H2_999") | $(ms "$H2_MAX") | $(pct "$H2_S" "$H2_U")% | $H2_OK | $H2_E |

With hedging, a request that drew the slow path is answered by its hedge, sent one delay later to the other endpoint: its latency becomes about delay + $BASE_LATENCY instead of $TAIL_LATENCY. The p95 delay follows the route's upstream time to response headers (clamped to [5ms, 200ms], re-read every second); the budget caps hedges at 10% of requests. A request is still slow only when both copies draw the tail (about (${TAIL_RATE})² of requests).

## Retry budget against a failing upstream

\`flaky\` upstreams answering 503, $RETRY_RATE req/s for $RETRY_DUR. Retry rule: \`attempts: 3, on: [503]\`; the budgeted rows add \`budget_ratio: $BUDGET_RATIO, min_per_second: $BUDGET_MIN\` (the unbudgeted row uses \`budget_ratio: 1, min_per_second: 1000\`, which never binds at this rate). Retries/requests is the extra upstream load; the 2xx share is over the requests counted after the warm-up.

| Upstream | Route rule | requests sent | upstream attempts | retries / requests | 2xx share (counted) |
|---|---|---:|---:|---:|---:|
| 100% 503 | no retry | $R0_S | $R0_U | $(pct "$R0_S" "$R0_U")% | $(okp "$R0_OK" "$R0_5")% |
| 100% 503 | retry, unbudgeted | $R1_S | $R1_U | $(pct "$R1_S" "$R1_U")% | $(okp "$R1_OK" "$R1_5")% |
| 100% 503 | retry, budget $BUDGET_RATIO + $BUDGET_MIN/s | $R2_S | $R2_U | **$(pct "$R2_S" "$R2_U")%** | $(okp "$R2_OK" "$R2_5")% |
| 20% 503 | no retry | $R3_S | $R3_U | $(pct "$R3_S" "$R3_U")% | $(okp "$R3_OK" "$R3_5")% |
| 20% 503 | retry, budget $BUDGET_RATIO + $BUDGET_MIN/s | $R4_S | $R4_U | **$(pct "$R4_S" "$R4_U")%** | $(okp "$R4_OK" "$R4_5")% |

Gate: budgeted retries/requests ≤ ratio + reserve/rate = ${LIMIT}% - **$STATUS**

Gate (budget fed by successes): with a dead upstream, budgeted retries/requests ≤ reserve only = $BUDGET_MIN/s × (${RETRY_DUR} + 10s window) / requests sent = ${DEAD_LIMIT}% - **$DEAD_STATUS**. A budget fed by every request would allow about ${LIMIT}% here, so this row tells the two designs apart.

Without a budget, a dead upstream receives three times the traffic. With the budget, the retry bucket is fed by successful requests only: when everything fails it holds only the reserve ($BUDGET_MIN retries/s), so retries stay near the reserve's share. When 20% fail, the budget still turns part of the failures into successes while keeping retries within the cap. A retry here goes to the same (only) endpoint; with several endpoints it would go to another one.

## Machine

- CPU: $CPU
- Cores (logical): $CORES
- OS: $(uname -sr) ($(uname -m))
- Runtime: $RUNTIME
- Go: $GOV

## Reproduce

\`\`\`
scripts/bench-m7.sh
\`\`\`
MD

cat "$OUT"
[ "$STATUS" = "PASS" ] || { echo "budgeted retries exceeded ${LIMIT}%" >&2; exit 1; }
[ "$DEAD_STATUS" = "PASS" ] || { echo "retries against a dead upstream exceeded the reserve (${DEAD_LIMIT}%)" >&2; exit 1; }
