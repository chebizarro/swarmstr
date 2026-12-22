#!/usr/bin/env bash
# End-to-end test of scripts/install.sh against a local release fixture that
# follows the 8.2 asset contract (metiq-<tag>-<os>-<arch>.tar.gz + SHA256SUMS).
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

sum() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

echo "==> Build fixture release $TAG ($os-$arch)"
mkdir -p "$WORK/stage" "$WORK/release" "$WORK/bad" "$WORK/home" "$WORK/bin"
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${TAG#v}" -o "$WORK/stage/metiq" ./cmd/metiq)
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o "$WORK/stage/metiqd" ./cmd/metiqd)
python3 -B "$ROOT/scripts/release/metadata.py" archive "$WORK/stage" "$WORK/release/$ASSET" 0
cp "$WORK/release/$ASSET" "$WORK/release/$STABLE_ASSET"
for asset in "$ASSET" "$STABLE_ASSET"; do
  printf '%s  %s\n' "$(sum "$WORK/release/$asset")" "$asset"
done > "$WORK/release/SHA256SUMS"

# setsid detaches the controlling terminal so /dev/tty is unavailable, as in CI
# or provisioning; perl provides setsid on both linux and macOS.
run_install() {
  env -i PATH="/usr/bin:/bin:/usr/sbin:/sbin" HOME="$WORK/home" TMPDIR="$WORK" \
    perl -MPOSIX -e 'POSIX::setsid(); exec @ARGV or die' \
    bash "$ROOT/scripts/install.sh" --version "$TAG" --prefix "$WORK/prefix" "$@" </dev/null
}

echo "==> Stable release preference and prerelease-only fallback"
# Fake only the GitHub API and map asset URLs to local files using real curl.
cat > "$WORK/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -eu
case ${*: -1} in
  */releases/latest)
    case $RELEASE_MODE in
      stable) printf '{"tag_name":"v0.0.1"}\n200' ;;
      alpha) printf '{"message":"Not Found"}\n404' ;;
      forbidden) printf '{"message":"Forbidden"}\n403' ;;
    esac ;;
  */releases\?per_page=100\&page=1)
    [[ $RELEASE_MODE == alpha ]] || exit 2
    cat <<'JSON'
[{"tag_name":"v0.0.2-alpha.1","draft":true,"prerelease":true,"published_at":"2026-12-04T00:00:00Z"},
 {"tag_name":"v0.0.1-alpha.1","draft":false,"prerelease":true,"published_at":"2026-12-01T00:00:00Z"},
 {"tag_name":"v0.0.1-alpha.2","draft":false,"prerelease":true,"published_at":"2026-12-02T00:00:00Z"}]
200
JSON
    ;;
  */releases/download/v0.0.1/*|*/releases/download/v0.0.1-alpha.2/*)
    url=${!#}
    case $RELEASE_MODE:$url in
      stable:*/download/v0.0.1/*|alpha:*/download/v0.0.1-alpha.2/*) ;;
      *) exit 2 ;;
    esac
    "$REAL_CURL" "${@:1:$#-1}" "$FIXTURE/${url##*/}" ;;
  *) exit 2 ;;
esac
EOF
chmod +x "$WORK/bin/curl"
run_lookup() {
  env -i PATH="$WORK/bin:$PATH" HOME="$WORK/home" TMPDIR="$WORK" \
    REAL_CURL="$(command -v curl)" FIXTURE="file://$WORK/release" RELEASE_MODE="$1" \
    bash "$ROOT/scripts/install.sh" --prefix "$WORK/$1" --no-desktop --no-onboard
}
run_lookup stable
run_lookup alpha
if out="$(run_lookup forbidden 2>&1)"; then echo 'accepted HTTP 403' >&2; exit 1; fi
grep -q 'HTTP 403' <<< "$out"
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

echo "==> Tampered checksum is rejected"
cp "$WORK/release/$ASSET" "$WORK/bad/$ASSET"
printf '%064d  %s\n' 0 "$ASSET" > "$WORK/bad/SHA256SUMS"
if out="$(run_install --base-url "file://$WORK/bad" --no-onboard 2>&1)"; then echo "tampered install succeeded" >&2; exit 1; fi
grep -q "checksum mismatch" <<< "$out"

echo "==> Archive with a path entry is rejected"
mkdir -p "$WORK/evil/sub" && cp "$WORK/stage/metiq" "$WORK/evil/sub/metiq"
tar -czf "$WORK/bad/$ASSET" -C "$WORK/evil" sub/metiq
printf '%s  %s\n' "$(sum "$WORK/bad/$ASSET")" "$ASSET" > "$WORK/bad/SHA256SUMS"
if out="$(run_install --base-url "file://$WORK/bad" --no-onboard 2>&1)"; then echo "unsafe archive installed" >&2; exit 1; fi
grep -qE "unsafe path|non-regular entry" <<< "$out"

echo "==> --base-url without --version is rejected"
if env -i PATH="/usr/bin:/bin" HOME="$WORK/home" bash "$ROOT/scripts/install.sh" --base-url "file://$WORK/release" >/dev/null 2>&1; then
  echo "accepted mirror without version" >&2; exit 1
fi

echo "OK"
