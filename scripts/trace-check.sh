#!/usr/bin/env bash
# Observability check (P6): a request is traced through the stack and found
# in Tempo, the Grafana dashboard is provisioned, and Prometheus holds the
# proxy's metrics with exemplars that point at traces.
#
#   scripts/trace-check.sh             against a running stack (default ports)
#   scripts/trace-check.sh --compose   start the observability stack, Redis, the
#                                      demo upstreams and the proxy in a throwaway
#                                      Compose project on ephemeral loopback ports,
#                                      run the checks, then remove every container,
#                                      network and volume of it
#
# Steps:
#   1. send background traffic and one GET /orders with a known W3C traceparent
#   2. fetch that trace from Tempo's API (GET /api/traces/<id>) and check it holds
#      the proxy's server span (route, outcome), its client span to the upstream
#      and the upstream's own server span, parented in that order
#   3. check the capture entry of the request carries the same trace_id (fails
#      when capture is off, unless TRACE_CHECK_SKIP_CAPTURE=1)
#   4. search Tempo with TraceQL for proxy spans by route
#   5. check Grafana provisioned the dashboard without errors, every panel query
#      runs through it and the Prometheus data source is healthy
#   6. check Prometheus has the proxy's request metrics and exemplars
#
# Env: PROXY_URL, ADMIN_URL, TEMPO_URL, GRAFANA_URL, PROM_URL,
#      CHOKEPOINT_ADMIN_TOKEN, TRACE_PROJECT (compose project name),
#      TRACE_CHECK_SKIP_CAPTURE=1 (skip step 3 on a proxy without capture)
# Needs curl and python3.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PROJECT="${TRACE_PROJECT:-chokepoint-tracecheck}"
COMPOSE=0
for arg in "$@"; do
  case "$arg" in
    --compose) COMPOSE=1 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done
PY="$(command -v python3 2>/dev/null || command -v python)"
"$PY" -c 1 2>/dev/null || PY="$(command -v python)"

AUTH=()
[ -n "${CHOKEPOINT_ADMIN_TOKEN:-}" ] && AUTH=(-H "Authorization: Bearer $CHOKEPOINT_ADMIN_TOKEN")

if [ "$COMPOSE" = 1 ]; then
  WORK="$(mktemp -d)"
  # Ephemeral loopback ports so the check never clashes with a running stack,
  # and image tags of its own so it never replaces the demo's images.
  cat > "$WORK/override.yml" <<'YAML'
x-engine: &engine
  image: chokepoint-engine:trace-check
services:
  redis: { ports: !reset [] }
  upstream-healthy: { <<: *engine, ports: !reset [] }
  upstream-slow: { <<: *engine, ports: !reset [] }
  upstream-flaky: { <<: *engine, ports: !reset [] }
  upstream-degrading: { <<: *engine, ports: !reset [] }
  upstream-tail: { <<: *engine, ports: !reset [] }
  otel-collector: { image: "chokepoint-otel-collector:trace-check", ports: !reset [] }
  prometheus: { ports: !override ["127.0.0.1::9090"] }
  tempo: { image: "chokepoint-tempo:trace-check", ports: !override ["127.0.0.1::3200"] }
  grafana: { ports: !override ["127.0.0.1::3000"] }
  proxy: { <<: *engine, ports: !override ["127.0.0.1::8080", "127.0.0.1::8081"] }
YAML
  DC=(docker compose -p "$PROJECT" -f "$ROOT/deploy/docker-compose.yml" -f "$WORK/override.yml")
  cleanup() { "${DC[@]}" down -v --remove-orphans >/dev/null 2>&1 || true; rm -rf "$WORK"; }
  trap cleanup EXIT
  "${DC[@]}" build proxy otel-collector tempo >&2
  "${DC[@]}" up -d --wait redis upstream-healthy upstream-slow upstream-flaky upstream-degrading upstream-tail \
    otel-collector prometheus tempo grafana proxy >&2
  port() { "${DC[@]}" port "$1" "$2" | tail -n1 | sed 's/.*://'; }
  PROXY_URL="http://127.0.0.1:$(port proxy 8080)"
  ADMIN_URL="http://localhost:$(port proxy 8081)"
  TEMPO_URL="http://127.0.0.1:$(port tempo 3200)"
  GRAFANA_URL="http://127.0.0.1:$(port grafana 3000)"
  PROM_URL="http://127.0.0.1:$(port prometheus 9090)"
fi
PROXY_URL="${PROXY_URL:-http://localhost:8080}"
ADMIN_URL="${ADMIN_URL:-http://localhost:8081}"
TEMPO_URL="${TEMPO_URL:-http://localhost:3200}"
GRAFANA_URL="${GRAFANA_URL:-http://localhost:3001}"
PROM_URL="${PROM_URL:-http://localhost:9090}"

fail() { echo "FAIL: $*" >&2; exit 1; }
# poll SECONDS CMD...: retry CMD once a second until it succeeds
poll() { local n="$1"; shift; for _ in $(seq 1 "$n"); do "$@" && return 0; sleep 1; done; return 1; }

echo "1. traffic and one traced request" >&2
for _ in $(seq 1 40); do
  for p in /orders /search /catalog /payments /limited; do
    curl -s -o /dev/null --max-time 5 "$PROXY_URL$p" || true
  done
done
TRACE_ID="$("$PY" -c 'import secrets; print(secrets.token_hex(16))')"
PARENT_ID="$("$PY" -c 'import secrets; print(secrets.token_hex(8))')"
code="$(curl --max-time 10 -s -o /dev/null -w '%{http_code}' -H "traceparent: 00-$TRACE_ID-$PARENT_ID-01" "$PROXY_URL/orders/42")"
[ "$code" = 200 ] || fail "GET /orders/42 answered $code"
echo "   trace $TRACE_ID" >&2

echo "2. the trace in Tempo" >&2
# Each service exports in its own batches: wait until both have arrived.
fetch_trace() {
  curl --max-time 10 -fsS -o "$1" "$TEMPO_URL/api/traces/$TRACE_ID" 2>/dev/null &&
    grep -q chokepoint-upstream "$1" && grep -q '"GET /orders"' "$1" && grep -q '"GET healthy"' "$1"
}
TRACE_JSON="$(mktemp)"
poll 90 fetch_trace "$TRACE_JSON" || fail "trace $TRACE_ID not found in Tempo with the upstream's span"
"$PY" - "$TRACE_JSON" "$PARENT_ID" <<'PY'
import base64, json, sys
doc = json.load(open(sys.argv[1]))
client_parent = sys.argv[2]

def hexid(v):
    # Tempo answers in OTLP JSON: IDs are hex or, from older versions, base64.
    if not v or (len(v) in (16, 32) and all(c in "0123456789abcdef" for c in v)):
        return v or ""
    return base64.b64decode(v).hex()

spans = []
for batch in doc.get("batches") or doc.get("resourceSpans") or []:
    svc = next((a["value"].get("stringValue") for a in batch["resource"]["attributes"] if a["key"] == "service.name"), "?")
    for ss in batch.get("scopeSpans") or batch.get("instrumentationLibrarySpans") or []:
        for s in ss["spans"]:
            attrs = {a["key"]: next(iter(a["value"].values()), None) for a in s.get("attributes", [])}
            spans.append({"svc": svc, "name": s["name"], "id": hexid(s["spanId"]), "parent": hexid(s.get("parentSpanId", "")),
                          "kind": s.get("kind"), "attrs": attrs,
                          "ms": (int(s["endTimeUnixNano"]) - int(s["startTimeUnixNano"])) / 1e6,
                          "events": [e["name"] for e in s.get("events", [])]})
byid = {s["id"]: s for s in spans}
def show(s, depth):
    keys = ("chokepoint.route", "chokepoint.outcome", "chokepoint.upstream", "chokepoint.attempts",
            "chokepoint.attempt", "chokepoint.attempt.outcome", "http.response.status_code")
    extra = " ".join(f"{k.split('.', 1)[-1]}={s['attrs'][k]}" for k in keys if k in s["attrs"])
    print(f"   {'  ' * depth}{s['svc']}: {s['name']} ({s['ms']:.2f} ms) {extra}".rstrip())
    for c in sorted((c for c in spans if c["parent"] == s["id"]), key=lambda c: c["name"]):
        show(c, depth + 1)
roots = [s for s in spans if s["parent"] not in byid]
for r in roots:
    show(r, 0)

server = [s for s in spans if s["svc"] == "chokepoint-proxy" and s["name"] == "GET /orders"]
assert server, "no proxy server span named after the route"
srv = server[0]
assert srv["parent"] == client_parent, f"proxy span parent {srv['parent']}, want the caller's {client_parent}"
assert srv["attrs"].get("chokepoint.route") == "/orders", srv["attrs"]
assert srv["attrs"].get("chokepoint.outcome") == "forwarded", srv["attrs"]
clients = [s for s in spans if s["parent"] == srv["id"] and s["svc"] == "chokepoint-proxy"]
assert clients, "no client span under the proxy span"
ups = [s for s in spans if s["parent"] == clients[0]["id"] and s["svc"].startswith("chokepoint-upstream")]
assert ups, "the upstream's span is not a child of the proxy's client span"
print("   ok: caller -> proxy server span -> upstream attempt -> upstream server span")
PY

echo "3. the capture entry carries the trace id" >&2
if [ "${TRACE_CHECK_SKIP_CAPTURE:-}" = 1 ]; then
  echo "   skipped on request (TRACE_CHECK_SKIP_CAPTURE=1)" >&2
else
  caps="$(curl --max-time 10 -sS -w '\n%{http_code}' "${AUTH[@]}" "$ADMIN_URL/captures?limit=200")" || fail "GET /captures failed"
  [ "$(echo "$caps" | tail -n1)" = 200 ] || fail "GET /captures answered $(echo "$caps" | tail -n1); capture must be on (or set TRACE_CHECK_SKIP_CAPTURE=1)"
  echo "$caps" | grep -q "\"trace_id\":\"$TRACE_ID\"" || fail "no capture entry with trace_id $TRACE_ID"
  echo "   ok: capture entry with trace_id $TRACE_ID" >&2
fi

echo "4. TraceQL search" >&2
search() {
  curl --max-time 10 -fsS -G "$TEMPO_URL/api/search" --data-urlencode 'q={ resource.service.name = "chokepoint-proxy" && span.chokepoint.route = "/catalog" }' \
    --data-urlencode "start=$(($(date +%s) - 600))" --data-urlencode "end=$(($(date +%s) + 60))" --data-urlencode limit=5 2>/dev/null |
    grep -q '"traceID"'
}
poll 60 search || fail "TraceQL search found no /catalog traces"
echo "   ok: traces found by span.chokepoint.route" >&2

echo "5. Grafana provisioning" >&2
dash() { curl --max-time 10 -fsS "$GRAFANA_URL/api/dashboards/uid/chokepoint-overview" 2>/dev/null; }
poll 60 dash >/dev/null || fail "dashboard chokepoint-overview not provisioned"
dash | "$PY" -c '
import json, sys
d = json.load(sys.stdin)["dashboard"]
p = [x for x in d["panels"] if x["type"] != "row"]
print("   ok: %s, %d panels, version %s" % (d["title"], len(p), d["version"]))' >&2
# Every query of the dashboard runs through Grafana without an error.
dash | "$PY" -c '
import json, sys, urllib.request
base = sys.argv[1]
d = json.load(sys.stdin)["dashboard"]
n = 0
for p in d["panels"]:
    for t in p.get("targets", []):
        ds = t.get("datasource", p.get("datasource")) or {}
        if ds.get("type") == "prometheus":
            expr = t["expr"].replace("$route", ".*").replace("$__rate_interval", "1m")
            q = {"refId": "A", "datasource": ds, "expr": expr, "instant": True}
        else:
            q = {"refId": "A", "datasource": ds, "queryType": "traceql", "query": t["query"], "limit": 5, "tableType": "traces"}
        body = json.dumps({"queries": [q], "from": "now-10m", "to": "now"}).encode()
        req = urllib.request.Request(base + "/api/ds/query", data=body, headers={"Content-Type": "application/json"})
        try:
            res = json.load(urllib.request.urlopen(req, timeout=30))
        except urllib.error.HTTPError as e:
            res = json.load(e)
        err = res.get("results", {}).get("A", {}).get("error")
        if err:
            sys.exit("panel %r: %s" % (p["title"], err))
        n += 1
print("   ok: all %d panel queries run without errors" % n)' "$GRAFANA_URL" >&2 || fail "a dashboard query failed"
if [ "$COMPOSE" = 1 ]; then
  errs="$("${DC[@]}" logs grafana 2>&1 | grep -iE 'level=(error|eror)' | grep -iE 'provision|dashboard|datasource' || true)"
  [ -z "$errs" ] || fail "Grafana logged provisioning errors: $errs"
  echo "   ok: no provisioning errors in the Grafana log" >&2
fi
# The Tempo data source has no health endpoint in this Grafana version; its
# TraceQL panels above went through it.
out="$(curl --max-time 10 -fsS "$GRAFANA_URL/api/datasources/uid/prometheus/health" 2>&1)" || fail "Prometheus data source health: $out"
echo "$out" | grep -q '"status":"OK"' || fail "Prometheus data source: $out"
echo "   ok: Prometheus data source healthy, Tempo answered the dashboard's TraceQL queries" >&2

echo "6. Prometheus metrics and exemplars" >&2
series() {
  curl --max-time 10 -fsS -G "$PROM_URL/api/v1/query" --data-urlencode 'query=sum(chokepoint_requests_total)' 2>/dev/null | grep -q '"value"'
}
poll 60 series || fail "no chokepoint_requests_total in Prometheus"
exemplars() {
  curl --max-time 10 -fsS -G "$PROM_URL/api/v1/query_exemplars" --data-urlencode 'query=chokepoint_request_duration_seconds_bucket' \
    --data-urlencode "start=$(($(date +%s) - 600))" --data-urlencode "end=$(($(date +%s) + 60))" 2>/dev/null | grep -q '"trace_id"'
}
poll 60 exemplars || fail "no exemplars with trace_id on chokepoint_request_duration_seconds_bucket"
echo "   ok: request metrics and exemplars with trace_id" >&2
echo "PASS" >&2
