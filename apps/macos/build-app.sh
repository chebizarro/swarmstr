#!/usr/bin/env bash
set -euo pipefail
package="$(cd -- "$(dirname -- "$0")" && pwd -P)"
output="${1:-$package/.build/Metiq.app}"
case "$output" in
  /*/Metiq.app) ;;
  *) echo 'Output must be an absolute path ending in /Metiq.app' >&2; exit 2 ;;
esac
args=(--package-path "$package" --configuration "${METIQ_SWIFT_CONFIGURATION:-debug}")
if [[ -n "${METIQ_SWIFT_ARCH:-}" ]]; then
  args+=(--arch "$METIQ_SWIFT_ARCH")
fi
if [[ -n "${METIQ_SWIFT_SCRATCH_PATH:-}" ]]; then
  args+=(--scratch-path "$METIQ_SWIFT_SCRATCH_PATH" --manifest-cache local
         --cache-path "$METIQ_SWIFT_SCRATCH_PATH/cache"
         --config-path "$METIQ_SWIFT_SCRATCH_PATH/config"
         --security-path "$METIQ_SWIFT_SCRATCH_PATH/security")
fi
if [[ ${METIQ_SWIFT_CONFIGURATION:-debug} == release ]]; then
  args+=(--only-use-versions-from-resolved-file --disable-keychain)
fi
if [[ ${METIQ_EXPERIMENTAL_RELAY_CHAT:-0} == 1 ]]; then
  args+=(-Xswiftc -DMETIQ_EXPERIMENTAL_RELAY_CHAT)
fi
swift build "${args[@]}" --product MetiqApp
bin="$(swift build "${args[@]}" --show-bin-path)"
mkdir -p -- "$(dirname -- "$output")"
# Refuse to overwrite an existing bundle or write through a bundle symlink.
mkdir -- "$output"
mkdir -p -- "$output/Contents/MacOS" "$output/Contents/Resources" "$output/Contents/Frameworks"
cp -- "$bin/MetiqApp" "$output/Contents/MacOS/MetiqApp"
ditto "$bin/SQLCipher.framework" "$output/Contents/Frameworks/SQLCipher.framework"
install_name_tool -change '@rpath/SQLCipher.framework/Versions/A/SQLCipher' \
  '@executable_path/../Frameworks/SQLCipher.framework/Versions/A/SQLCipher' "$output/Contents/MacOS/MetiqApp"
codesign --force --sign - "$output/Contents/MacOS/MetiqApp"
cp -- "$package/Info.plist" "$output/Contents/Info.plist"
cp -- "$package/ThirdPartyNotices.txt" "$output/Contents/Resources/ThirdPartyNotices.txt"
plutil -lint "$output/Contents/Info.plist"
printf '%s\n' "$output"
