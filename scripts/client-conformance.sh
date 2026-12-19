#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
case "${1:-go}" in
  go) ;;
  *) echo "No runner registered for $1" >&2; exit 2 ;;
esac
scratch="$(mktemp -d -t metiq-parity-agent=w2-gateway-families.XXXXXX)"
trap 'rm -rf -- "$scratch"' EXIT
go build -o "$scratch/metiqd" ./cmd/metiqd
go test -race ./internal/gateway/protocol/contract ./internal/gateway/ws ./pkg/metiqclient
METIQ_CONFORMANCE_DAEMON="$scratch/metiqd" go test -race -count=1 -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd
