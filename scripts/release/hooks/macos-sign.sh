#!/usr/bin/env bash
set -euo pipefail
umask 077
bin=$1 app=$2
dir=$(mktemp -d)
keychain="$dir/signing.keychain-db"
cleanup() {
  if [[ -f $keychain ]]; then security delete-keychain "$keychain"; fi
  rm -rf -- "$dir"
}
trap cleanup EXIT
python3 "$(dirname "$0")/credentials.py" METIQ_MAC_SIGN_CREDENTIALS "$dir"
password=$(openssl rand -hex 32)
security create-keychain -p "$password" "$keychain"
security unlock-keychain -p "$password" "$keychain"
security import "$dir/certificate.p12" -k "$keychain" -P "$(cat "$dir/password")" -T /usr/bin/codesign
security set-key-partition-list -S apple-tool:,apple: -s -k "$password" "$keychain" >/dev/null
identities=$(security find-identity -v -p codesigning "$keychain")
identity=$(awk '/"Developer ID Application:/ { print $2 }' <<< "$identities")
[[ $identity =~ ^[A-Fa-f0-9]{40}$ ]] || { echo 'Expected exactly one Developer ID Application identity' >&2; exit 1; }
sign() {
  local target=$1
  shift
  codesign --force --timestamp --options runtime --keychain "$keychain" --sign "$identity" "$@" "$target"
  codesign --verify --strict "$target"
}
read -r team prefix <<< "$(python3 - "$app/Contents/Resources/release-identity.json" <<'PY'
import json, re, sys
with open(sys.argv[1]) as source:
    identity = json.load(source)
team, prefix = identity['macos_team_id'], identity['macos_helper_identifier_prefix']
if not re.fullmatch(r'[A-Z0-9]{10}', team) or not re.fullmatch(r'[a-zA-Z0-9.-]+', prefix):
    sys.exit('Missing or invalid pinned macOS helper signing identity')
print(team, prefix)
PY
)"
for name in metiq metiqd; do
  identifier="$prefix.$name"
  sign "$bin/$name" --identifier "$identifier"
  codesign --verify --strict --all-architectures \
    -R="identifier \"$identifier\" and anchor apple generic and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = \"$team\"" "$bin/$name"
  cp -- "$bin/$name" "$app/Contents/Helpers/$name"
done
sign "$app/Contents/Frameworks/libmetiq-wake.dylib"
sign "$app/Contents/Frameworks/SQLCipher.framework"
sparkle="$app/Contents/Frameworks/Sparkle.framework"
for service in "$sparkle/Versions/B/XPCServices/"*.xpc; do
  [[ -e $service ]] || continue
  sign "$service" --preserve-metadata=entitlements
done
sign "$sparkle/Versions/B/Autoupdate"
sign "$sparkle/Versions/B/Updater.app"
sign "$sparkle"
# Keep Talk and on-device wake-word microphone access under Hardened Runtime.
plutil -create xml1 "$dir/entitlements.plist"
/usr/libexec/PlistBuddy -c 'Add :com.apple.security.device.audio-input bool true' "$dir/entitlements.plist"
sign "$app" --entitlements "$dir/entitlements.plist"
codesign --verify --strict --deep "$app"
