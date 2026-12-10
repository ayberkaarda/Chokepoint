#!/usr/bin/env bash
# P3 hot reload under load (acceptance: a rule change under 2k rps load causes
# zero 5xx from the proxy itself).
#
# Starts deploy/bench/reload.compose.yml (a healthy upstream that never answers
# 5xx and one proxy) and runs the load driver, which sends an open-loop load
# of RATE requests per second to /hot for DUR while it PUTs the rule sets
# deploy/bench/reload-rules/{a,b,c}.yaml in turn through the admin API (with
# If-Match and the bearer token) and follows the /ws stats stream. Two runs,
# each against a freshly started proxy:
#   gate    one rule change every EVERY (default 250ms)                (GATE)
#   stress  one rule change every STRESS_EVERY (default 20ms)          (GATE)
# Both pass when every response is 200 (so no 5xx and nothing else from the
# proxy), there are no transport errors and no skipped arrivals, no rule change
# failed, and the proxy's own stats for /hot agree with the driver's count.
# They also prove that the rules really switched: after every applied change
# the driver probes /extra, which exists in sets a and c (200) but not in b
# (404), and every probe must show the set just applied; the version must
# advance by exactly the number of changes; and the /ws frames must report
# more than one rule version.
# Every container, network and volume the script starts is removed on exit.
# Env: RATE (default 2000), DUR (40s), EVERY (250ms), STRESS_EVERY (20ms)
set -euo pipefail
# Under Git Bash on Windows, keep the container paths passed to the load
# driver (/rules/..., /hot) as they are; host paths are still converted.
export MSYS2_ARG_CONV_EXCL='/rules;/hot'

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/bench/reload.compose.yml")
RATE="${RATE:-2000}"
DUR="${DUR:-40s}"
EVERY="${EVERY:-250ms}"
STRESS_EVERY="${STRESS_EVERY:-20ms}"
OUT="$ROOT/docs/benchmarks/p3-hot-reload.md"

cleanup() { "${COMPOSE[@]}" --profile load down -v --remove-orphans >/dev/null 2>&1 || true; }
trap cleanup EXIT

"${COMPOSE[@]}" --profile load build

# run EVERY -> JSON report of one run against a freshly started proxy
run() {
  "${COMPOSE[@]}" up -d --wait --force-recreate upstream proxy >&2
  "${COMPOSE[@]}" --profile load run --rm -T load \
    -targets "http://proxy:8080/hot" -rate "$RATE" -d "$DUR" -warmup 0s \
    -reload-admin "http://proxy:8081" -reload-every "$1" \
    -reload-rules /rules/a.yaml,/rules/b.yaml,/rules/c.yaml \
    -reload-probe "http://proxy:8080/extra" -reload-expect 200,404,200 \
    -stats-route /hot
}

# The driver's own counts come before "proxy_stats" in the report, the
# proxy's view after it.
driver() { sed 's/"proxy_stats":.*//'; }
proxy() { sed -n 's/.*"proxy_stats":\(.*\)/\1/p'; }
field() { sed -n "s/.*\"$1\":\([0-9.eE+-]*\).*/\1/p" | head -n1; }
codes() { sed -n 's/.*"codes":{\([^}]*\)}.*/\1/p' | head -n1; }

echo "gate run: one rule change every $EVERY..." >&2
GATE="$(run "$EVERY")"
echo "$GATE" >&2
echo "stress run: one rule change every $STRESS_EVERY..." >&2
STRESS="$(run "$STRESS_EVERY")"
echo "$STRESS" >&2

# check JSON -> prints problems, one per line (none: pass)
check() {
  local j="$1" d p sent
  d="$(echo "$j" | driver)"
  p="$(echo "$j" | proxy)"
  sent="$(echo "$d" | field sent)"
  [ "$(echo "$d" | field server_errors)" = "0" ] || echo "5xx responses seen"
  [ "$(echo "$d" | field errors)" = "0" ] || echo "transport errors seen"
  [ "$(echo "$d" | field skipped)" = "0" ] || echo "arrivals skipped (driver could not keep the rate)"
  [ "$(echo "$d" | codes)" = "\"200\":$sent" ] || echo "responses other than 200: $(echo "$d" | codes)"
  [ "$(echo "$d" | field reloads_failed)" = "0" ] || echo "rule changes failed"
  [ "$(echo "$d" | field reloads_applied)" -gt 0 ] || echo "no rule change applied"
  [ "$(echo "$p" | field count)" = "$sent" ] || echo "proxy stats count $(echo "$p" | field count) != sent $sent"
  local applied first last
  applied="$(echo "$d" | field reloads_applied)"
  first="$(echo "$d" | field first_version)"
  last="$(echo "$d" | field last_version)"
  [ "$(echo "$d" | field probe_mismatched)" = "0" ] || echo "probes did not show the rules just applied"
  [ "$(echo "$d" | field probe_matched)" = "$applied" ] || echo "probes matched $(echo "$d" | field probe_matched) of $applied changes"
  [ $((last - first)) -eq "$applied" ] || echo "version advanced $((last - first)), changes applied $applied"
  [ "$(echo "$d" | field ws_rule_versions_seen)" -gt 1 ] || echo "/ws frames did not see the rules change"
  [ "$(echo "$p" | field errors)" = "0" ] || echo "proxy stats count 5xx"
}
STATUS="PASS"
PROBLEMS="$(check "$GATE"; check "$STRESS")"
[ -z "$PROBLEMS" ] || STATUS="FAIL"

# cell JSON FIELD -> one table cell from the driver's counts
cell() { echo "$1" | driver | field "$2"; }
pcell() { echo "$1" | proxy | field "$2"; }
rps() { awk -v s="$(cell "$1" sent)" -v d="${DUR%s}" 'BEGIN{printf "%.0f", s/d}'; }
per_s() { awk -v n="$(cell "$1" reloads_applied)" -v d="${DUR%s}" 'BEGIN{printf "%.1f", n/d}'; }

CPU="unknown"
if [ -r /proc/cpuinfo ]; then
  CPU="$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ *//; s/ *$//')"
elif command -v powershell.exe >/dev/null 2>&1; then
  CPU="$(powershell.exe -NoProfile -Command '(Get-CimInstance Win32_Processor | Select-Object -First 1).Name' | tr -d '\r' | sed 's/ *$//')"
fi
DOCKER="$(docker version --format '{{.Server.Version}} ({{.Server.Os}}/{{.Server.Arch}})' 2>/dev/null || echo unknown)"
DATE="$(date -u +%Y-%m-%d)"
GOV="$(sed -n 's/^toolchain go//p' "$ROOT/engine/go.mod" | tr -d '\r')"

mkdir -p "$(dirname "$OUT")"
cat > "$OUT" <<MD
# P3 hot reload under load

Date: $DATE. Design: [ADR-0004](../adr/0004-versioned-rules-hot-reload.md).

One proxy and one healthy upstream in Docker on one machine. The load driver sends $RATE requests per second to \`/hot\` (open model: send times do not depend on responses) for $DUR. Meanwhile it replaces the rule set through the admin API, cycling through three sets ([a](../../deploy/bench/reload-rules/a.yaml), [b](../../deploy/bench/reload-rules/b.yaml), [c](../../deploy/bench/reload-rules/c.yaml)): \`/hot\` changes upstream definition, timeouts, breaker and rate limiter; \`/other\` toggles a limiter; \`/extra\` comes and goes. Each change is a \`PUT /rules\` with \`If-Match\` and the bearer token. A WebSocket client follows \`/ws\` during the run. The upstream never answers 5xx, so any 5xx would come from the proxy itself. Each run starts with a fresh proxy.

| Metric | Gate run (change every $EVERY) | Stress run (change every $STRESS_EVERY) |
|---|---:|---:|
| Requests sent (skipped) | $(cell "$GATE" sent) ($(cell "$GATE" skipped)) | $(cell "$STRESS" sent) ($(cell "$STRESS" skipped)) |
| Offered rate (req/s) | $(rps "$GATE") | $(rps "$STRESS") |
| Status codes | $(echo "$GATE" | driver | codes | tr -d '"' | sed 's/:/: /g; s/,/, /g') | $(echo "$STRESS" | driver | codes | tr -d '"' | sed 's/:/: /g; s/,/, /g') |
| **5xx responses** | **$(cell "$GATE" server_errors)** | **$(cell "$STRESS" server_errors)** |
| Transport errors | $(cell "$GATE" errors) | $(cell "$STRESS" errors) |
| Rule changes applied (per second) | $(cell "$GATE" reloads_applied) ($(per_s "$GATE")) | $(cell "$STRESS" reloads_applied) ($(per_s "$STRESS")) |
| Rule changes refused with 409 / failed | $(cell "$GATE" reloads_conflicted) / $(cell "$GATE" reloads_failed) | $(cell "$STRESS" reloads_conflicted) / $(cell "$STRESS" reloads_failed) |
| Probes of \`/extra\` showing the set just applied (mismatches) | $(cell "$GATE" probe_matched) ($(cell "$GATE" probe_mismatched)) | $(cell "$STRESS" probe_matched) ($(cell "$STRESS" probe_mismatched)) |
| Rule versions (first to last) | $(cell "$GATE" first_version) to $(cell "$GATE" last_version) | $(cell "$STRESS" first_version) to $(cell "$STRESS" last_version) |
| Slowest \`PUT /rules\` (ms) | $(cell "$GATE" max_put_ms) | $(cell "$STRESS" max_put_ms) |
| \`/ws\` frames received (rule versions seen) | $(cell "$GATE" ws_frames) ($(cell "$GATE" ws_rule_versions_seen)) | $(cell "$STRESS" ws_frames) ($(cell "$STRESS" ws_rule_versions_seen)) |
| Proxy's own stats for \`/hot\`: count / 5xx | $(pcell "$GATE" count) / $(pcell "$GATE" errors) | $(pcell "$STRESS" count) / $(pcell "$STRESS" errors) |

Result: **$STATUS** (every response 200, no transport errors, no skipped arrivals, no failed rule change, and the proxy's own count for \`/hot\` equal to the requests sent; the proxy's stats for \`/hot\` survive every reload because the route is in every set). The switch itself is checked too: after every applied change a probe of \`/extra\` must answer 200 for sets a and c and 404 for set b (which has no such route), the rule version must advance by exactly the number of changes, and the \`/ws\` frames must see the version change.

## Machine

- CPU: $CPU
- Docker: $DOCKER
- Images: \`chokepoint-engine:dev\` and \`chokepoint-bench:dev\` (Go $GOV)

## Reproduce

\`\`\`
scripts/bench-p3-reload.sh
\`\`\`
MD

cat "$OUT"
[ "$STATUS" = "PASS" ] || { echo "hot reload acceptance failed:" >&2; echo "$PROBLEMS" >&2; exit 1; }
