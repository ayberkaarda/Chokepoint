#!/usr/bin/env bash
# P2 rate limiter accuracy across replicas (acceptance: two proxy replicas
# share a 100 rps limit within +-5% under load).
#
# Starts deploy/bench/limiter.compose.yml (Redis, a healthy upstream and two
# proxy replicas), drives an open-loop load well above the limit, spread
# round-robin over both replicas, and counts the admitted (2xx) requests per
# second after a warm-up. Three runs:
#   /shared  sliding_window in Redis, limit 100/s, evenly spaced arrivals  (GATE)
#   /shared  the same with Poisson arrivals (seeded)                       (GATE)
#   /local   token_bucket per replica, limit 100/s                         (contrast)
# The gate is 95..105 admitted requests per second for both shared runs, with
# no errors and no skipped arrivals.
# Every container, network and volume the script starts is removed on exit.
# Env: RATE (default 400), DUR (40s), WARMUP (5s), MAX_ERROR_PCT (5), SEED (1)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/bench/limiter.compose.yml")
RATE="${RATE:-400}"
DUR="${DUR:-40s}"
WARMUP="${WARMUP:-5s}"
MAX_ERROR_PCT="${MAX_ERROR_PCT:-5}"
SEED="${SEED:-1}"
LIMIT=100
OUT="$ROOT/docs/benchmarks/p2-limiter-accuracy.md"

cleanup() { "${COMPOSE[@]}" --profile load down -v --remove-orphans >/dev/null 2>&1 || true; }
trap cleanup EXIT

"${COMPOSE[@]}" --profile load build
"${COMPOSE[@]}" up -d --wait redis upstream proxy-a proxy-b

# run PATH SEED -> JSON result of one open-loop run across both replicas
run() {
  "${COMPOSE[@]}" --profile load run --rm -T load \
    -targets "http://proxy-a:8080$1,http://proxy-b:8080$1" \
    -rate "$RATE" -d "$DUR" -warmup "$WARMUP" -seed "$2" -json
}
field() { sed -n "s/.*\"$1\":\([0-9.eE+-]*\).*/\1/p"; }
array() { sed -n "s/.*\"$1\":\[\([0-9,]*\)\].*/\1/p"; }
pair() { array "$1" | sed 's#,# / #'; }
minmax() { array admitted_per_second | tr ',' '\n' | awk 'NR==1{a=$1;b=$1}{if($1<a)a=$1;if($1>b)b=$1}END{print a " / " b}'; }
deviation() { awk -v r="$1" -v l="$LIMIT" 'BEGIN{printf "%+.2f", (r-l)/l*100}'; }
within() { awk -v d="$1" -v m="$MAX_ERROR_PCT" 'BEGIN{if(d<0)d=-d; exit !(d<=m)}'; }

echo "shared limit, even arrivals..." >&2
EVEN="$(run /shared 0)"
echo "$EVEN" >&2
echo "shared limit, Poisson arrivals (seed $SEED)..." >&2
POIS="$(run /shared "$SEED")"
echo "$POIS" >&2
echo "local limit (token bucket per replica)..." >&2
LOCAL="$(run /local 0)"
echo "$LOCAL" >&2

STATUS="PASS"
for j in "$EVEN" "$POIS"; do
  within "$(deviation "$(echo "$j" | field admitted_rps)")" || STATUS="FAIL"
  for f in errors other skipped; do
    [ "$(echo "$j" | field "$f")" = "0" ] || STATUS="FAIL"
  done
done

# cell JSON NAME -> one table cell
cell() { echo "$1" | field "$2"; }
rps2() { awk -v r="$1" 'BEGIN{printf "%.2f", r}'; }
E_RPS="$(rps2 "$(cell "$EVEN" admitted_rps)")"
P_RPS="$(rps2 "$(cell "$POIS" admitted_rps)")"

CPU="unknown"
if [ -r /proc/cpuinfo ]; then
  CPU="$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ *//; s/ *$//')"
elif command -v powershell.exe >/dev/null 2>&1; then
  CPU="$(powershell.exe -NoProfile -Command '(Get-CimInstance Win32_Processor | Select-Object -First 1).Name' | tr -d '\r' | sed 's/ *$//')"
fi
DOCKER="$(docker version --format '{{.Server.Version}} ({{.Server.Os}}/{{.Server.Arch}})' 2>/dev/null || echo unknown)"
DATE="$(date -u +%Y-%m-%d)"
MEASURED="$(awk -v d="${DUR%s}" -v w="${WARMUP%s}" 'BEGIN{print d-w}')"
GOV="$(sed -n 's/^toolchain go//p' "$ROOT/engine/go.mod" | tr -d '\r')"

mkdir -p "$(dirname "$OUT")"
cat > "$OUT" <<MD
# P2 rate limiter accuracy across replicas

Date: $DATE. Design and trade-offs: [ADR-0003](../adr/0003-sliding-window-rate-limit.md).

Two proxy replicas, one Redis, one healthy upstream, all in Docker on one machine. The load driver sends $RATE requests per second (open model: send times do not depend on responses) for $DUR, alternating between the two replicas, and counts the admitted (2xx) requests of the last ${MEASURED}s (the first $WARMUP is warm-up). The limit is $LIMIT requests per second.

## Gate: shared limit (sliding_window in Redis, limit $LIMIT/s)

| Metric | Even arrivals | Poisson arrivals (seed $SEED) |
|---|---:|---:|
| Requests sent (skipped) | $(cell "$EVEN" sent) ($(cell "$EVEN" skipped)) | $(cell "$POIS" sent) ($(cell "$POIS" skipped)) |
| Admitted after warm-up | $(cell "$EVEN" admitted) | $(cell "$POIS" admitted) |
| Rejected with 429 | $(cell "$EVEN" limited) | $(cell "$POIS" limited) |
| Other status / transport errors | $(cell "$EVEN" other) / $(cell "$EVEN" errors) | $(cell "$POIS" other) / $(cell "$POIS" errors) |
| **Admitted rate (req/s)** | **$E_RPS** | **$P_RPS** |
| **Deviation from the limit** | **$(deviation "$E_RPS")%** | **$(deviation "$P_RPS")%** |
| Admitted per replica (a / b) | $(echo "$EVEN" | pair admitted_per_target) | $(echo "$POIS" | pair admitted_per_target) |
| Admitted per second, min / max | $(echo "$EVEN" | minmax) | $(echo "$POIS" | minmax) |

Result: **$STATUS** (allowed deviation +-${MAX_ERROR_PCT}%, no errors, no skipped arrivals).

The split between replicas does not matter for the gate, only the total does. With evenly spaced arrivals it can be lopsided: the requests alternate between the replicas at a fixed phase, so the moments at which the shared budget frees up can keep falling on the same replica's turn. Poisson arrivals break that phase lock and split roughly evenly.

## Contrast: local token bucket per replica (limit $LIMIT/s, no gate)

| Metric | Value |
|---|---:|
| Admitted rate, both replicas together | $(rps2 "$(cell "$LOCAL" admitted_rps)") req/s |
| Admitted per replica (a / b) | $(echo "$LOCAL" | pair admitted_per_target) |
| Rejected with 429 | $(cell "$LOCAL" limited) |

A local bucket enforces the limit per replica, so two replicas admit about twice the limit between them. The Redis sliding window is what makes the limit global.

## Machine

- CPU: $CPU
- Docker: $DOCKER
- Images: \`chokepoint-engine:dev\` and \`chokepoint-bench:dev\` (Go $GOV), \`redis:8.12.2-alpine\`

## Reproduce

\`\`\`
scripts/bench-p2-limiter.sh
\`\`\`
MD

cat "$OUT"
[ "$STATUS" = "PASS" ] || { echo "admitted rate (even $E_RPS, Poisson $P_RPS req/s) outside $LIMIT +-$MAX_ERROR_PCT% or errors seen" >&2; exit 1; }
