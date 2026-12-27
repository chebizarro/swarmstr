#!/usr/bin/env bash
# Install the latest (or a pinned) metiq release for this machine, verify it,
# and run first-run onboarding. Linux desktops can use native packages.
#
#   curl -fsSL https://github.com/chebizarro/swarmstr/releases/latest/download/install.sh | bash
#   bash install.sh --version v1.2.3 --prefix ~/.local --no-onboard
#
# Release contract (scripts/release/README.md): each release publishes
# metiq-<tag>-<os>-<arch>.tar.gz (flat archive with `metiq` and `metiqd`) and
# a signed release manifest. Supported: linux/darwin × amd64/arm64. Windows uses
# scripts/install.ps1.
#
# See --help for options and environment equivalents.
set -euo pipefail

REPO="${METIQ_GITHUB_REPO:-chebizarro/swarmstr}" # Rendered release identity.
VERSION="${METIQ_VERSION:-}"
PREFIX="${METIQ_PREFIX:-${PREFIX:-$HOME/.local}}"
BASE_URL="${METIQ_RELEASE_BASE_URL:-}"
DESKTOP=auto
[[ ${METIQ_NO_DESKTOP:-0} != 1 ]] || DESKTOP=no
AUTOSTART=0
RECONCILE=0
NO_SERVICE="${METIQ_NO_SERVICE:-0}"
case "${INSTALL_SYSTEMD:-auto}" in
  yes) AUTOSTART=1 ;;
  no) NO_SERVICE=1 ;;
esac
NO_ONBOARD="${METIQ_NO_ONBOARD:-0}"
DRY_RUN="${DRY_RUN:-0}"

say()  { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die()  { printf 'error: %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
Install the latest (or a pinned) metiq release, verify it, and run onboarding.

Usage: install.sh [--version vX.Y.Z] [--prefix DIR] [--base-url URL]
                  [--repo OWNER/NAME] [--desktop|--no-desktop] [--no-onboard]
                  [--no-service] [--dry-run]

  --version TAG     release tag (METIQ_VERSION; default: latest stable or newest
                    prerelease on GitHub)
  --prefix DIR      CLI-only binaries go to DIR/bin (METIQ_PREFIX; default: ~/.local)
  --base-url URL    trusted asset mirror (METIQ_RELEASE_BASE_URL; needs --version)
  --repo OWNER/NAME GitHub repository (METIQ_GITHUB_REPO)
  --desktop         request native desktop delivery
  --no-desktop      install only the CLI and daemon (METIQ_NO_DESKTOP=1)
  --systemd         register/start the systemd user service after onboarding
  --no-systemd      same as --no-service
  --reconcile-legacy  authorize migration of a recognized stopped unit
  --no-onboard      skip `metiq onboard` (METIQ_NO_ONBOARD=1)
  --no-service      do not offer the OS service during onboarding (METIQ_NO_SERVICE=1)
  --dry-run         print the plan only (DRY_RUN=1)

Native Linux packages require an explicitly authorized system install.
The CLI installer never elevates. Only use a repository or mirror you trust.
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
    --desktop) DESKTOP=yes; shift ;;
    --no-desktop) DESKTOP=no; shift ;;
    --systemd|--install-systemd) AUTOSTART=1; shift ;;
    --no-systemd|--skip-systemd) NO_SERVICE=1; shift ;;
    --reconcile-legacy) RECONCILE=1; shift ;;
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

# BEGIN GENERATED UNIX TRUST
release_trust() { die "no pinned production RSA release keys; use the rendered installer"; }
# END GENERATED UNIX TRUST

fetch() { curl -q --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL -o "$2" "$1"; }

# Use github.com, not api.github.com: anonymous API calls share a 60/hour quota per IP.
resolve_latest() {
  local web="https://github.com/$REPO" location tag tags
  location=$(curl -q --proto '=https' --tlsv1.2 -fsS -o /dev/null -w '%{redirect_url}' "$web/releases/latest") \
    || die "could not reach $web/releases/latest; pass --version"
  if [[ $location == "$web/releases/tag/"* ]]; then
    printf '%s\n' "${location##*/}"
    return
  fi
  # No stable release. The feed lists newest first but also includes bare tags,
  # so take the first entry whose release has published assets.
  tags=$(curl -q --proto '=https' --tlsv1.2 -fsSL "$web/releases.atom" \
    | sed -n 's|.*href="[^"]*/releases/tag/\([^"]*\)".*|\1|p') \
    || die "could not read $web/releases.atom; pass --version"
  while read -r tag; do
    if [[ -n $tag ]] && curl -q --proto '=https' --tlsv1.2 -fsI -o /dev/null "$web/releases/download/$tag/manifest.json.sig"; then
      printf '%s\n' "$tag"
      return
    fi
  done <<< "$tags"
  die "no published release of $REPO found; pass --version"
}

fetch_verified() {
  local asset=$1 component=$2
  release_trust entry "$WORK" "$VERSION" "" "$asset" "${PLATFORM%-*}" "${PLATFORM#*-}" "$component" || return 1
  say "Downloading $asset"
  fetch "$BASE_URL/$asset" "$WORK/$asset" || die "download failed: $BASE_URL/$asset"
  release_trust asset "$WORK" "$VERSION" "" "$asset" "${PLATFORM%-*}" "${PLATFORM#*-}" "$component" || return 1
  say "Checksum verified: $asset"
}

check_installed_version() {
  local bin=$1 version
  if [[ ! -e $bin && ! -L $bin ]]; then return; fi
  version=$("$bin" --version) || die "cannot determine installed version: $bin"
  [[ $version =~ ^metiqd[[:space:]]v?([^[:space:]]+) ]] || die "cannot determine installed version: $bin"
  release_trust manifest "$WORK" "$VERSION" "v${BASH_REMATCH[1]}"
}

install_desktop() {
  case "$PLATFORM" in
    darwin-*)
      local asset="Metiq-$VERSION-$PLATFORM.dmg" mount="$WORK/mount" app="$HOME/Applications/Metiq.app"
      fetch_verified "$asset" desktop || die "desktop verification failed"
      [[ ! -e $app && ! -L $app ]] || { warn "Use the app updater for $app"; return; }
      /usr/bin/hdiutil attach -readonly -nobrowse -mountpoint "$mount" "$WORK/$asset" || die "cannot mount verified DMG"
      MOUNTED="$mount"
      mkdir -p "$HOME/Applications"
      local stage
      stage="$(mktemp -d "$HOME/Applications/.metiq-desktop.XXXXXX")"
      APP_STAGE="$stage"
      /usr/bin/ditto "$mount/Metiq.app" "$stage/Metiq.app"
      /usr/bin/codesign --verify --deep --strict "$stage/Metiq.app"
      mv -n "$stage/Metiq.app" "$app"
      say "Desktop application: $app"
      ;;
    linux-*)
      local arch="${PLATFORM#*-}" version="${VERSION#v}" suffix manager cli app
      if command -v apt-get >/dev/null; then
        manager=apt-get; suffix="_${version}_${arch}.deb"
      elif command -v dnf >/dev/null; then
        manager=dnf
        case $arch in amd64) arch=x86_64 ;; arm64) arch=aarch64 ;; esac
        suffix="-$version-1.$arch.rpm"
      else
        warn 'No compatible native package manager; continuing with CLI only'
        return
      fi
      cli="metiq$suffix"; app="metiq-desktop$suffix"
      fetch_verified "$cli" cli-daemon || die "CLI package verification failed"
      fetch_verified "$app" desktop || die "desktop package verification failed"
      check_installed_version /usr/bin/metiqd
      if [[ $EUID != 0 ]]; then
        warn 'Native desktop installation requires a separately authorized system package transaction; continuing with per-user CLI only'
        return
      fi
      if "$manager" install "$WORK/$cli" "$WORK/$app"; then
        /usr/bin/metiq version
        say 'Installed matching desktop and CLI system packages; update them through the package manager.'
        exit 0
      fi
      warn "Native package installation failed; continuing with the per-user CLI"
      ;;
  esac
}

# The extracted executable becomes the transaction engine. Check exact flat
# regular-file contents before even running it.
extract_bootstrap() {
  python3 - "$1" "$2" <<'PYBOOT'
import shutil, sys, tarfile
with tarfile.open(sys.argv[1], 'r:gz') as archive:
    entries = archive.getmembers()
    if sorted(e.name for e in entries) != ['metiq', 'metiqd'] or any(
        not e.isfile() or not 0 < e.size <= 512 << 20 for e in entries
    ):
        sys.exit('unsafe path, type, size, or incomplete CLI archive')
    with open(sys.argv[2], 'xb') as out:
        shutil.copyfileobj(archive.extractfile('metiq'), out)
PYBOOT
  chmod 0700 "$2"
}

# ---- plan -------------------------------------------------------------------

PLATFORM="$(detect_platform)"
BIN_DIR="$PREFIX/bin"
if [[ -n $BASE_URL && -z $VERSION ]]; then
  die "--base-url requires --version (mirrors have no 'latest')"
fi

if [[ $DRY_RUN != 1 ]]; then
  release_trust check
  need openssl
  need python3
  [[ $REPO =~ ^[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$ ]] || die "invalid GitHub repository"
fi

if [[ $DRY_RUN != 1 && -z $VERSION ]]; then
  need curl
  say "Resolving latest release of $REPO"
  VERSION="$(resolve_latest)"
fi
tag_pattern='^v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)(-(alpha|beta|rc)\.(0|[1-9][0-9]*))?$'
[[ -z $VERSION && $DRY_RUN == 1 || $VERSION =~ $tag_pattern ]] ||
  die "expected vX.Y.Z, optionally with -alpha.N, -beta.N, or -rc.N; got: $VERSION"
if [[ $DRY_RUN == 1 ]]; then
  say "dry run: no downloads, writes or service changes"
  printf '  platform: %s\n  release: %s\n  prefix: %s\n  desktop: %s\n' "$PLATFORM" "${VERSION:-latest}" "$PREFIX" "$DESKTOP"
  exit 0
fi

need curl
[[ -n $BASE_URL ]] || BASE_URL="https://github.com/$REPO/releases/download/$VERSION"
BASE_URL="${BASE_URL%/}"
[[ $BASE_URL == https://* ]] || die 'release assets require HTTPS'
ASSET="metiq-$VERSION-$PLATFORM.tar.gz"

umask 077
WORK="$(mktemp -d "${TMPDIR:-/tmp}/metiq-install.XXXXXX")"
MOUNTED=
APP_STAGE=
cleanup() {
  if [[ -n $MOUNTED ]]; then /usr/bin/hdiutil detach "$MOUNTED" || return; fi
  if [[ -n $APP_STAGE ]]; then rm -rf "$APP_STAGE"; fi
  rm -rf "$WORK"
}
trap cleanup EXIT
WORK=$(cd -- "$WORK" && pwd -P)
for metadata in manifest.json manifest.json.sig; do
  fetch "$BASE_URL/$metadata" "$WORK/$metadata" || die "download failed: $BASE_URL/$metadata"
done
release_trust manifest "$WORK" "$VERSION" ""

if [[ $DESKTOP == auto && ( -n ${WAYLAND_DISPLAY:-} || -n ${DISPLAY:-} || $PLATFORM == darwin-* ) ]]; then
  if { : </dev/tty; } 2>/dev/null; then
    printf 'Install the Metiq desktop app too? [y/N] ' >/dev/tty
    read -r reply </dev/tty || reply=
    [[ $reply != [Yy] ]] || DESKTOP=yes
  fi
fi

# Preserve the preexisting downgrade check for legacy paths. The Go
# transaction independently refuses to overwrite unmanaged launchers.
check_installed_version "$BIN_DIR/metiqd"
fetch_verified "$ASSET" cli-daemon || die "CLI package verification failed"
extract_bootstrap "$WORK/$ASSET" "$WORK/metiq"
if [[ $DESKTOP == yes ]]; then install_desktop; fi
args=(install-release --verified-dir "$WORK" --prefix "$PREFIX" --tag "$VERSION")
if [[ $NO_ONBOARD == 1 || $DESKTOP == yes ]]; then args+=(--no-onboard); fi
if [[ $NO_SERVICE == 1 ]]; then args+=(--no-service); fi
if [[ $AUTOSTART == 1 ]]; then args+=(--autostart); fi
if [[ $RECONCILE == 1 ]]; then args+=(--reconcile-legacy); fi
if { : </dev/tty; } 2>/dev/null; then
  "$WORK/metiq" "${args[@]}" </dev/tty
else
  "$WORK/metiq" "${args[@]}" </dev/null
fi
