#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
case "${1:-go}" in
  go) ;;
  *) echo "No runner registered for $1" >&2; exit 2 ;;
esac
scratch="$(mktemp -d -t metiq-parity-agent=w2-gateway-families.XXXXXX)"
trap 'rm -rf -- "$scratch"' EXIT
# Keep build caches while isolating test HOME and application state.
export GOPATH="$(go env GOPATH)" GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)"
export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" XDG_STATE_HOME="$scratch/state" XDG_CACHE_HOME="$scratch/cache" XDG_DATA_HOME="$scratch/data"
mkdir -p -- "$HOME" "$XDG_CONFIG_HOME" "$XDG_STATE_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME"
go build -o "$scratch/metiqd" ./cmd/metiqd
go test -race ./internal/gateway/protocol/contract ./internal/gateway/ws ./pkg/metiqclient
METIQ_CONFORMANCE_DAEMON="$scratch/metiqd" go test -race -count=1 -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd
