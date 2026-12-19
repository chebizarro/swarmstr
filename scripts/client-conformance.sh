#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
client="${1:-go}"
case "$client" in
  go|swift) ;;
  *) echo "No runner registered for $1" >&2; exit 2 ;;
esac
scratch="$(mktemp -d -t metiq-parity-agent=w2-gateway-families.XXXXXX)"
trap 'rm -rf -- "$scratch"' EXIT
# Keep build caches while isolating test HOME and application state.
export GOPATH="$(go env GOPATH)" GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)"
export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" XDG_STATE_HOME="$scratch/state" XDG_CACHE_HOME="$scratch/cache" XDG_DATA_HOME="$scratch/data"
mkdir -p -- "$HOME" "$XDG_CONFIG_HOME" "$XDG_STATE_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME"
unset METIQ_CONFORMANCE_SWIFT
go build -o "$scratch/metiqd" ./cmd/metiqd
if [[ "$client" == swift ]]; then
  swift test --package-path apps/macos
  swift build --package-path apps/macos --product MetiqConformance
  METIQ_CONFORMANCE_SWIFT="$(swift build --package-path apps/macos --show-bin-path)/MetiqConformance"
  export METIQ_CONFORMANCE_SWIFT
  test -x "$METIQ_CONFORMANCE_SWIFT"
  go test -v -count=1 -run '^TestGatewayClientBehaviourTraces$' ./internal/gateway/protocol/contract
else
  go test -race ./internal/gateway/protocol/contract ./internal/gateway/ws ./pkg/metiqclient
fi
METIQ_CONFORMANCE_DAEMON="$scratch/metiqd" go test -race -v -count=1 -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd
