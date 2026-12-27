#!/usr/bin/env bash
# Local unsigned entry point; CI may set RELEASE_TARGET and RELEASE_LINUX_FORMAT.
set -euo pipefail
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
root=$(git -C "$here" rev-parse --show-toplevel)
cd -- "$root"
if [[ $# != 1 ]]; then
  echo 'usage: bash scripts/release/assemble.sh <checked-out-vMAJOR.MINOR.PATCH|--dry-run>' >&2
  exit 2
fi
ref=$1
identity=$(python3 -B "$here/metadata.py" identity -- "$ref")
read -r tag number commit SOURCE_DATE_EPOCH <<< "$identity"
if [[ $ref != --dry-run* ]]; then
  if [[ ${RELEASE_UNSIGNED_PRERELEASE:-} == 1 ]]; then
    # The release producer's unsigned-linux lane: prerelease tags only. The
    # binaries carry no production trust roots, so `metiq update` and the
    # pinned installers refuse them; only the Linux packages are published.
    [[ $tag == *-* ]] || { echo 'unsigned builds are only allowed for prerelease tags' >&2; exit 2; }
    echo "$tag: unsigned prerelease build; production trust pins not required"
  else
    go run ./cmd/release-trust check-pins
  fi
fi
export SOURCE_DATE_EPOCH TZ=UTC LC_ALL=C
umask 022
host_os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in x86_64) host_arch=amd64;; aarch64|arm64) host_arch=arm64;; *) exit 2;; esac
target=${RELEASE_TARGET:-$host_os-$host_arch}
case $target in linux-amd64|linux-arm64|darwin-amd64|darwin-arm64|windows-amd64|windows-arm64) ;; *) exit 2;; esac
os=${target%-*} arch=${target#*-}
format=${RELEASE_LINUX_FORMAT:-}
if [[ $os == linux && -z $format ]]; then
  if command -v dpkg-deb >/dev/null; then format=deb; else format=rpm; fi
fi
case $os:$format in linux:deb|linux:rpm|linux:none|darwin:|windows:) ;; *) exit 2;; esac
if [[ $target != "$host_os-$host_arch" && ( ( $os == darwin && $host_os != darwin ) || ( $os == linux && $format != none ) ) ]]; then
  echo 'Desktop packaging requires a matching host OS (and architecture on Linux)' >&2; exit 2
fi
run=${RELEASE_RUN:-$tag-$target}
[[ $run =~ ^[a-zA-Z0-9][a-zA-Z0-9.-]*$ ]] || exit 2
out="$root/dist/release/$run"
for dir in "$root/dist" "$root/dist/release"; do
  [[ ! -L $dir ]] || { echo "Refusing symlink: $dir" >&2; exit 1; }
  mkdir -p -- "$dir"
done
mkdir -- "$out" # Do not overwrite a previous release.
mkdir -- "$out/assets" "$out/stage" "$out/stage/bin"

export GOENV=off GOWORK=off GOFLAGS='' GOEXPERIMENT='' GOAMD64=v1 GOARM64=v8.0
GOTOOLCHAIN="go$(awk '$1 == "go" { print $2; exit }' "$root/go.mod")"
export GOTOOLCHAIN
export CGO_ENABLED=0 GOOS=$os GOARCH=$arch
flags="-s -w -X main.version=$tag -X main.commit=$commit"
ext=; [[ $os != windows ]] || ext=.exe
if [[ -n ${RELEASE_PREBUILT_BIN_DIR:-} ]]; then
  [[ $os == darwin && ${RELEASE_REPRO_CHECK:-0} != 1 ]]
  for bin in metiq metiqd; do
    install -m755 "$RELEASE_PREBUILT_BIN_DIR/$bin-$tag-$target" "$out/stage/bin/$bin"
  done
else
  for bin in metiq metiqd; do
    go build -mod=readonly -trimpath -buildvcs=false -ldflags="$flags" -o "$out/stage/bin/$bin$ext" "./cmd/$bin"
  done
fi
if [[ ${RELEASE_REPRO_CHECK:-0} == 1 ]]; then
  mkdir -- "$out/rebuild"
  for bin in metiq metiqd; do
    go build -a -mod=readonly -trimpath -buildvcs=false -ldflags="$flags" -o "$out/rebuild/$bin$ext" "./cmd/$bin"
    cmp "$out/stage/bin/$bin$ext" "$out/rebuild/$bin$ext"
  done
  suffix=tar.gz; [[ $os != windows ]] || suffix=zip
  python3 -B "$here/metadata.py" archive "$out/stage/bin" "$out/rebuild/first.$suffix" "$SOURCE_DATE_EPOCH"
  mkdir -- "$out/rebuild/binaries"
  mv -- "$out/rebuild/metiq$ext" "$out/rebuild/metiqd$ext" "$out/rebuild/binaries/"
  python3 -B "$here/metadata.py" archive "$out/rebuild/binaries" "$out/rebuild/second.$suffix" "$SOURCE_DATE_EPOCH"
  cmp "$out/rebuild/first.$suffix" "$out/rebuild/second.$suffix"
  rm -rf -- "$out/rebuild"
  echo 'Reproducibility check passed: rebuilt binaries and CLI archive are byte-identical'
fi
# Native tests below must use the host compiler and may need cgo (relay race tests).
unset GOOS GOARCH CGO_ENABLED
if [[ $os == darwin ]]; then
  mkdir -- "$out/stage/image"
  app="$out/stage/image/Metiq.app"
  METIQ_SWIFT_ARCH=$([[ $arch == amd64 ]] && echo x86_64 || echo arm64) \
    METIQ_SWIFT_CONFIGURATION=release METIQ_SWIFT_SCRATCH_PATH="$out/swift" METIQ_HELPER_DIR="$out/stage/bin" \
    bash "$root/apps/macos/build-app.sh" "$app"
  plutil -replace CFBundleShortVersionString -string "$number" "$app/Contents/Info.plist"
  plutil -replace CFBundleVersion -string "$number" "$app/Contents/Info.plist"
  plutil -insert MetiqReleaseTag -string "$tag" "$app/Contents/Info.plist"
  plutil -insert MetiqReleaseCommit -string "$commit" "$app/Contents/Info.plist"
  if [[ $ref != --dry-run* ]]; then
    python3 -B "$here/sparkle-plist.py" "$app/Contents/Info.plist" "$tag" "$arch"
  fi
fi
if [[ $os == linux && $format != none ]]; then
  bash "$here/linux-packages.sh" "$out" "${tag#v}" "$arch" "$format"
fi
# Local and build jobs never consume signing credentials, even if inherited.
bash "$here/finish.sh" "$ref" "$target" "$out/stage" "$out/assets"
python3 -B "$here/metadata.py" manifest -- "$ref" "$out/assets"
printf 'Unsigned artifacts: %s\n' "$out/assets"
