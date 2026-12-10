#!/usr/bin/env bash
# P4 capture overhead. The P1 gate (proxied throughput within 15% of direct
# against an upstream with a 2 ms service time, see ADR-0002) measured with
# capture off, capture on (memory) and capture on with SQLite, for GET
# requests without a body and for POST requests with a JSON body of
# BODY_SIZE bytes that the upstream echoes back; plus the added latency at
# low concurrency against a zero-latency upstream (report only). The gate is
# the P1 one, GET requests, with capture on (memory and SQLite); the POST
# body case is reported against the same 15% line but does not fail the run,
# since the proxy without capture already sits close to it there.
# Env: RUNS, CONC, LOW_CONC, DUR, WARMUP, SERVICE_TIME, MAX_OVERHEAD,
#      CAPTURE_CAPACITY, CAPTURE_BODY_LIMIT, BODY_SIZE
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUNS="${RUNS:-3}"
CONC="${CONC:-64}"
LOW_CONC="${LOW_CONC:-8}"
DUR="${DUR:-10s}"
WARMUP="${WARMUP:-3s}"
SERVICE_TIME="${SERVICE_TIME:-2ms}"
MAX_OVERHEAD="${MAX_OVERHEAD:-15}"
CAPTURE_CAPACITY="${CAPTURE_CAPACITY:-1000}"
CAPTURE_BODY_LIMIT="${CAPTURE_BODY_LIMIT:-65536}"
BODY_SIZE="${BODY_SIZE:-2048}"
UP0="127.0.0.1:19101"   # zero-latency upstream
UP2="127.0.0.1:19102"   # fixed service time upstream
P0OFF="127.0.0.1:18180" # proxies: zero-latency / service time, capture off / on
P0ON="127.0.0.1:18182"
P2OFF="127.0.0.1:18184"
P2ON="127.0.0.1:18186"
P2SQL="127.0.0.1:18188"
OUT="$ROOT/docs/benchmarks/p4-capture-overhead.md"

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

rules() { # file upstream-addr
  cat > "$1" <<YAML
version: 1
upstreams:
  healthy: { url: "http://$2" }
routes:
  - match: { path_prefix: / }
    upstream: healthy
YAML
}
rules "$WORK/rules0.yaml" "$UP0"
rules "$WORK/rules2.yaml" "$UP2"

UPSTREAM_LISTEN="$UP0" "$WORK/upstream$EXE" -mode healthy >"$WORK/up0.log" 2>&1 &
PIDS+=($!)
UPSTREAM_LISTEN="$UP2" "$WORK/upstream$EXE" -mode healthy -latency "$SERVICE_TIME" >"$WORK/up2.log" 2>&1 &
PIDS+=($!)

start_proxy() { # listen admin rules capture [sqlite-file]
  CHOKEPOINT_LISTEN="$1" CHOKEPOINT_ADMIN_LISTEN="$2" CHOKEPOINT_CONFIG="$3" \
    CHOKEPOINT_CAPTURE="$4" CHOKEPOINT_CAPTURE_CAPACITY="$CAPTURE_CAPACITY" \
    CHOKEPOINT_CAPTURE_SQLITE="${5:-}" \
    CHOKEPOINT_CAPTURE_BODY_LIMIT="$CAPTURE_BODY_LIMIT" \
    "$WORK/chokepoint$EXE" >"$WORK/proxy-$1.log" 2>&1 &
  PIDS+=($!)
}
start_proxy "$P0OFF" "127.0.0.1:18181" "$WORK/rules0.yaml" false
start_proxy "$P0ON"  "127.0.0.1:18183" "$WORK/rules0.yaml" true
start_proxy "$P2OFF" "127.0.0.1:18185" "$WORK/rules2.yaml" false
start_proxy "$P2ON"  "127.0.0.1:18187" "$WORK/rules2.yaml" true
start_proxy "$P2SQL" "127.0.0.1:18189" "$WORK/rules2.yaml" true "$WORK/captures.db"

for a in "$UP0" "$UP2" "$P0OFF" "$P0ON" "$P2OFF" "$P2ON" "$P2SQL"; do
  ok=0
  for _ in $(seq 1 50); do
    if curl -fsS -o /dev/null "http://$a/healthz" 2>/dev/null; then ok=1; break; fi
    sleep 0.2
  done
  [ "$ok" = 1 ] || { echo "not ready: $a"; cat "$WORK"/*.log; exit 1; }
done

B="$WORK/bench$EXE"
DUR_S="${DUR%s}"
WARM_S="${WARMUP%s}"
TMO=""
command -v timeout >/dev/null 2>&1 && TMO="timeout"
guard() { local s="$1"; shift; if [ -n "$TMO" ]; then timeout "$((s+30))" "$@"; else "$@"; fi; }
field() { sed -n "s/.*\"$1\":\([0-9.eE+-]*\).*/\1/p"; }

run_set() { # addr concurrency [body-size] -> "rps p50 p95 p99 errs" per run
  guard "$WARM_S" "$B" -url "http://$1/bench" -c "$2" -d "$WARMUP" -body-size "${3:-0}" >/dev/null
  for _ in $(seq 1 "$RUNS"); do
    j="$(guard "$DUR_S" "$B" -url "http://$1/bench" -c "$2" -d "$DUR" -body-size "${3:-0}" -json)"
    echo "$(echo "$j" | field rps) $(echo "$j" | field p50_ms) $(echo "$j" | field p95_ms) $(echo "$j" | field p99_ms) $(echo "$j" | field errors)"
  done
}
# median per column, summed errors, then the lowest and highest req/s
summ() {
  awk '{for(i=1;i<=5;i++)v[i,NR]=$i; n=NR}
  END{for(i=1;i<=4;i++){for(a=1;a<=n;a++)for(b=a+1;b<=n;b++)if(v[i,b]<v[i,a]){t=v[i,a];v[i,a]=v[i,b];v[i,b]=t}
      med[i]=v[i,int((n+1)/2)]}
    e=0;for(a=1;a<=n;a++)e+=v[5,a];
    printf "%.0f %.3f %.3f %.3f %d %.0f-%.0f\n",med[1],med[2],med[3],med[4],e,v[1,1],v[1,n]}'
}
measure() { echo "$1 (c=$3)..." >&2; run_set "$2" "$3" "${4:-0}" | summ; }

read -r S_D_RPS S_D_P50 S_D_P95 S_D_P99 S_D_ERR S_D_RNG <<<"$(measure "GET direct" "$UP2" "$CONC")"
read -r S_OFF_RPS S_OFF_P50 S_OFF_P95 S_OFF_P99 S_OFF_ERR S_OFF_RNG <<<"$(measure "GET capture off" "$P2OFF" "$CONC")"
read -r S_ON_RPS S_ON_P50 S_ON_P95 S_ON_P99 S_ON_ERR S_ON_RNG <<<"$(measure "GET capture on" "$P2ON" "$CONC")"
read -r S_SQL_RPS S_SQL_P50 S_SQL_P95 S_SQL_P99 S_SQL_ERR S_SQL_RNG <<<"$(measure "GET capture on, SQLite" "$P2SQL" "$CONC")"
read -r B_D_RPS B_D_P50 B_D_P95 B_D_P99 B_D_ERR B_D_RNG <<<"$(measure "POST direct" "$UP2" "$CONC" "$BODY_SIZE")"
read -r B_OFF_RPS B_OFF_P50 B_OFF_P95 B_OFF_P99 B_OFF_ERR B_OFF_RNG <<<"$(measure "POST capture off" "$P2OFF" "$CONC" "$BODY_SIZE")"
read -r B_ON_RPS B_ON_P50 B_ON_P95 B_ON_P99 B_ON_ERR B_ON_RNG <<<"$(measure "POST capture on" "$P2ON" "$CONC" "$BODY_SIZE")"
read -r B_SQL_RPS B_SQL_P50 B_SQL_P95 B_SQL_P99 B_SQL_ERR B_SQL_RNG <<<"$(measure "POST capture on, SQLite" "$P2SQL" "$CONC" "$BODY_SIZE")"
read -r L_D_RPS L_D_P50 L_D_P95 L_D_P99 L_D_ERR L_D_RNG <<<"$(measure "direct low" "$UP0" "$LOW_CONC")"
read -r L_OFF_RPS L_OFF_P50 L_OFF_P95 L_OFF_P99 L_OFF_ERR L_OFF_RNG <<<"$(measure "proxied low capture off" "$P0OFF" "$LOW_CONC")"
read -r L_ON_RPS L_ON_P50 L_ON_P95 L_ON_P99 L_ON_ERR L_ON_RNG <<<"$(measure "proxied low capture on" "$P0ON" "$LOW_CONC")"

ovh() { awk -v d="$1" -v p="$2" 'BEGIN{printf "%.1f",(d-p)/d*100}'; }
sub() { awk -v a="$1" -v b="$2" 'BEGIN{printf "%.3f",a-b}'; }
S_OFF_OVH="$(ovh "$S_D_RPS" "$S_OFF_RPS")"; S_ON_OVH="$(ovh "$S_D_RPS" "$S_ON_RPS")"; S_SQL_OVH="$(ovh "$S_D_RPS" "$S_SQL_RPS")"
B_OFF_OVH="$(ovh "$B_D_RPS" "$B_OFF_RPS")"; B_ON_OVH="$(ovh "$B_D_RPS" "$B_ON_RPS")"; B_SQL_OVH="$(ovh "$B_D_RPS" "$B_SQL_RPS")"

CPU="unknown"
if [ -r /proc/cpuinfo ]; then
  CPU="$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ *//')"
elif command -v powershell.exe >/dev/null 2>&1; then
  CPU="$(powershell.exe -NoProfile -Command '(Get-CimInstance Win32_Processor | Select-Object -First 1).Name' | tr -d '\r' | sed 's/ *$//')"
fi
CORES="$(nproc 2>/dev/null || echo "${NUMBER_OF_PROCESSORS:-?}")"
RUNTIME="host"
if [ -f /.dockerenv ] || grep -qs docker /proc/1/cgroup 2>/dev/null; then RUNTIME="container ($CORES CPUs visible)"; fi
OS="$(uname -sr) ($(uname -m))"
GOV="$(go version | awk '{print $3}')"
DATE="$(date -u +%Y-%m-%d)"

STATUS="PASS"
WORST="$(printf '%s\n' "$S_ON_OVH" "$S_SQL_OVH" | sort -g | tail -n1)"
awk -v o="$WORST" -v m="$MAX_OVERHEAD" 'BEGIN{exit !(o>m)}' && STATUS="FAIL"
BWORST="$(printf '%s\n' "$B_ON_OVH" "$B_SQL_OVH" | sort -g | tail -n1)"
BSTATUS="within ${MAX_OVERHEAD}%"
awk -v o="$BWORST" -v m="$MAX_OVERHEAD" 'BEGIN{exit !(o>m)}' && BSTATUS="above ${MAX_OVERHEAD}%"
BCOST="$(awk -v a="$BWORST" -v b="$B_OFF_OVH" 'BEGIN{printf "%.1f",a-b}')"
SQLROWS="$(ls -l "$WORK/captures.db" 2>/dev/null | awk '{print $5}')"
SQLSTATS="$(curl -fsS 'http://127.0.0.1:18189/captures?limit=1' 2>/dev/null | grep -o '"store":{[^}]*}' || true)"

mkdir -p "$(dirname "$OUT")"
cat > "$OUT" <<MD
# P4 capture overhead

Date: $DATE. Method: as the P1 gate ([ADR-0002](../adr/0002-benchmark-methodology.md)); capture design: [ADR-0005](../adr/0005-capture-and-replay.md).

Closed-loop load, median of $RUNS runs of $DUR after a $WARMUP warm-up, the req/s range across the runs in brackets. Upstream, proxies and load generator share one machine over loopback. GET requests carry no body and get a small JSON response; POST requests carry a ${BODY_SIZE}-byte JSON body that the demo upstream echoes back, so both bodies pass the tee. Capture on means every request is recorded: bodies teed into capped buffers (limit $CAPTURE_BODY_LIMIT bytes), headers redacted and copied, one entry stored in a ring of $CAPTURE_CAPACITY in memory; with SQLite every entry is also queued for the database writer (the file was ${SQLROWS:-?} bytes at the end; store counters \`${SQLSTATS:-unavailable}\`, where \`dropped\` counts entries the writer refused because it was closing and \`skipped\` entries its queue replaced with newer ones before a flush). The SQLite rows therefore measure the hot-path cost of the coalescing writer, which writes only the newest entries of each second (see \`skipped\`), not the cost of persisting every entry.

## Gate: throughput with a ${SERVICE_TIME} upstream service time (c=$CONC)

| Requests | Target | req/s [range] | p50 (ms) | p95 (ms) | p99 (ms) | errors | overhead vs direct |
|---|---|---:|---:|---:|---:|---:|---:|
| GET | Direct upstream | $S_D_RPS [$S_D_RNG] | $S_D_P50 | $S_D_P95 | $S_D_P99 | $S_D_ERR | |
| GET | Capture off | $S_OFF_RPS [$S_OFF_RNG] | $S_OFF_P50 | $S_OFF_P95 | $S_OFF_P99 | $S_OFF_ERR | ${S_OFF_OVH}% |
| GET | Capture on | $S_ON_RPS [$S_ON_RNG] | $S_ON_P50 | $S_ON_P95 | $S_ON_P99 | $S_ON_ERR | **${S_ON_OVH}%** |
| GET | Capture on, SQLite | $S_SQL_RPS [$S_SQL_RNG] | $S_SQL_P50 | $S_SQL_P95 | $S_SQL_P99 | $S_SQL_ERR | **${S_SQL_OVH}%** |
| POST ${BODY_SIZE} B | Direct upstream | $B_D_RPS [$B_D_RNG] | $B_D_P50 | $B_D_P95 | $B_D_P99 | $B_D_ERR | |
| POST ${BODY_SIZE} B | Capture off | $B_OFF_RPS [$B_OFF_RNG] | $B_OFF_P50 | $B_OFF_P95 | $B_OFF_P99 | $B_OFF_ERR | ${B_OFF_OVH}% |
| POST ${BODY_SIZE} B | Capture on | $B_ON_RPS [$B_ON_RNG] | $B_ON_P50 | $B_ON_P95 | $B_ON_P99 | $B_ON_ERR | **${B_ON_OVH}%** |
| POST ${BODY_SIZE} B | Capture on, SQLite | $B_SQL_RPS [$B_SQL_RNG] | $B_SQL_P50 | $B_SQL_P95 | $B_SQL_P99 | $B_SQL_ERR | **${B_SQL_OVH}%** |

Gate (GET, capture on, memory or SQLite): worst **${WORST}%** (limit ${MAX_OVERHEAD}%) - **$STATUS**.

POST with a ${BODY_SIZE}-byte body (reported, not gated): worst capture-on overhead **${BWORST}%**, $BSTATUS. The proxy without capture is at ${B_OFF_OVH}% here, so capture itself adds about ${BCOST} points: two body copies of ${BODY_SIZE} bytes, two header copies and one store insertion per request (profiled: the copies and the allocations behind them are most of it). Differences of a few tenths of a percent are inside the run-to-run range shown in brackets.

## Added latency, zero-latency upstream (c=$LOW_CONC, GET, no gate)

| Target | p50 (ms) | p95 (ms) | p99 (ms) | req/s |
|---|---:|---:|---:|---:|
| Direct upstream | $L_D_P50 | $L_D_P95 | $L_D_P99 | $L_D_RPS |
| Chokepoint, capture off | $L_OFF_P50 | $L_OFF_P95 | $L_OFF_P99 | $L_OFF_RPS |
| Chokepoint, capture on | $L_ON_P50 | $L_ON_P95 | $L_ON_P99 | $L_ON_RPS |

Added latency over direct: capture off p50 +$(sub "$L_OFF_P50" "$L_D_P50") ms, p99 +$(sub "$L_OFF_P99" "$L_D_P99") ms; capture on p50 +$(sub "$L_ON_P50" "$L_D_P50") ms, p99 +$(sub "$L_ON_P99" "$L_D_P99") ms.

## Machine

- CPU: $CPU
- Cores (logical): $CORES
- OS: $OS
- Runtime: $RUNTIME
- Go: $GOV

## Reproduce

\`\`\`
scripts/bench-p4-capture.sh
\`\`\`
MD

cat "$OUT"
[ "$STATUS" = "PASS" ] || { echo "GET overhead with capture ${WORST}% exceeds ${MAX_OVERHEAD}%" >&2; exit 1; }
