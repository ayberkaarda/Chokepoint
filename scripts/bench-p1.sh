#!/usr/bin/env bash
# P1 forwarding benchmark. Four measurements, one gate (see ADR-0002):
#   1. added latency at low concurrency, zero-latency upstream   (report)
#   2. max req/s per core, proxy pinned to GOMAXPROCS=1          (report)
#   3. zero-latency throughput, direct vs proxied                (report)
#   4. throughput vs direct with a 2 ms upstream service time    (GATE: <= 15%)
# Env: RUNS, CONC, LOW_CONC, DUR, WARMUP, SERVICE_TIME, MAX_OVERHEAD, OUT (result
# file), OTLP_ENDPOINT (an OTLP/HTTP collector: the proxies then trace every
# request and export the spans there; empty, the default, leaves tracing off)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUNS="${RUNS:-3}"
CONC="${CONC:-64}"
LOW_CONC="${LOW_CONC:-8}"
DUR="${DUR:-10s}"
WARMUP="${WARMUP:-3s}"
SERVICE_TIME="${SERVICE_TIME:-2ms}"
MAX_OVERHEAD="${MAX_OVERHEAD:-15}"
UP0="127.0.0.1:19001"   # zero-latency upstream
UP2="127.0.0.1:19002"   # fixed service time upstream
PX="127.0.0.1:18080"    # proxy, default GOMAXPROCS
PX1="127.0.0.1:18082"   # proxy, GOMAXPROCS=1
PX2="127.0.0.1:18083"   # proxy in front of the service-time upstream
OUT="${OUT:-$ROOT/docs/benchmarks/p1-forwarding.md}"
OTLP_ENDPOINT="${OTLP_ENDPOINT:-}"
TRACING="off"
[ -n "$OTLP_ENDPOINT" ] && TRACING="on: every request traced (server span and upstream client span), exported over OTLP/HTTP to a collector"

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

start_proxy() { # listen admin rules gomaxprocs(or "")
  if [ -n "$4" ]; then export GOMAXPROCS="$4"; else unset GOMAXPROCS; fi
  CHOKEPOINT_LISTEN="$1" CHOKEPOINT_ADMIN_LISTEN="$2" CHOKEPOINT_CONFIG="$3" \
    OTEL_EXPORTER_OTLP_ENDPOINT="$OTLP_ENDPOINT" OTEL_SERVICE_NAME=chokepoint-bench \
    "$WORK/chokepoint$EXE" >"$WORK/proxy-$1.log" 2>&1 &
  PIDS+=($!)
  unset GOMAXPROCS
}
start_proxy "$PX"  "127.0.0.1:18081" "$WORK/rules0.yaml" ""
start_proxy "$PX1" "127.0.0.1:18084" "$WORK/rules0.yaml" "1"
start_proxy "$PX2" "127.0.0.1:18085" "$WORK/rules2.yaml" ""

for a in "$UP0" "$UP2" "$PX" "$PX1" "$PX2"; do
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
# guard SECS cmd...: run cmd, killing it after SECS+30 seconds where timeout exists
guard() { local s="$1"; shift; if [ -n "$TMO" ]; then timeout "$((s+30))" "$@"; else "$@"; fi; }
field() { sed -n "s/.*\"$1\":\([0-9.eE+-]*\).*/\1/p"; }

# run_set addr concurrency -> "rps p50 p95 p99 errs" per run
run_set() {
  guard "$WARM_S" "$B" -url "http://$1/bench" -c "$2" -d "$WARMUP" >/dev/null
  for _ in $(seq 1 "$RUNS"); do
    j="$(guard "$DUR_S" "$B" -url "http://$1/bench" -c "$2" -d "$DUR" -json)"
    echo "$(echo "$j" | field rps) $(echo "$j" | field p50_ms) $(echo "$j" | field p95_ms) $(echo "$j" | field p99_ms) $(echo "$j" | field errors)"
  done
}
# median per column, summed errors
summ() {
  awk '{for(i=1;i<=5;i++)v[i,NR]=$i; n=NR}
  END{for(i=1;i<=4;i++){for(a=1;a<=n;a++)for(b=a+1;b<=n;b++)if(v[i,b]<v[i,a]){t=v[i,a];v[i,a]=v[i,b];v[i,b]=t}
      med[i]=v[i,int((n+1)/2)]}
    e=0;for(a=1;a<=n;a++)e+=v[5,a];
    printf "%.0f %.3f %.3f %.3f %d\n",med[1],med[2],med[3],med[4],e}'
}
measure() { echo "$1 (c=$3)..." >&2; run_set "$2" "$3" | summ; }

read -r L_D_RPS L_D_P50 L_D_P95 L_D_P99 L_D_ERR <<<"$(measure "direct low" "$UP0" "$LOW_CONC")"
read -r L_P_RPS L_P_P50 L_P_P95 L_P_P99 L_P_ERR <<<"$(measure "proxied low" "$PX" "$LOW_CONC")"
read -r C_RPS C_P50 C_P95 C_P99 C_ERR <<<"$(measure "proxied 1 core" "$PX1" "$CONC")"
read -r Z_D_RPS Z_D_P50 Z_D_P95 Z_D_P99 Z_D_ERR <<<"$(measure "direct zero-latency" "$UP0" "$CONC")"
read -r Z_P_RPS Z_P_P50 Z_P_P95 Z_P_P99 Z_P_ERR <<<"$(measure "proxied zero-latency" "$PX" "$CONC")"
read -r S_D_RPS S_D_P50 S_D_P95 S_D_P99 S_D_ERR <<<"$(measure "direct $SERVICE_TIME" "$UP2" "$CONC")"
read -r S_P_RPS S_P_P50 S_P_P95 S_P_P99 S_P_ERR <<<"$(measure "proxied $SERVICE_TIME" "$PX2" "$CONC")"

ovh() { awk -v d="$1" -v p="$2" 'BEGIN{printf "%.1f",(d-p)/d*100}'; }
Z_OVH="$(ovh "$Z_D_RPS" "$Z_P_RPS")"
S_OVH="$(ovh "$S_D_RPS" "$S_P_RPS")"
ADD_P50="$(awk -v a="$L_P_P50" -v b="$L_D_P50" 'BEGIN{printf "%.3f",a-b}')"
ADD_P99="$(awk -v a="$L_P_P99" -v b="$L_D_P99" 'BEGIN{printf "%.3f",a-b}')"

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
awk -v o="$S_OVH" -v m="$MAX_OVERHEAD" 'BEGIN{exit !(o>m)}' && STATUS="FAIL"

mkdir -p "$(dirname "$OUT")"
cat > "$OUT" <<MD
# P1 forwarding benchmark

Date: $DATE. Method and rationale: [ADR-0002](../adr/0002-benchmark-methodology.md).

Closed-loop load, median of $RUNS runs of $DUR after a $WARMUP warm-up. Upstream, proxy and load generator share one machine over loopback. Tracing: $TRACING.

## Gate: throughput with a ${SERVICE_TIME} upstream service time (c=$CONC)

| Target | req/s | p50 (ms) | p95 (ms) | p99 (ms) | errors |
|---|---:|---:|---:|---:|---:|
| Direct upstream | $S_D_RPS | $S_D_P50 | $S_D_P95 | $S_D_P99 | $S_D_ERR |
| Through Chokepoint | $S_P_RPS | $S_P_P50 | $S_P_P95 | $S_P_P99 | $S_P_ERR |

Throughput overhead: **${S_OVH}%** (limit ${MAX_OVERHEAD}%) - $STATUS

## Added latency, zero-latency upstream (c=$LOW_CONC, no gate)

| Target | p50 (ms) | p95 (ms) | p99 (ms) | req/s |
|---|---:|---:|---:|---:|
| Direct upstream | $L_D_P50 | $L_D_P95 | $L_D_P99 | $L_D_RPS |
| Through Chokepoint | $L_P_P50 | $L_P_P95 | $L_P_P99 | $L_P_RPS |

Added latency: p50 **+${ADD_P50} ms**, p99 **+${ADD_P99} ms**.

## Max throughput per core (proxy GOMAXPROCS=1, c=$CONC, no gate)

| Target | req/s | p50 (ms) | p99 (ms) | errors |
|---|---:|---:|---:|---:|
| Through Chokepoint (1 core) | $C_RPS | $C_P50 | $C_P99 | $C_ERR |

## Zero-latency throughput (c=$CONC, no gate)

| Target | req/s | p50 (ms) | p95 (ms) | p99 (ms) | errors |
|---|---:|---:|---:|---:|---:|
| Direct upstream | $Z_D_RPS | $Z_D_P50 | $Z_D_P95 | $Z_D_P99 | $Z_D_ERR |
| Through Chokepoint | $Z_P_RPS | $Z_P_P50 | $Z_P_P95 | $Z_P_P99 | $Z_P_ERR |

Throughput overhead: ${Z_OVH}%. With no upstream work this mostly measures the extra network hop, not proxy cost.

## Machine

- CPU: $CPU
- Cores (logical): $CORES
- OS: $OS
- Runtime: $RUNTIME
- Go: $GOV
- GOMAXPROCS: default (all cores) for the proxy, upstream and load generator, except the per-core run where the proxy is pinned to 1

## Reproduce

\`\`\`
scripts/bench-p1.sh
\`\`\`
MD

cat "$OUT"
[ "$STATUS" = "PASS" ] || { echo "overhead ${S_OVH}% exceeds ${MAX_OVERHEAD}%" >&2; exit 1; }
