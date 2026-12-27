#!/usr/bin/env bash
# End-to-end test of scripts/install.sh against a local release fixture that
# follows the 8.2 asset contract (metiq-<tag>-<os>-<arch>.tar.gz + signed manifest).
# No network: assets are served with file:// URLs. Runs on linux and darwin.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TAG=v0.0.1-alpha.2
WORK="$(mktemp -d "${TMPDIR:-/tmp}/metiq-install-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

case "$(uname -s)" in Linux) os=linux ;; Darwin) os=darwin ;; *) echo "unsupported host" >&2; exit 2 ;; esac
case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported arch" >&2; exit 2 ;; esac
ASSET="metiq-$TAG-$os-$arch.tar.gz"
STABLE_ASSET="metiq-v0.0.1-$os-$arch.tar.gz"

echo "==> Build fixture release $TAG ($os-$arch)"
mkdir -p "$WORK/stage" "$WORK/stable-release" "$WORK/release" "$WORK/bad" "$WORK/home" "$WORK/bin"
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${TAG#v}" -o "$WORK/stage/metiq" ./cmd/metiq)
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$TAG" -o "$WORK/stage/metiqd" ./cmd/metiqd)
python3 -B "$ROOT/scripts/release/metadata.py" archive "$WORK/stage" "$WORK/release/$ASSET" 0
cp "$WORK/release/$ASSET" "$WORK/stable-release/$STABLE_ASSET"
fixture() { python3 -B "$ROOT/scripts/release/fixture.py" "$WORK" "$@"; }
fixture "$TAG" "$WORK/release"
fixture v0.0.1 "$WORK/stable-release"
if bash "$ROOT/scripts/install.sh" --version "$TAG" --prefix "$WORK/unpinned" --base-url "file://$WORK/release"; then
  echo 'unrendered bootstrap installed' >&2; exit 1
fi
[[ ! -e $WORK/unpinned ]]

# setsid detaches the controlling terminal so /dev/tty is unavailable, as in CI
# or provisioning; perl provides setsid on both linux and macOS.
run_install() {
  env -i PATH="/usr/bin:/bin:/usr/sbin:/sbin" HOME="$WORK/home" TMPDIR="$WORK" \
    perl -MPOSIX -e 'POSIX::setsid(); exec @ARGV or die' \
    bash "$WORK/install.sh" --version "$TAG" --prefix "$WORK/prefix" "$@" </dev/null
}

echo "==> Stable release preference and prerelease-only fallback"
# Fake only GitHub's release pages and map asset URLs to local files using real curl.
cat > "$WORK/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -eu
web=https://github.com/chebizarro/swarmstr
# The resolver probes for published assets with a HEAD request.
if [[ " $* " == *' -fsI '* ]]; then
  [[ $RELEASE_MODE == alpha && ${!#} == */download/v0.0.1-alpha.2/manifest.json.sig ]] && exit 0
  exit 22
fi
case ${*: -1} in
  */releases/latest)
    case $RELEASE_MODE in
      stable) printf '%s' "$web/releases/tag/v0.0.1" ;;
      alpha) printf '%s' "$web/releases" ;;
      unreachable) exit 22 ;;
    esac ;;
  */releases.atom)
    [[ $RELEASE_MODE == alpha ]] || exit 2
    # Newest first; v0.0.2-alpha.1 is a bare tag with no release assets.
    for tag in v0.0.2-alpha.1 v0.0.1-alpha.2 v0.0.1-alpha.1; do
      printf '    <link rel="alternate" type="text/html" href="%s/releases/tag/%s"/>\n' "$web" "$tag"
    done ;;
  */releases/download/v0.0.1/*|*/releases/download/v0.0.1-alpha.2/*)
    url=${!#}
    case $RELEASE_MODE:$url in
      stable:*/download/v0.0.1/*|alpha:*/download/v0.0.1-alpha.2/*) ;;
      *) exit 2 ;;
    esac
    path=$FIXTURE
    if [[ $RELEASE_MODE == stable ]]; then path=$STABLE_FIXTURE; fi
    "$REAL_CURL" "${@:1:$#-1}" "$path/${url##*/}" ;;
  *) exit 22 ;;
esac
EOF
chmod +x "$WORK/bin/curl"
run_lookup() {
  env -i PATH="$WORK/bin:$PATH" HOME="$WORK/home" TMPDIR="$WORK" \
    REAL_CURL="$(command -v curl)" FIXTURE="file://$WORK/release" STABLE_FIXTURE="file://$WORK/stable-release" RELEASE_MODE="$1" \
    bash "$WORK/install.sh" --prefix "$WORK/$1" --no-desktop --no-onboard
}
run_lookup stable
run_lookup alpha
if out="$(run_lookup unreachable 2>&1)"; then echo 'resolved without GitHub' >&2; exit 1; fi
grep -q 'could not reach' <<< "$out"
for mode in stable alpha; do
  [[ -x "$WORK/$mode/bin/metiq" && -x "$WORK/$mode/bin/metiqd" ]]
done

echo "==> Install from fixture (no terminal → onboarding deferred)"
out="$(run_install --base-url "file://$WORK/release" 2>&1)"
echo "$out"
grep -q "Checksum verified" <<< "$out"
if [[ $os == linux ]]; then grep -q 'Skipping desktop: no graphical session' <<< "$out"; fi
grep -q "No interactive terminal" <<< "$out"
"$WORK/prefix/bin/metiq" version
"$WORK/prefix/bin/metiqd" --help >/dev/null 2>&1 || true
[[ -x "$WORK/prefix/bin/metiqd" ]]

echo "==> --no-onboard"
run_install --base-url "file://$WORK/release" --no-onboard 2>&1 | grep -q "Skipping onboarding"

echo "==> Silent downgrade is rejected"
# Use an installed version newer than the candidate, independent of the archive fixture.
mkdir -p "$WORK/newer/bin"
printf '#!/bin/sh\nprintf "metiqd v0.0.2 (fixture)\\n"\n' > "$WORK/newer/bin/metiqd"
chmod +x "$WORK/newer/bin/metiqd"
if out="$(run_install --base-url "file://$WORK/release" --prefix "$WORK/newer" --no-onboard 2>&1)"; then
  echo 'downgrade succeeded' >&2; exit 1
fi
grep -q 'would downgrade' <<< "$out"

echo "==> Tampered payload is rejected"
cp "$WORK/release/manifest.json"* "$WORK/bad"

cp "$WORK/release/$ASSET" "$WORK/bad/$ASSET"
printf X | dd of="$WORK/bad/$ASSET" bs=1 seek=7 conv=notrunc 2>/dev/null
if out="$(run_install --base-url "file://$WORK/bad" --no-onboard 2>&1)"; then echo "tampered install succeeded" >&2; exit 1; fi
grep -q "checksum mismatch" <<< "$out"

echo "==> Archive with a path entry is rejected"
mkdir -p "$WORK/evil/sub" && cp "$WORK/stage/metiq" "$WORK/evil/sub/metiq"
tar -czf "$WORK/bad/$ASSET" -C "$WORK/evil" sub/metiq
fixture "$TAG" "$WORK/bad"
if out="$(run_install --base-url "file://$WORK/bad" --no-onboard 2>&1)"; then echo "unsafe archive installed" >&2; exit 1; fi
grep -qE "unsafe path|non-regular entry" <<< "$out"

echo "==> --base-url without --version is rejected"
if env -i PATH="/usr/bin:/bin" HOME="$WORK/home" bash "$ROOT/scripts/install.sh" --base-url "file://$WORK/release" >/dev/null 2>&1; then
  echo "accepted mirror without version" >&2; exit 1
fi

echo "OK"
