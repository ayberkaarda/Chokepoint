#!/usr/bin/env bash
# Load generator accuracy: the built-in open-model generator against a
# reference tool (vegeta, pinned) at the same constant rates, against the
# same demo upstream, one after the other. The proxy is only the host of the
# generator here: its run targets the upstream directly through the
# CHOKEPOINT_LOADGEN_TARGETS allowlist, so both tools measure the same path.
#
#   scripts/bench-p5-loadgen.sh            rates 500 2000 5000, 20 s each
#   RATES="1000" DURATION=10 scripts/bench-p5-loadgen.sh
#
# Everything runs in throwaway containers on a private network that is
# removed at the end. Needs docker and curl. Results go to $OUT (default
# bench-p5-loadgen-results) as one JSON file per tool and rate.
set -euo pipefail
# Keep Git Bash on Windows from rewriting container paths.
export MSYS_NO_PATHCONV=1

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RATES="${RATES:-500 2000 5000}"
DURATION="${DURATION:-20}"
LATENCY="${UPSTREAM_LATENCY:-2ms}"
OUT="${OUT:-bench-p5-loadgen-results}"
VEGETA_VERSION="v12.12.0"
NET="chokepoint-p5acc"
IMAGE="chokepoint-engine:dev"
ADMIN="http://localhost:18081"
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"
cd "$ROOT"

cleanup() {
  docker rm -f p5acc-upstream p5acc-proxy >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

echo "== building $IMAGE and the reference tool (vegeta $VEGETA_VERSION)"
docker build -q -t "$IMAGE" engine >/dev/null
docker build -q -t chokepoint-vegeta:"$VEGETA_VERSION" - >/dev/null <<EOF
FROM golang:1.24.13-alpine
RUN go install github.com/tsenart/vegeta/v12@$VEGETA_VERSION
ENTRYPOINT ["/go/bin/vegeta"]
EOF

docker network create "$NET" >/dev/null
docker run -d --name p5acc-upstream --network "$NET" "$IMAGE" \
  /usr/local/bin/upstream -mode healthy -latency "$LATENCY" -listen :9001 >/dev/null
# The admin API listens on all of the container's interfaces without a token
# (explicit opt-in); its port is published on loopback only.
docker run -d --name p5acc-proxy --network "$NET" -p 127.0.0.1:18081:8081 \
  -e CHOKEPOINT_ADMIN_LISTEN=:8081 -e CHOKEPOINT_ADMIN_INSECURE=true \
  -e CHOKEPOINT_LOADGEN_TARGETS=http://p5acc-upstream:9001 \
  -e CHOKEPOINT_LOADGEN_MAX_RPS=20000 -e CHOKEPOINT_LOADGEN_MAX_CONCURRENCY=2000 \
  "$IMAGE" /usr/local/bin/chokepoint >/dev/null
for _ in $(seq 1 60); do
  curl -fsS -o /dev/null --max-time 2 "$ADMIN/healthz" && break
  sleep 1
done

field() { grep -o "\"$1\":[^,}]*" | head -n1 | sed "s/\"$1\"://; s/\"//g"; }

for rate in $RATES; do
  echo "== rate $rate/s for ${DURATION}s: vegeta"
  docker run --rm --network "$NET" --entrypoint sh chokepoint-vegeta:"$VEGETA_VERSION" -c \
    "echo 'GET http://p5acc-upstream:9001/acc' | /go/bin/vegeta attack -rate=$rate/s -duration=${DURATION}s -timeout=10s -max-workers=2000 | /go/bin/vegeta report -type=json" \
    > "$OUT/vegeta-$rate.json"
  echo "   $(cat "$OUT/vegeta-$rate.json")"
  sleep 2

  echo "== rate $rate/s for ${DURATION}s: built-in generator"
  START="$(curl -fsS -X POST "$ADMIN/loadgen/runs" -H 'Content-Type: application/json' --data \
    "{\"name\":\"accuracy $rate\",\"target\":\"http://p5acc-upstream:9001\",\"path\":\"/acc\",\"timeout\":\"10s\",\"max_in_flight\":2000,
      \"stages\":[{\"model\":\"open\",\"rate\":$rate,\"duration\":\"${DURATION}s\"}]}")"
  ID="$(echo "$START" | field id)"
  for _ in $(seq 1 $((DURATION + 30))); do
    sleep 1
    REPORT="$(curl -fsS "$ADMIN/loadgen/runs/$ID")"
    [[ "$(echo "$REPORT" | field status)" == "running" ]] || break
  done
  echo "$REPORT" > "$OUT/loadgen-$rate.json"
  echo "   $(echo "$REPORT" | grep -o '"summary":{[^}]*}' | head -n1)"
  sleep 2
done
echo "results in $OUT"
