#!/usr/bin/env bash
# P4 demo (step 4 of the 60-second demo): send a JSON POST through the proxy,
# find it in the capture store, replay it with one field changed and show the
# diff of the two responses.
#
#   scripts/demo-p4.sh             against a running stack (proxy :8080, admin :8081)
#   scripts/demo-p4.sh --compose   start redis, upstream-healthy and the proxy in a
#                                  throwaway Compose project, run the demo, then
#                                  remove every container, network and volume of it
#
# Env: PROXY_URL, ADMIN_URL, CHOKEPOINT_ADMIN_TOKEN, DEMO_PROJECT
# Needs curl; python3 (optional) pretty-prints JSON.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PROXY="${PROXY_URL:-http://localhost:8080}"
ADMIN="${ADMIN_URL:-http://localhost:8081}"
PROJECT="${DEMO_PROJECT:-chokepoint-p4demo}"

AUTH=()
if [[ -n "${CHOKEPOINT_ADMIN_TOKEN:-}" ]]; then
  AUTH=(-H "Authorization: Bearer $CHOKEPOINT_ADMIN_TOKEN")
fi

if [[ "${1:-}" == "--compose" ]]; then
  DC=(docker compose -p "$PROJECT" -f "$ROOT/deploy/docker-compose.yml")
  cleanup() { "${DC[@]}" down -v --remove-orphans >/dev/null 2>&1 || true; }
  trap cleanup EXIT
  echo "== starting redis, upstream-healthy and proxy (project $PROJECT)"
  CHOKEPOINT_CAPTURE=true "${DC[@]}" up -d --build --wait --wait-timeout 300 --no-deps redis upstream-healthy proxy
fi

pretty() {
  if command -v python3 >/dev/null 2>&1 && python3 -c 'import json' >/dev/null 2>&1; then
    python3 -m json.tool
  else
    cat
    echo
  fi
}
# first_id [prefix]: the first "id" value (after prefix) in JSON on stdin.
first_id() { grep -o "${1:-}\"id\":\"[^\"]*\"" | head -n1 | sed 's/.*"id":"\([^"]*\)"/\1/'; }
admin() { curl -fsS --max-time 15 "${AUTH[@]}" "$@"; }

for _ in $(seq 1 60); do
  curl -fsS -o /dev/null --max-time 2 "$ADMIN/healthz" && break
  sleep 1
done

NONCE="demo-$(date +%s)-$RANDOM"
echo "== 1. POST a JSON order through the proxy (note: $NONCE)"
curl -fsS --max-time 10 -X POST "$PROXY/orders" \
  -H 'Content-Type: application/json' -H 'X-Api-Key: demo' -H 'Authorization: Bearer not-for-the-log' \
  --data "{\"item\":\"widget\",\"qty\":2,\"note\":\"$NONCE\"}" | pretty

FILTER="route:/orders method:POST $NONCE"
echo "== 2. find it: GET /captures?q=$FILTER"
LIST="$(admin -G "$ADMIN/captures" --data-urlencode "q=$FILTER" --data-urlencode "limit=5")"
echo "$LIST" | pretty
ID="$(echo "$LIST" | first_id)"
[[ -n "$ID" ]] || { echo "FAIL: the request was not captured" >&2; exit 1; }

echo "== 3. the captured entry $ID (Authorization is redacted)"
ENTRY="$(admin "$ADMIN/captures/$ID")"
echo "$ENTRY" | pretty
if echo "$ENTRY" | grep -q 'not-for-the-log'; then
  echo "FAIL: a redacted header value was stored" >&2
  exit 1
fi

echo "== 4. replay it with qty changed from 2 to 5"
REPLAY="$(admin -X POST "$ADMIN/captures/$ID/replay" -H 'Content-Type: application/json' \
  --data "{\"body\":{\"item\":\"widget\",\"qty\":5,\"note\":\"$NONCE\"}}")"
echo "$REPLAY" | pretty
NEW="$(echo "$REPLAY" | first_id '"entry":{')"
if ! echo "$REPLAY" | grep -q '"path":"/echo/qty"'; then
  echo "FAIL: the diff does not show the changed field" >&2
  exit 1
fi

echo "== 5. GET /captures/$ID/diff/$NEW"
admin "$ADMIN/captures/$ID/diff/$NEW" | pretty

echo "ok   captured, found, replayed with an edit, diff shows /echo/qty 2 -> 5"
