# Sourced by run.sh after the shared relay, sidecars, DNS and peer-link readiness.
run_gateway_v4() {
  local fixture=/var/lib/metiq-fixture line deadline ready=false
  local probe=/usr/local/bin/swarmstr-fips-probe daemon=/usr/local/bin/metiqd
  echo "==> Building the production metiqd for linux/$GOARCH"
  (
    cd "$ROOT"
    CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" \
      go build -tags=experimental_fips -o "$WORK_DIR/metiqd" ./cmd/metiqd
  )
  docker cp "$WORK_DIR/metiqd" "$NODE_A:$daemon"
  docker exec "$NODE_A" install -d -m 0700 "$fixture" "$fixture/.metiq"
  docker exec "$NODE_B" install -d -m 0700 "$fixture"
  docker exec "$NODE_A" "$probe" gateway-fixture --dir "$fixture/.metiq" \
    --key /var/lib/fips-fixture/fips.key --peer "$NPUB_B" --relay ws://198.18.77.10:7777
  # Copy only the disposable device credential to the client container.
  docker exec "$NODE_A" cat "$fixture/.metiq/device.seed" |
    docker exec -i "$NODE_B" sh -ec 'umask 077; cat >"$1/device.seed"' sh "$fixture"

  mkfifo "$WORK_DIR/metiqd-output"
  docker exec -e HOME="$fixture" -e XDG_CONFIG_HOME="$fixture/config" \
    -e XDG_STATE_HOME="$fixture/state" -e XDG_CACHE_HOME="$fixture/cache" \
    -w "$fixture" "$NODE_A" "$daemon" \
    --bootstrap "$fixture/.metiq/bootstrap.json" --config "$fixture/.metiq/config.json" \
    2>&1 | tee "$WORK_DIR/metiqd.log" >"$WORK_DIR/metiqd-output" &
  exec 6<"$WORK_DIR/metiqd-output"
  deadline=$((SECONDS + 120))
  while (( SECONDS < deadline )) && IFS= read -r -t "$((deadline - SECONDS))" line <&6; do
    if [[ "$line" == *'FIPS gateway websocket listening on '* ]]; then
      ready=true
      break
    fi
    if [[ "$line" == *'FIPS gateway websocket refused startup:'* ]]; then
      break
    fi
  done
  # Keep draining output past the readiness record until Compose stops the node.
  cat <&6 >/dev/null &
  exec 6<&-
  if ! "$ready"; then
    tail -80 "$WORK_DIR/metiqd.log" >&2
    echo "metiqd did not open its FIPS gateway listener" >&2
    return 1
  fi

  docker exec "$NODE_A" "$probe" gateway-check --local
  docker exec "$NODE_B" "$probe" gateway-check --peer "$NPUB_A" --device "$fixture/device.seed"
}
