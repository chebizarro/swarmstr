#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
runner="${1:-go}"
case "$runner" in
  go|c|swift|macos-app) ;;
  *) echo "No runner registered for $runner" >&2; exit 2 ;;
esac
unset METIQ_CONFORMANCE_NATIVE METIQ_CONFORMANCE_SWIFT METIQ_MACOS_APP_SMOKE
# Keep all build artifacts and private profiles inside this checkout.
scratch="$(mktemp -d "$PWD/apps/linux/.conformance.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT
# Keep build caches while isolating test HOME and application state.
export GOPATH="$(go env GOPATH)" GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)"
export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" XDG_STATE_HOME="$scratch/state" XDG_CACHE_HOME="$scratch/cache" XDG_DATA_HOME="$scratch/data" TMPDIR="$scratch/tmp"
mkdir -p -- "$HOME" "$XDG_CONFIG_HOME" "$XDG_STATE_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME" "$TMPDIR"
if [[ "$runner" == c ]]; then
  meson setup "$scratch/build" apps/linux
  meson compile -C "$scratch/build"
  meson test -C "$scratch/build" --print-errorlogs -v
  export METIQ_CONFORMANCE_NATIVE="$scratch/build/metiq-conformance"
fi
go build -o "$scratch/metiqd" ./cmd/metiqd
if [[ "$runner" == c ]]; then
  go test -race -count=1 -v -run '^TestNativeGatewayClient' ./internal/gateway/protocol/contract
elif [[ "$runner" == swift ]]; then
  swift test --package-path apps/macos
  swift build --package-path apps/macos --product MetiqConformance
  METIQ_CONFORMANCE_SWIFT="$(swift build --package-path apps/macos --show-bin-path)/MetiqConformance"
  export METIQ_CONFORMANCE_SWIFT
  test -x "$METIQ_CONFORMANCE_SWIFT"
  go test -v -count=1 -run '^TestGatewayClientBehaviourTraces$' ./internal/gateway/protocol/contract
  swift build --package-path apps/macos --product MetiqRelayChatFixture
  METIQ_RELAY_CHAT_FIXTURE="$(dirname "$METIQ_CONFORMANCE_SWIFT")/MetiqRelayChatFixture"
  test -x "$METIQ_RELAY_CHAT_FIXTURE"
  METIQ_RELAY_CHAT_FIXTURE="$METIQ_RELAY_CHAT_FIXTURE" \
    go test -v -count=1 -run '^TestRemoteChatNativeLoopback$' ./apps/linux/src/relaychat/interop
elif [[ "$runner" == macos-app ]]; then
  swift test --package-path "$PWD/apps/macos"
  bash "$PWD/apps/macos/build-app.sh" "$scratch/Metiq.app"
  export METIQ_MACOS_APP_SMOKE="$scratch/Metiq.app/Contents/MacOS/MetiqApp"
else
  go test -race ./internal/gateway/protocol/contract ./internal/gateway/ws ./pkg/metiqclient
fi
METIQ_CONFORMANCE_DAEMON="$scratch/metiqd" go test -race -count=1 -v -run '^Test(LiveGatewayClientConformance|DesktopTenancyLive|NativeNodeRunners|NativeNodeInvocationRestart|NodeRejectsPendingPairing|NodeDuplicateInvokeDoesNotCaptureTwice)$' ./cmd/metiqd
