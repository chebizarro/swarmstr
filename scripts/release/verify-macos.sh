#!/usr/bin/env bash
# Mount only an image just built by this producer. Do not launch the GUI or daemon.
set -euo pipefail
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
ref=$1 arch=$2 out=$3
identity=$(python3 -B "$here/metadata.py" identity -- "$ref")
read -r tag number commit _ <<< "$identity"
case $arch in amd64) slice=x86_64;; arm64) slice=arm64;; *) exit 2;; esac
scratch=$(mktemp -d "$out/verify.XXXXXXXX")
mount="$scratch/mount"
attached=0
cleanup() {
  if [[ $attached == 1 ]]; then
    hdiutil detach -quiet "$mount" || { echo "Mount remains at $mount" >&2; return 1; }
  fi
  rm -rf -- "$scratch"
}
trap cleanup EXIT
mkdir -- "$mount" "$scratch/bundle" "$scratch/home"
export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/home" NO_COLOR=1 TERM=dumb
assets="$out/assets"
hdiutil attach -quiet -readonly -nobrowse -mountpoint "$mount" "$assets/Metiq-$tag-darwin-$arch.dmg"
attached=1
tar -xzf "$assets/metiq-$tag-darwin-$arch.tar.gz" -C "$scratch/bundle"
contents="$mount/Metiq.app/Contents"
plist="$contents/Info.plist"
for pair in "CFBundleShortVersionString:$number" "CFBundleVersion:$number" \
            "MetiqReleaseTag:$tag" "MetiqReleaseCommit:$commit"; do
  test "$(plutil -extract "${pair%%:*}" raw -o - "$plist")" = "${pair#*:}"
done
lipo "$contents/MacOS/MetiqApp" -verify_arch "$slice"
test -f "$contents/Resources/Sparkle-LICENSE"
lipo "$contents/Frameworks/Sparkle.framework/Versions/B/Sparkle" -verify_arch "$slice"
otool -L "$contents/MacOS/MetiqApp" | grep -F '@executable_path/../Frameworks/Sparkle.framework/Versions/B/Sparkle'
for bin in metiq metiqd; do
  test -x "$contents/Helpers/$bin"
  lipo "$contents/Helpers/$bin" -verify_arch "$slice"
  cmp "$scratch/bundle/$bin" "$contents/Helpers/$bin"
done
if [[ $(uname -m) == "$slice" ]]; then
  [[ $("$contents/Helpers/metiq" --no-color version) == "metiq version $tag" ]]
  [[ $("$contents/Helpers/metiqd" --version) == "metiqd $tag ($commit)" ]]
else
  echo "Skipping execution of foreign $slice helpers; slices and archive contents checked"
fi
echo 'macOS artifact verification passed: disk image, bundle stamps, architecture and matching helpers'
