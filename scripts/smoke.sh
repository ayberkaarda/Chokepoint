#!/usr/bin/env bash
# Smoke test: every health endpoint and the admin API's read endpoints answer,
# and the proxy forwards one request.
set -euo pipefail

RETRIES="${SMOKE_RETRIES:-40}"
DELAY="${SMOKE_DELAY:-3}"

# With CHOKEPOINT_ADMIN_TOKEN set, the admin API wants it on every endpoint
# but /healthz; sending it everywhere is harmless.
AUTH=()
if [[ -n "${CHOKEPOINT_ADMIN_TOKEN:-}" ]]; then
  AUTH=(-H "Authorization: Bearer $CHOKEPOINT_ADMIN_TOKEN")
fi

wait_for() {
  local name="$1" url="$2" i
  for ((i = 1; i <= RETRIES; i++)); do
    local auth=()
    [[ "$url" == *:8081/* ]] && auth=("${AUTH[@]}")
    if curl -fsS -o /dev/null --max-time 5 "${auth[@]}" "$url"; then
      echo "ok   $name ($url)"
      return 0
    fi
    sleep "$DELAY"
  done
  echo "FAIL $name ($url)" >&2
  return 1
}

failed=0
check() { wait_for "$@" || failed=1; }

check proxy-admin         http://localhost:8081/healthz
check admin-rules         http://localhost:8081/rules
check admin-stats         http://localhost:8081/stats
check upstream-healthy    http://localhost:9001/healthz
check upstream-slow       http://localhost:9002/healthz
check upstream-flaky      http://localhost:9003/healthz
check upstream-degrading  http://localhost:9004/healthz
check web                 http://localhost:3000/api/health
check otel-collector      http://localhost:13133/
check prometheus          http://localhost:9090/-/ready
check tempo               http://localhost:3200/ready
check grafana             http://localhost:3001/api/health

# redis has no HTTP endpoint; its container healthcheck (redis-cli ping) gates the proxy.

code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 http://localhost:8080/ || true)"
if [[ "$code" == "200" ]]; then
  echo "ok   proxy data plane (GET :8080/ -> 200)"
else
  echo "FAIL proxy data plane (GET :8080/ -> ${code:-none})" >&2
  failed=1
fi

exit "$failed"
