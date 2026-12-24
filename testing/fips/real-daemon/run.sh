#!/usr/bin/env bash
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/swarmstr-fips.XXXXXXXX")"
COMPOSE=(docker compose -p "swarmstr-fips-$$" -f "$HERE/docker-compose.yml")
PROBE_BIN="$WORK_DIR/swarmstr-fips-probe"
SERVER_A_LOG="$WORK_DIR/server-a.log"
SERVER_B_LOG="$WORK_DIR/server-b.log"
FIPS_REF="adff28a104951e4aa68809ae07cf960a15831183"
FIPS_TEST_IMAGE="${FIPS_TEST_IMAGE:-fips-test:latest}"
FIPS_REAL_DAEMON_REQUIRED="${FIPS_REAL_DAEMON_REQUIRED:-0}"
FIPS_DIAGNOSTICS_DIR="${FIPS_DIAGNOSTICS_DIR:-}"
FIPS_GATEWAY_V4="${FIPS_GATEWAY_V4:-0}"
export FIPS_TEST_IMAGE

NPUB_A="npub1sjlh2c3x9w7kjsqg2ay080n2lff2uvt325vpan33ke34rn8l5jcqawh57m"
NPUB_B="npub1tdwa4vjrjl33pcjdpf2t4p027nl86xrx24g4d3avg4vwvayr3g8qhd84le"
NODE_A=""
NODE_B=""
RELAY=""
STARTED=false

cleanup() {
  if "$STARTED"; then
    "${COMPOSE[@]}" down -v --remove-orphans >&2 || return 1
  fi
  rm -rf -- "$WORK_DIR"
}
diagnostics() {
  for container in "$RELAY" "$NODE_A" "$NODE_B"; do
    [[ -n "$container" ]] || continue
    echo "--- $container logs ---" >&2
    docker logs "$container" 2>&1 | tail -100 >&2 || true
  done
  for container in "$NODE_A" "$NODE_B"; do
    [[ -n "$container" ]] || continue
    echo "--- $container peers ---" >&2
    docker exec "$container" fipsctl show peers >&2 || true
    echo "--- $container links ---" >&2
    docker exec "$container" fipsctl show links >&2 || true
  done
}
on_exit() {
  status=$?
  trap - EXIT
  if (( status != 0 )) && "$STARTED"; then
    if [[ -n "$FIPS_DIAGNOSTICS_DIR" ]]; then
      mkdir -p "$FIPS_DIAGNOSTICS_DIR"
      diagnostics 2>&1 | tee "$FIPS_DIAGNOSTICS_DIR/diagnostics.log" >&2
      [[ -f "$SERVER_A_LOG" ]] && cp "$SERVER_A_LOG" "$FIPS_DIAGNOSTICS_DIR/server-a.log"
      [[ -f "$SERVER_B_LOG" ]] && cp "$SERVER_B_LOG" "$FIPS_DIAGNOSTICS_DIR/server-b.log"
      [[ -f "$WORK_DIR/metiqd.log" ]] && cp "$WORK_DIR/metiqd.log" "$FIPS_DIAGNOSTICS_DIR/metiqd.log"
    else
      diagnostics
    fi
  fi
  cleanup || status=1
  exit "$status"
}
trap on_exit EXIT
trap 'exit 130' INT TERM

command -v docker >/dev/null || { echo "docker is required" >&2; exit 1; }
docker info >/dev/null
if ! docker image inspect "$FIPS_TEST_IMAGE" >/dev/null 2>&1; then
  message="SKIP: real FIPS daemon image '$FIPS_TEST_IMAGE' is unavailable; see testing/fips/real-daemon/README.md"
  if [[ "$FIPS_REAL_DAEMON_REQUIRED" == "1" ]]; then
    echo "$message" >&2
    exit 1
  fi
  echo "$message"
  exit 0
fi

revision="$(docker image inspect "$FIPS_TEST_IMAGE" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}')"
if [[ "$revision" != "$FIPS_REF" ]]; then
  echo "Expected FIPS image revision $FIPS_REF, got '${revision:-unlabeled}'" >&2
  exit 1
fi

case "$(docker image inspect "$FIPS_TEST_IMAGE" --format '{{.Architecture}}')" in
  amd64|x86_64) GOARCH=amd64 ;;
  arm64|aarch64) GOARCH=arm64 ;;
  *) echo "unsupported FIPS image architecture" >&2; exit 1 ;;
esac
FIPS_TEST_PLATFORM="${FIPS_TEST_PLATFORM:-linux/$GOARCH}"
export FIPS_TEST_PLATFORM

echo "==> Building swarmstr probe for linux/$GOARCH"
(
  cd "$ROOT"
  CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" \
    go build -tags=experimental_fips -o "$PROBE_BIN" \
    ./testing/fips/real-daemon/cmd/swarmstr-fips-probe
)
chmod 755 "$PROBE_BIN"
export PROBE_BIN

# Docker replays persisted logs before following, so readiness records cannot
# be lost between container startup and attaching the log reader. Scope to the
# current start so that the restart check cannot consume stale readiness.
wait_log() {
  local container="$1" marker="$2" started line pid ready=false
  local deadline=$((SECONDS + 60))
  started="$(docker inspect --format '{{.State.StartedAt}}' "$container")"
  exec 9< <(exec docker logs --since "$started" --follow "$container" 2>&1)
  pid=$!
  while (( SECONDS < deadline )) && IFS= read -r -t "$((deadline - SECONDS))" line <&9; do
    if [[ "$line" == *"$marker"* ]]; then
      ready=true
      break
    fi
  done
  exec 9<&-
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  "$ready" || { echo "Missing readiness record '$marker' in $container" >&2; return 1; }
}

wait_ready() {
  local line
  if ! IFS= read -r -t 65 line || [[ "$line" != READY ]]; then
    echo "Missing probe readiness record: ${line:-no output}" >&2
    return 1
  fi
}

check_node() {
  local container="$1" npub="$2"
  wait_log "$container" 'Control socket listening'
  wait_log "$container" 'IPv6 adapter status socket listening'
  wait_log "$container" 'DNS responder started for .fips domain'
  docker exec "$container" /usr/local/bin/swarmstr-fips-probe status --self "$npub"
}

echo "==> Starting isolated relay from Compose"
STARTED=true
"${COMPOSE[@]}" up -d relay
RELAY="$("${COMPOSE[@]}" ps -q relay)"
wait_log "$RELAY" 'Nostr relay listening on'

# EOSE arms the subscription before either daemon can publish. Completion is
# both validated EVENTs, not the (initially empty) backfill boundary.
mkfifo "$WORK_DIR/advert"
docker exec "$RELAY" /usr/local/bin/swarmstr-fips-probe advert \
  --relay ws://127.0.0.1:7777 --authors "$NPUB_A,$NPUB_B" >"$WORK_DIR/advert" &
ADVERT=$!
exec 3<"$WORK_DIR/advert"
wait_ready <&3

echo "==> Starting two real FIPS daemons from $FIPS_TEST_IMAGE"
"${COMPOSE[@]}" up -d fips-a fips-b
NODE_A="$("${COMPOSE[@]}" ps -q fips-a)"
NODE_B="$("${COMPOSE[@]}" ps -q fips-b)"
check_node "$NODE_A" "$NPUB_A"
check_node "$NODE_B" "$NPUB_B"
wait "$ADVERT"
cat <&3
exec 3<&-

echo "==> Waiting for Nostr-discovered peer links"
wait_log "$NODE_A" 'Connection promoted to active peer'
wait_log "$NODE_B" 'Connection promoted to active peer'

if [[ "$FIPS_GATEWAY_V4" == "1" ]]; then
  source "$HERE/gateway-v4.sh"
  run_gateway_v4
  exit 0
fi

echo "==> Starting production DM/control listeners"
mkfifo "$WORK_DIR/a" "$WORK_DIR/b"
docker exec "$NODE_A" /usr/local/bin/swarmstr-fips-probe serve \
  --self "$NPUB_A" --peer "$NPUB_B" --expect-text "B to A" >"$WORK_DIR/a" 2>"$SERVER_A_LOG" &
SERVER_A=$!
exec 4<"$WORK_DIR/a"
docker exec "$NODE_B" /usr/local/bin/swarmstr-fips-probe serve \
  --self "$NPUB_B" --peer "$NPUB_A" --expect-text "A to B" >"$WORK_DIR/b" 2>"$SERVER_B_LOG" &
SERVER_B=$!
exec 5<"$WORK_DIR/b"
wait_ready <&4
wait_ready <&5

echo "==> Verifying fail-closed sender authentication"
docker exec "$NODE_A" /usr/local/bin/swarmstr-fips-probe send-raw \
  --self "$NPUB_A" --to "$NPUB_B" --claim "$NPUB_B"
docker exec "$NODE_B" /usr/local/bin/swarmstr-fips-probe send-raw \
  --self "$NPUB_B" --to "$NPUB_A" --claim "$NPUB_A"
docker exec "$NODE_A" /usr/local/bin/swarmstr-fips-probe control \
  --self "$NPUB_A" --to "$NPUB_B" --claim "$NPUB_B" --expect-error
docker exec "$NODE_B" /usr/local/bin/swarmstr-fips-probe control \
  --self "$NPUB_B" --to "$NPUB_A" --claim "$NPUB_A" --expect-error

echo "==> Exercising bidirectional authenticated DM and control"
docker exec "$NODE_A" /usr/local/bin/swarmstr-fips-probe send \
  --self "$NPUB_A" --to "$NPUB_B" --text "A to B"
docker exec "$NODE_B" /usr/local/bin/swarmstr-fips-probe send \
  --self "$NPUB_B" --to "$NPUB_A" --text "B to A"
docker exec "$NODE_A" /usr/local/bin/swarmstr-fips-probe control \
  --self "$NPUB_A" --to "$NPUB_B"
docker exec "$NODE_B" /usr/local/bin/swarmstr-fips-probe control \
  --self "$NPUB_B" --to "$NPUB_A"

wait "$SERVER_A"
wait "$SERVER_B"
cat "$SERVER_A_LOG" "$SERVER_B_LOG"
cat <&4
cat <&5
exec 4<&- 5<&-

echo "==> Verifying identity and adapter status after restart"
"${COMPOSE[@]}" restart fips-a fips-b
check_node "$NODE_A" "$NPUB_A"
check_node "$NODE_B" "$NPUB_B"

echo "real FIPS daemon interoperability PASSED"
