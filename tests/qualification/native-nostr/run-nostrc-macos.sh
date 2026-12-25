#!/bin/bash
set -euo pipefail

if [[ $# != 1 ]]; then
    echo "usage: bash $0 /path/to/local/nostrc" >&2
    exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../.." && pwd)
pin=e56af6891c4337e0f78ed6327a5d5f6afefbe2de
scratch=$(mktemp -d "$HOME/.metiq-nostrc-probe.XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
mkdir "$scratch/nostrc"
git -C "$1" archive "$pin" | tar -x -C "$scratch/nostrc"
build="$scratch/build"
cmake -S "$scratch/nostrc" -B "$build" -G Ninja \
    -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
    -DCMAKE_PROJECT_INCLUDE="$here/nostrc-probe.cmake" \
    -DWITH_NOSTRDB=OFF -DLIBNOSTR_WITH_NOSTRDB=OFF -DENABLE_NIP57=OFF \
    -DBUILD_TESTING=OFF -DBUILD_TESTING_FRAMEWORK=OFF -DLIBNOSTR_BUILD_TESTS=OFF \
    -DBUILD_NOSTR_GTK=OFF -DBUILD_NOSTR_GOBJECT=OFF -DBUILD_APPS=OFF \
    -DBUILD_RELAYD=OFF -DSIGNET_ENABLE=OFF -DBUILD_FIPS=OFF \
    -DBUILD_LIBHANAMI=OFF -DBUILD_LIBMARMOT=OFF -DBUILD_MARMOT_GOBJECT=OFF \
    -DBUILD_LIBBLOSSOM=OFF -DBUILD_LIBVAULT=OFF -DBUILD_LIBPORTHOME=OFF -DENABLE_NIP42=ON
cmake --build "$build" --parallel 4 --target test_nip44_vectors metiq-nostrc-vectors metiq-nostrc-loopback nip11 nip42
file "$build/metiq-nostrc-vectors" "$build/metiq-nostrc-loopback"
stat -f '%z bytes %N' "$build/metiq-nostrc-vectors" "$build/metiq-nostrc-loopback"
otool -L "$build/metiq-nostrc-loopback"

# A vector regression must not hide unrelated relay or signer results.
status=0
run() {
    local label=$1 rc=0
    shift
    "$@" || rc=$?
    printf '%s exit %d\n' "$label" "$rc"
    if (( rc != 0 )); then status=1; fi
}
cd "$repo"
run nip44 "$build/nips/nip44/test_nip44_vectors"
run private-message "$build/metiq-nostrc-vectors" docs/protocols/schema/gateway-v4/vectors/private_message.json
run loopback env METIQ_NOSTRC_FIXTURE="$build/metiq-nostrc-loopback" go test -race -v -count=1 \
    -run '^TestNostrcQualificationLoopback$' ./apps/linux/src/relaychat/interop
exit "$status"
