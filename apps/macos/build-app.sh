#!/usr/bin/env bash
set -euo pipefail
package="$(cd -- "$(dirname -- "$0")" && pwd -P)"
output="${1:-$package/.build/Metiq.app}"
case "$output" in
  /*/Metiq.app) ;;
  *) echo 'Output must be an absolute path ending in /Metiq.app' >&2; exit 2 ;;
esac
args=(--package-path "$package" --configuration "${METIQ_SWIFT_CONFIGURATION:-debug}" --build-system native)
if [[ -n ${METIQ_HELPER_DIR:-} ]]; then
  for helper in metiq metiqd; do
    [[ -f $METIQ_HELPER_DIR/$helper && -x $METIQ_HELPER_DIR/$helper && ! -L $METIQ_HELPER_DIR/$helper ]] || exit 2
  done
fi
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
ditto "$bin/Sparkle.framework" "$output/Contents/Frameworks/Sparkle.framework"
install_name_tool -change '@rpath/Sparkle.framework/Versions/B/Sparkle' \
  '@executable_path/../Frameworks/Sparkle.framework/Versions/B/Sparkle' "$output/Contents/MacOS/MetiqApp"
if [[ -n ${METIQ_HELPER_DIR:-} ]]; then
  mkdir -- "$output/Contents/Helpers"
  for helper in metiq metiqd; do
    install -m755 "$METIQ_HELPER_DIR/$helper" "$output/Contents/Helpers/$helper"
  done
fi
install_name_tool -change '@rpath/SQLCipher.framework/Versions/A/SQLCipher' \
  '@executable_path/../Frameworks/SQLCipher.framework/Versions/A/SQLCipher' "$output/Contents/MacOS/MetiqApp"
codesign --force --sign - "$output/Contents/MacOS/MetiqApp"
cp -- "$package/Info.plist" "$output/Contents/Info.plist"
cp -- "$package/ThirdPartyNotices.txt" "$output/Contents/Resources/ThirdPartyNotices.txt"
cp -- "${METIQ_SWIFT_SCRATCH_PATH:-$package/.build}/artifacts/sparkle/Sparkle/LICENSE" \
  "$output/Contents/Resources/Sparkle-LICENSE"
cp -- "$package/../../internal/releasetrust/release-identity.json" "$output/Contents/Resources/release-identity.json"
# Stage the native-only fallback and its notices together, outside app source.
wake_build=$(mktemp -d "$(dirname "$output")/wake-spotter-build.XXXXXX")
trap 'rm -rf -- "$wake_build"' EXIT
cmake -S "$package/../linux/subprojects/metiq-wake" -B "$wake_build" \
  -DCMAKE_BUILD_TYPE=Release -DCMAKE_OSX_DEPLOYMENT_TARGET=15.0 \
  -DCMAKE_OSX_ARCHITECTURES="${METIQ_SWIFT_ARCH:-$(uname -m)}"
cmake --build "$wake_build" --target wake-spotter-smoke --parallel 4
ctest --test-dir "$wake_build" --output-on-failure

cmake --install "$wake_build" --prefix "$output/Contents/Resources/WakeSpotter"
# Keep executable code inside the bundle's code directory for release signing.
mv "$output/Contents/Resources/WakeSpotter/libmetiq-wake.dylib" "$output/Contents/Frameworks/"
ln -s ../../Frameworks/libmetiq-wake.dylib "$output/Contents/Resources/WakeSpotter/libmetiq-wake.dylib"
codesign --force --sign - "$output/Contents/Frameworks/libmetiq-wake.dylib"
plutil -lint "$output/Contents/Info.plist"
printf '%s\n' "$output"
