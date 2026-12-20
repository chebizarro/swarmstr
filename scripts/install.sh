#!/usr/bin/env bash
# Install the latest (or a pinned) metiq release for this machine, verify it,
# and run first-run onboarding.
#
#   curl -fsSL https://raw.githubusercontent.com/chebizarro/swarmstr/master/scripts/install.sh | bash
#   bash install.sh --version v1.2.3 --prefix ~/.local --no-onboard
#
# Release contract (scripts/release/README.md): each release publishes
# metiq-<tag>-<os>-<arch>.tar.gz (flat archive with `metiq` and `metiqd`) and
# a SHA256SUMS file. Supported: linux/darwin × amd64/arm64. Windows uses
# scripts/install.ps1.
#
# Options (environment equivalents in parentheses):
#   --version TAG     release tag, e.g. v1.2.3 (METIQ_VERSION; default: latest)
#   --prefix DIR      install root; binaries go to DIR/bin (METIQ_PREFIX; default: ~/.local)
#   --base-url URL    directory holding the release assets, e.g. a Blossom/GRASP
#                     mirror; requires --version (METIQ_RELEASE_BASE_URL)
#   --repo OWNER/NAME GitHub repository (METIQ_GITHUB_REPO; default: chebizarro/swarmstr)
#   --no-onboard      skip `metiq onboard` (METIQ_NO_ONBOARD=1)
#   --no-service      onboard without offering the OS service (METIQ_NO_SERVICE=1)
#   --dry-run         print the plan; no network, writes or service changes (DRY_RUN=1)
set -euo pipefail

REPO="${METIQ_GITHUB_REPO:-chebizarro/swarmstr}"
VERSION="${METIQ_VERSION:-}"
PREFIX="${METIQ_PREFIX:-${PREFIX:-$HOME/.local}}"
BASE_URL="${METIQ_RELEASE_BASE_URL:-}"
NO_ONBOARD="${METIQ_NO_ONBOARD:-0}"
NO_SERVICE="${METIQ_NO_SERVICE:-0}"
DRY_RUN="${DRY_RUN:-0}"

say()  { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die()  { printf 'error: %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
Install the latest (or a pinned) metiq release, verify it, and run onboarding.

Usage: install.sh [--version vX.Y.Z] [--prefix DIR] [--base-url URL]
                  [--repo OWNER/NAME] [--no-onboard] [--no-service] [--dry-run]

  --version TAG     release tag (METIQ_VERSION; default: latest GitHub release)
  --prefix DIR      binaries go to DIR/bin (METIQ_PREFIX; default: ~/.local)
  --base-url URL    asset directory of a mirror, e.g. Blossom; needs --version
  --repo OWNER/NAME GitHub repository (METIQ_GITHUB_REPO)
  --no-onboard      skip `metiq onboard` (METIQ_NO_ONBOARD=1)
  --no-service      do not offer the OS service during onboarding (METIQ_NO_SERVICE=1)
  --dry-run         print the plan only (DRY_RUN=1)
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version|--tag) VERSION="${2:?--version needs a value}"; shift 2 ;;
    --version=*|--tag=*) VERSION="${1#*=}"; shift ;;
    --prefix) PREFIX="${2:?--prefix needs a value}"; shift 2 ;;
    --prefix=*) PREFIX="${1#*=}"; shift ;;
    --base-url) BASE_URL="${2:?--base-url needs a value}"; shift 2 ;;
    --base-url=*) BASE_URL="${1#*=}"; shift ;;
    --repo) REPO="${2:?--repo needs a value}"; shift 2 ;;
    --repo=*) REPO="${1#*=}"; shift ;;
    --no-onboard) NO_ONBOARD=1; shift ;;
    --no-service) NO_SERVICE=1; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown option: $1 (see --help)" ;;
  esac
done

# ---- helpers ----------------------------------------------------------------

detect_platform() {
  local os arch
  case "$(uname -s)" in
    Linux)  os=linux ;;
    Darwin) os=darwin ;;
    MINGW*|MSYS*|CYGWIN*) die "Windows: use scripts/install.ps1 from PowerShell" ;;
    *) die "unsupported operating system: $(uname -s)" ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64)  arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die "unsupported CPU architecture: $(uname -m)" ;;
  esac
  # An x86_64 shell under Rosetta still gets the native arm64 build.
  if [[ $os == darwin && $arch == amd64 && "$(sysctl -in sysctl.proc_translated 2>/dev/null || true)" == 1 ]]; then
    arch=arm64
  fi
  printf '%s-%s\n' "$os" "$arch"
}

need() { command -v "$1" >/dev/null 2>&1 || die "required tool not found: $1"; }

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  else
    die "need sha256sum or shasum to verify downloads"
  fi
}

# file:// is accepted so mirrors and CI fixtures can be local directories.
fetch() { curl --proto '=https,file' --tlsv1.2 -fsSL --retry 3 -o "$2" "$1"; }

resolve_latest() {
  local api="https://api.github.com/repos/$REPO/releases/latest" body tag
  body="$(curl --proto '=https' --tlsv1.2 -fsSL -H 'Accept: application/vnd.github+json' "$api")" \
    || die "could not query $api (no published release yet? pass --version)"
  tag="$(printf '%s\n' "$body" | sed -n 's/^[[:space:]]*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
  [[ -n $tag ]] || die "latest release of $REPO has no tag_name"
  printf '%s\n' "$tag"
}

# Reject anything but flat regular files before extracting.
check_archive() {
  local verbose names entry
  verbose="$(tar -tvzf "$1")" || die "archive is not a readable tar.gz"
  names="$(tar -tzf "$1")" || die "archive is not a readable tar.gz"
  [[ -n $names ]] || die "archive is empty"
  while IFS= read -r entry; do
    [[ -z $entry || ${entry:0:1} == - ]] || die "archive contains a non-regular entry: $entry"
  done <<< "$verbose"
  while IFS= read -r entry; do
    case "$entry" in
      ""|*/*|.*|*..*) die "archive contains an unsafe path: $entry" ;;
    esac
  done <<< "$names"
}

# ---- plan -------------------------------------------------------------------

PLATFORM="$(detect_platform)"
BIN_DIR="$PREFIX/bin"
if [[ -n $BASE_URL && -z $VERSION ]]; then
  die "--base-url requires --version (mirrors have no 'latest')"
fi

if [[ $DRY_RUN == 1 ]]; then
  say "dry run: no downloads, writes or service changes"
  echo "  platform:  $PLATFORM"
  echo "  release:   ${VERSION:-latest from github.com/$REPO}"
  echo "  source:    ${BASE_URL:-https://github.com/$REPO/releases/download/<tag>}"
  echo "  asset:     metiq-${VERSION:-<tag>}-$PLATFORM.tar.gz (+ SHA256SUMS)"
  echo "  install:   $BIN_DIR/metiq, $BIN_DIR/metiqd"
  if [[ $NO_ONBOARD == 1 ]]; then echo "  onboard:   skipped"; else echo "  onboard:   metiq onboard (interactive terminal only)"; fi
  exit 0
fi

need curl
need tar
[[ -n $VERSION ]] || { say "Resolving latest release of $REPO"; VERSION="$(resolve_latest)"; }
[[ $VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "release tag must look like vX.Y.Z, got: $VERSION"
[[ -n $BASE_URL ]] || BASE_URL="https://github.com/$REPO/releases/download/$VERSION"
BASE_URL="${BASE_URL%/}"
ASSET="metiq-$VERSION-$PLATFORM.tar.gz"

# ---- download and verify ----------------------------------------------------

WORK="$(mktemp -d "${TMPDIR:-/tmp}/metiq-install.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

say "Downloading $ASSET"
fetch "$BASE_URL/$ASSET" "$WORK/$ASSET" || die "download failed: $BASE_URL/$ASSET"
fetch "$BASE_URL/SHA256SUMS" "$WORK/SHA256SUMS" || die "download failed: $BASE_URL/SHA256SUMS"

expected="$(awk -v n="$ASSET" '$2 == n || $2 == "*" n { print $1; exit }' "$WORK/SHA256SUMS")"
[[ $expected =~ ^[0-9a-f]{64}$ ]] || die "SHA256SUMS has no entry for $ASSET"
actual="$(sha256_of "$WORK/$ASSET")"
[[ $actual == "$expected" ]] || die "checksum mismatch for $ASSET (expected $expected, got $actual)"
say "Checksum verified"

check_archive "$WORK/$ASSET"
mkdir "$WORK/x"
tar -xzf "$WORK/$ASSET" -C "$WORK/x"
for bin in metiq metiqd; do
  [[ -f "$WORK/x/$bin" ]] || die "archive is missing $bin"
  chmod 0755 "$WORK/x/$bin"
done
"$WORK/x/metiq" version >/dev/null 2>&1 || die "downloaded metiq does not run on this machine"

# ---- install ----------------------------------------------------------------

mkdir -p "$BIN_DIR"
[[ -w $BIN_DIR ]] || die "$BIN_DIR is not writable; choose another --prefix (this installer never uses sudo)"
for bin in metiq metiqd; do
  # Same-directory rename keeps each switch atomic for running shells/services.
  cp "$WORK/x/$bin" "$BIN_DIR/.$bin.new"
  mv -f "$BIN_DIR/.$bin.new" "$BIN_DIR/$bin"
done
say "Installed metiq $VERSION to $BIN_DIR"

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) warn "$BIN_DIR is not on PATH; add: export PATH=\"$BIN_DIR:\$PATH\"" ;;
esac
# An older install elsewhere (e.g. /usr/local/bin from the legacy installer)
# would shadow this one or keep serving an existing service.
for bin in metiq metiqd; do
  found="$(command -v "$bin" 2>/dev/null || true)"
  if [[ -n $found && $found != "$BIN_DIR/$bin" ]]; then
    warn "another $bin is first on PATH: $found (remove it or reinstall with --prefix $(dirname "$(dirname "$found")"))"
  fi
done

METIQ="$BIN_DIR/metiq"

# An upgrade restarts an existing service and leaves configuration alone.
service_state="$("$METIQ" daemon --service --json status 2>/dev/null \
  | sed -n 's/.*"state":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1 || true)"
if [[ -n $service_state && $service_state != not-installed ]]; then
  say "Restarting the existing metiqd service"
  "$METIQ" daemon --service restart || warn "service restart failed; run: metiq daemon --service restart"
  exit 0
fi

# ---- onboarding -------------------------------------------------------------

if [[ $NO_ONBOARD == 1 ]]; then
  say "Skipping onboarding. Run it later with: $METIQ onboard"
  exit 0
fi
onboard_args=(onboard --metiqd "$BIN_DIR/metiqd")
if [[ $NO_SERVICE == 1 ]]; then onboard_args+=(--no-service); fi
# `curl | bash` consumes stdin, so prompts read from the controlling terminal.
if ! { : </dev/tty; } 2>/dev/null; then
  say "No interactive terminal; run onboarding later with: $METIQ onboard"
  exit 0
fi
say "Starting onboarding"
rm -rf "$WORK"
trap - EXIT
exec "$METIQ" "${onboard_args[@]}" </dev/tty
