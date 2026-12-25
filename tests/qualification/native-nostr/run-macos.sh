#!/bin/bash
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
case "${1:-}" in
  swift-nostr|swift-nostr-pinned|nostr-sdk-ios|rust|relay) candidate=$1 ;;
  *) echo "usage: bash $0 {swift-nostr|swift-nostr-pinned|nostr-sdk-ios|rust|relay}" >&2; exit 2 ;;
esac
scratch=$(mktemp -d "${TMPDIR:-/tmp}/metiq-w57.XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
export CLANG_MODULE_CACHE_PATH="$scratch/clang-cache"
export GIT_TERMINAL_PROMPT=0
pm=(--disable-dependency-cache --cache-path "$scratch/cache" --config-path "$scratch/config" --security-path "$scratch/security")
checksum=269ed0f69e4c192512cc779e78c555090cebc7c785b609e338a62afc3ce25040

checkout() {
    git init -q "$2"
    git -C "$2" remote add origin "https://github.com/$1"
    git -C "$2" fetch -q --depth 1 origin "$3"
    git -C "$2" checkout -q --detach FETCH_HEAD
    git -C "$2" rev-parse HEAD
}
check_vectors() {
    printf '%s  %s\n' "$checksum" "$1" | shasum -a 256 -c -
}

swift --version
case "$candidate" in
    swift-nostr*)
        checkout yysskk/swift-nostr "$scratch/candidate" b2583c0d103bcc5c0e0b789767fc921642b59606
        cd "$scratch/candidate"
        check_vectors Tests/NostrCoreTests/Resources/nip44.vectors.json
        filter=NIP44VectorTests
        if [[ "$candidate" == swift-nostr-pinned ]]; then
            swift package "${pm[@]}" resolve swift-secp256k1 --version 0.24.0
            filter='NIP44VectorTests|GiftWrap|RemoteSignerNostrConnectFlowTests|RemoteSignerSessionTests|Authentication|RelayPoolDeduplicationTests|RelayPoolUnsubscribeTests'
        fi
        swift test "${pm[@]}" -c release -j 2 --filter "$filter"
        ;;
    nostr-sdk-ios)
        checkout nostr-sdk/nostr-sdk-ios "$scratch/candidate" e5855cbd3bdabf44075fd2abdf76f63bac4cbd5f
        cd "$scratch/candidate"
        check_vectors Tests/NostrSDKTests/Fixtures/nip44.vectors.json
        swift test "${pm[@]}" -c release -j 2 -Xswiftc -strict-concurrency=complete --filter NIP44v2EncryptingTests
        ;;
    rust)
        checkout nostrdevkit/nostr-sdk-swift "$scratch/nostr-sdk-swift" 66c4ba365b7251cb814b1b5e5c12c16091d1679e
        checkout paulmillr/nip44 "$scratch/spec" 671a1f04bcfacaf125b0db68adc45bc9ce0e763b
        check_vectors "$scratch/spec/nip44.vectors.json"
        mkdir -p "$scratch/consumer/Sources/Probe"
        cp "$here/RustProbe.swift" "$scratch/consumer/Sources/Probe/main.swift"
        cd "$scratch/consumer"
        cat > Package.swift <<'SWIFT'
// swift-tools-version: 6.0
import PackageDescription
let package = Package(
    name: "RustNostrQualification",
    platforms: [.macOS(.v15)],
    dependencies: [.package(path: "../nostr-sdk-swift")],
    targets: [.executableTarget(name: "Probe", dependencies: [.product(name: "NostrSDK", package: "nostr-sdk-swift")])]
)
SWIFT
        swift run "${pm[@]}" -c release -j 2 -Xswiftc -strict-concurrency=complete Probe "$scratch/spec/nip44.vectors.json"
        ;;
    relay)
        checkout nostrdevkit/nostr-sdk-swift "$scratch/nostr-sdk-swift" 66c4ba365b7251cb814b1b5e5c12c16091d1679e
        checkout yysskk/swift-nostr "$scratch/swift-nostr" b2583c0d103bcc5c0e0b789767fc921642b59606
        mkdir -p "$scratch/relay/Sources/RelayProbe"
        cp "$here/RelayPackage.swift" "$scratch/relay/Package.swift"
        cp "$here/RelayProbe.swift" "$scratch/relay/Sources/RelayProbe/main.swift"
        cd "$scratch/relay"
        swift build "${pm[@]}" -c release -j 2 -Xswiftc -strict-concurrency=complete
        # Watchdog only: a deadline kills the probe as a failure, not a successful end of backfill.
        bin=$(swift build "${pm[@]}" -c release --show-bin-path)
        perl -e 'alarm 45; exec @ARGV or die $!' "$bin/RelayProbe"
        ;;
esac
