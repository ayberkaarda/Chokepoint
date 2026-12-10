#!/usr/bin/env bash
# P5 demo (step 5 of the 60-second demo): start an open-model load ramp
# against the degrading upstream through the admin API, follow it, and show
# where p99 latency (measured from the intended send time) crosses the SLO
# and where the report puts the breaking point.
#
#   scripts/demo-p5.sh             against a running stack (admin :8081)
#   scripts/demo-p5.sh --compose   start redis, upstream-degrading and the proxy in a
#                                  throwaway Compose project, run the demo, then
#                                  remove every container, network and volume of it
#   scripts/demo-p5.sh --short     a 15 s ramp (CI); the default ramp lasts 40 s
#   scripts/demo-p5.sh --no-compare
#                                  skip the last step, which runs the ramp a second time
#                                  and compares the two runs (JSON and HTML report)
#
# Env: ADMIN_URL, CHOKEPOINT_ADMIN_TOKEN, DEMO_PROJECT, REPORT_OUT (file for the
# final report JSON), COMPARE_OUT (file for the HTML comparison), RAMP_FROM,
# RAMP_TO, RAMP_SECONDS, SLO_MS
# Needs curl; python3 (optional) prints the per-second table.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ADMIN="${ADMIN_URL:-http://localhost:8081}"
PROJECT="${DEMO_PROJECT:-chokepoint-p5demo}"
COMPOSE=0 COMPARE=1
FROM="${RAMP_FROM:-50}" TO="${RAMP_TO:-800}" SECONDS_RAMP="${RAMP_SECONDS:-40}" SLO_MS="${SLO_MS:-250}"
for arg in "$@"; do
  case "$arg" in
    --compose) COMPOSE=1 ;;
    --no-compare) COMPARE=0 ;;
    --short) FROM="${RAMP_FROM:-100}" TO="${RAMP_TO:-700}" SECONDS_RAMP="${RAMP_SECONDS:-15}" ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

AUTH=()
if [[ -n "${CHOKEPOINT_ADMIN_TOKEN:-}" ]]; then
  AUTH=(-H "Authorization: Bearer $CHOKEPOINT_ADMIN_TOKEN")
fi

if [[ "$COMPOSE" == 1 ]]; then
  DC=(docker compose -p "$PROJECT" -f "$ROOT/deploy/docker-compose.yml")
  cleanup() { "${DC[@]}" down -v --remove-orphans >/dev/null 2>&1 || true; }
  trap cleanup EXIT
  echo "== starting redis, upstream-degrading and proxy (project $PROJECT)"
  "${DC[@]}" up -d --build --wait --wait-timeout 300 --no-deps redis upstream-degrading proxy
fi

admin() { curl -fsS --max-time 15 "${AUTH[@]}" "$@"; }
# field name: the first number or string value of "name" in JSON on stdin.
field() { grep -o "\"$1\":[^,}]*" | head -n1 | sed "s/\"$1\"://; s/\"//g"; }

for _ in $(seq 1 60); do
  curl -fsS -o /dev/null --max-time 2 "$ADMIN/healthz" && break
  sleep 1
done

SCENARIO=$(cat <<EOF
{
  "name": "degrading ramp ${FROM}->${TO} rps",
  "path": "/reports",
  "timeout": "5s",
  "stages": [
    {"model": "open", "rate": ${FROM}, "to_rate": ${TO}, "duration": "${SECONDS_RAMP}s"}
  ],
  "slo": {"percentile": 99, "latency_ms": ${SLO_MS}}
}
EOF
)
echo "== 1. POST /loadgen/runs: open-model ramp ${FROM} -> ${TO} req/s over ${SECONDS_RAMP}s on /reports, SLO p99 <= ${SLO_MS} ms"
START="$(admin -X POST "$ADMIN/loadgen/runs" -H 'Content-Type: application/json' --data "$SCENARIO")"
ID="$(echo "$START" | field id)"
[[ -n "$ID" ]] || { echo "FAIL: no run id in $START" >&2; exit 1; }
echo "   run $ID started"

echo "== 2. follow GET /loadgen/runs/$ID"
REPORT=""
for _ in $(seq 1 $((SECONDS_RAMP + 60))); do
  sleep 1
  REPORT="$(admin "$ADMIN/loadgen/runs/$ID")"
  STATUS="$(echo "$REPORT" | field status)"
  PROGRESS="$(echo "$REPORT" | grep -o '"progress":{[^}]*}')"
  printf '   %s elapsed=%ss offered=%s/s achieved=%s/s p99=%sms\n' "$STATUS" \
    "$(echo "$PROGRESS" | field elapsed_s)" "$(echo "$PROGRESS" | field offered_rps)" \
    "$(echo "$PROGRESS" | field achieved_rps)" "$(echo "$PROGRESS" | field latency_p99_ms)"
  [[ "$STATUS" == "running" ]] || break
done
[[ "$STATUS" == "completed" ]] || { echo "FAIL: run ended as '$STATUS'" >&2; exit 1; }
if [[ -n "${REPORT_OUT:-}" ]]; then
  echo "$REPORT" > "$REPORT_OUT"
fi

if command -v python3 >/dev/null 2>&1 && python3 -c 'import json' >/dev/null 2>&1; then
  echo "== 3. per-second series (latency from the intended send time; service from the actual send)"
  echo "$REPORT" | python3 -c '
import json, sys
r = json.load(sys.stdin)
print("   t  offered  achieved  missed  late  err%   p50ms    p99ms  svc_p99ms")
for p in r["series"]:
    print("%4d %8d %9.0f %7d %5d %5.1f %7.1f %8.1f %10.1f" % (p["t"], p["offered"], p["achieved_rps"], p["missed"],
          p["late"], 100 * p["error_rate"], p["latency_ms"]["p50"], p["latency_ms"]["p99"], p["service_ms"]["p99"]))
s = r["summary"]
print("   summary: offered %d sent %d missed %d responses %d error_rate %.4f p99 %.1f ms (service p99 %.1f ms)" % (
      s["offered"], s["sent"], s["missed"], s["responses"], s["error_rate"], s["latency_ms"]["p99"], s["service_ms"]["p99"]))
'
fi

SLO="$(echo "$REPORT" | grep -o '"slo":{"percentile":[^}]*"crossed".*')"
CROSSED="$(echo "$SLO" | field crossed)"
if [[ "$CROSSED" != "true" ]]; then
  echo "FAIL: the report shows no SLO crossing" >&2
  echo "$SLO" >&2
  exit 1
fi
SECOND="$(echo "$SLO" | field second)"
OFFERED="$(echo "$SLO" | field offered_rps)"
VALUE="$(echo "$SLO" | field value_ms)"
LASTOK="$(echo "$SLO" | field last_ok_offered_rps)"
# The degrading upstream has no steady state above about 400 req/s, so the
# crossing must come near that rate, not at the start or end of the ramp.
OFFERED_INT="${OFFERED%%.*}"
if (( OFFERED_INT < 200 || OFFERED_INT > 600 )); then
  echo "FAIL: the crossing at ${OFFERED} req/s offered is outside 200-600 req/s" >&2
  exit 1
fi
# Coordinated omission: past the breaking point, latency from the intended
# send time must exceed the service time from the actual send (sends waited
# for an in-flight slot). Find the largest gap between the two p99 values
# over the series.
GAP="$(echo "$REPORT" | grep -o "\"latency_ms\":{[^}]*},\"service_ms\":{[^}]*}" |
  sed "s/.*\"latency_ms\":{[^}]*\"p99\":\([0-9.]*\)[^}]*},\"service_ms\":{[^}]*\"p99\":\([0-9.]*\).*/\1 \2/" |
  awk "BEGIN { m = 0 } { d = \$1 - \$2; if (d > m) m = d } END { printf \"%.0f\", m }")"
if (( GAP < 100 )); then
  echo "FAIL: latency p99 never exceeds service-time p99 by 100 ms or more (largest gap ${GAP} ms): queueing is not measured" >&2
  exit 1
fi
echo "ok   p99 crossed ${SLO_MS} ms at second ${SECOND} of the ramp: offered ${OFFERED} req/s, p99 ${VALUE} ms (last second within the SLO: ${LASTOK} req/s); latency p99 exceeded service-time p99 by up to ${GAP} ms after it"

# Breaking point (M3): the knee of goodput over offered rate and the highest
# offered rate held within the SLO must both sit near the upstream's limit.
BP="$(echo "$REPORT" | grep -o '"breaking_point":{.*')"
DETECTED="$(echo "$BP" | field detected)"
CONFIDENCE="$(echo "$BP" | field confidence)"
KNEE="$(echo "$BP" | grep -o '"knee":{[^}]*}' || true)"
SUST="$(echo "$BP" | grep -o '"sustainable":{[^}]*}' || true)"
if [[ "$DETECTED" != "true" || -z "$KNEE" ]]; then
  echo "FAIL: no breaking point detected: $(echo "$BP" | field reason)" >&2
  exit 1
fi
if [[ "$CONFIDENCE" != "high" && "$CONFIDENCE" != "medium" ]]; then
  echo "FAIL: breaking point confidence is '$CONFIDENCE'" >&2
  exit 1
fi
KNEE_RPS="$(echo "$KNEE" | field offered_rps)"
KNEE_OK="$(echo "$KNEE" | field last_ok_offered_rps)"
KNEE_SEC="$(echo "$KNEE" | field second)"
PEAK="$(echo "$BP" | field peak_goodput_rps)"
MAX_SUST="$(echo "$SUST" | field max_rps)"
if [[ "$(echo "$SUST" | field found)" != "true" || -z "$MAX_SUST" ]]; then
  echo "FAIL: no sustainable rate within the SLO in $SUST" >&2
  exit 1
fi
KNEE_INT="${KNEE_RPS%%.*}" SUST_INT="${MAX_SUST%%.*}"
if (( KNEE_INT < 250 || KNEE_INT > 500 )); then
  echo "FAIL: the knee at ${KNEE_RPS} req/s offered is outside 250-500 req/s" >&2
  exit 1
fi
if (( SUST_INT < 200 || SUST_INT > 450 || SUST_INT > KNEE_INT )); then
  echo "FAIL: the sustainable rate ${MAX_SUST} req/s is outside 200-450 req/s or above the knee" >&2
  exit 1
fi
echo "ok   breaking point ($CONFIDENCE confidence): goodput fell short of the offered rate at second ${KNEE_SEC}, ${KNEE_RPS} req/s offered (last ok ${KNEE_OK} req/s, peak goodput ${PEAK} req/s); max sustainable rate with p99 <= ${SLO_MS} ms: ${MAX_SUST} req/s"

[[ "$COMPARE" == 1 ]] || exit 0

# Comparative report (M4): run the same ramp again and compare the two runs,
# as one would before and after a rule change. On an unchanged stack the
# breaking point must reproduce.
echo "== 4. wait for the upstream to drain, then run the same ramp again"
sleep 12
START="$(admin -X POST "$ADMIN/loadgen/runs" -H 'Content-Type: application/json' --data "$SCENARIO")"
ID_B="$(echo "$START" | field id)"
[[ -n "$ID_B" ]] || { echo "FAIL: no run id in $START" >&2; exit 1; }
for _ in $(seq 1 $((SECONDS_RAMP + 60))); do
  sleep 1
  STATUS_B="$(admin "$ADMIN/loadgen/runs/$ID_B" | field status)"
  [[ "$STATUS_B" == "running" ]] || break
done
[[ "$STATUS_B" == "completed" ]] || { echo "FAIL: run $ID_B ended as '$STATUS_B'" >&2; exit 1; }
echo "   run $ID_B completed"

echo "== 5. GET /loadgen/compare?a=$ID&b=$ID_B"
CMP="$(admin "$ADMIN/loadgen/compare?a=$ID&b=$ID_B")"
KNEE_D="$(echo "$CMP" | grep -o '"knee_offered_rps":{[^}]*}' || true)"
[[ -n "$KNEE_D" ]] || { echo "FAIL: the comparison has no knee delta: $CMP" | head -c 2000 >&2; exit 1; }
KNEE_A="$(echo "$KNEE_D" | field a)" KNEE_B="$(echo "$KNEE_D" | field b)" KNEE_PCT="$(echo "$KNEE_D" | field delta_pct)"
P99_D="$(echo "$CMP" | grep -o '"latency_p99_ms":{[^}]*}' | head -n1)"
echo "   knee A ${KNEE_A} req/s, B ${KNEE_B} req/s (${KNEE_PCT}%); overall p99 A $(echo "$P99_D" | field a) ms, B $(echo "$P99_D" | field b) ms"
PCT_INT="${KNEE_PCT%%.*}"; PCT_INT="${PCT_INT#-}"
if (( PCT_INT > 20 )); then
  echo "FAIL: the knee moved by ${KNEE_PCT}% between two runs of the same ramp" >&2
  exit 1
fi

echo "== 6. GET /loadgen/compare.html?a=$ID&b=$ID_B (self-contained HTML report)"
HTML_FILE="${COMPARE_OUT:-$(mktemp)}"
HEADERS="$(curl -fsS --max-time 15 "${AUTH[@]}" -D - -o "$HTML_FILE" "$ADMIN/loadgen/compare.html?a=$ID&b=$ID_B")"
echo "$HEADERS" | grep -qi '^content-type: text/html' || { echo "FAIL: not HTML: $HEADERS" >&2; exit 1; }
echo "$HEADERS" | grep -qi "^content-security-policy: default-src 'none'" || { echo "FAIL: no strict CSP: $HEADERS" >&2; exit 1; }
if grep -qi '<script' "$HTML_FILE" || [[ "$(grep -c '<svg ' "$HTML_FILE")" -lt 3 ]]; then
  echo "FAIL: the HTML report has a script or lacks its charts" >&2
  exit 1
fi
echo "ok   comparison: the knee reproduced within ${KNEE_PCT}% (A ${KNEE_A}, B ${KNEE_B} req/s); HTML report $(wc -c < "$HTML_FILE") bytes, strict CSP, no scripts${COMPARE_OUT:+, saved to $COMPARE_OUT}"
[[ -n "${COMPARE_OUT:-}" ]] || rm -f "$HTML_FILE"
