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
NO_DESKTOP="${METIQ_NO_DESKTOP:-0}"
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
                  [--repo OWNER/NAME] [--no-desktop] [--no-onboard]
                  [--no-service] [--dry-run]

  --version TAG     release tag (METIQ_VERSION; default: latest stable or newest
                    prerelease on GitHub)
  --prefix DIR      CLI-only binaries go to DIR/bin (METIQ_PREFIX; default: ~/.local)
  --base-url URL    trusted asset mirror (METIQ_RELEASE_BASE_URL; needs --version)
  --repo OWNER/NAME GitHub repository (METIQ_GITHUB_REPO)
  --no-desktop      skip the Linux desktop package transaction (METIQ_NO_DESKTOP=1)
  --no-onboard      skip `metiq onboard` (METIQ_NO_ONBOARD=1)
  --no-service      do not offer the OS service during onboarding (METIQ_NO_SERVICE=1)
  --dry-run         print the plan only (DRY_RUN=1)

On a graphical Linux session, supported systems use sudo apt-get or dnf to
install verified packages. Only use a repository or mirror you trust.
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
    --no-desktop) NO_DESKTOP=1; shift ;;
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

# file:// is accepted so mirrors and CI fixtures can be local directories.
fetch() { curl -q --proto '=https,file' --proto-redir '=https' --tlsv1.2 -fsSL --retry 3 -o "$2" "$1"; }

# Use github.com, not api.github.com: anonymous API calls share a 60/hour quota per IP.
resolve_latest() {
  local web="https://github.com/$REPO" location tag tags
  location=$(curl -q --proto '=https' --tlsv1.2 -fsS --retry 3 -o /dev/null -w '%{redirect_url}' "$web/releases/latest") \
    || die "could not reach $web/releases/latest; pass --version"
  if [[ $location == "$web/releases/tag/"* ]]; then
    printf '%s\n' "${location##*/}"
    return
  fi
  # No stable release. The feed lists newest first but also includes bare tags,
  # so take the first entry whose release has published assets.
  tags=$(curl -q --proto '=https' --tlsv1.2 -fsSL --retry 3 "$web/releases.atom" \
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

plan_desktop() {
  local distro version=${VERSION#v} arch=${PLATFORM#*-} rpm_arch
  if [[ $NO_DESKTOP == 1 ]]; then DESKTOP_SKIP='disabled'; return; fi
  if [[ $PLATFORM != linux-* ]]; then DESKTOP_SKIP='Linux only'; return; fi
  if [[ -z ${WAYLAND_DISPLAY:-} && ${DISPLAY:-} != :* && ${DISPLAY:-} != unix:* ]]; then
    DESKTOP_SKIP='no graphical session'; return
  fi
  distro=$(if [[ -r /etc/os-release ]]; then . /etc/os-release; printf '%s %s' "${ID:-}" "${ID_LIKE:-}"; fi)
  case " $distro " in
    *' debian '*|*' ubuntu '*) PACKAGE_MANAGER=apt-get ;;
    *' fedora '*) PACKAGE_MANAGER=dnf ;;
    *) DESKTOP_SKIP='unsupported distribution'; return ;;
  esac
  if ! command -v "$PACKAGE_MANAGER" >/dev/null; then DESKTOP_SKIP="$PACKAGE_MANAGER not found"; return; fi
  if ! command -v sudo >/dev/null; then DESKTOP_SKIP='sudo not found'; return; fi

  # Package filenames use the tag version; only package metadata uses ~ for prereleases.
  version=${version:-<version>}
  if [[ $PACKAGE_MANAGER == apt-get ]]; then
    PACKAGE_SUFFIX="_${version}_${arch}.deb"
  else
    case $arch in amd64) rpm_arch=x86_64 ;; arm64) rpm_arch=aarch64 ;; esac
    PACKAGE_SUFFIX="-$version-1.$rpm_arch.rpm"
  fi
}

install_desktop() {
  local cli="metiq$PACKAGE_SUFFIX" desktop="metiq-desktop$PACKAGE_SUFFIX"
  fetch_verified "$cli" cli-daemon || die "CLI package verification failed"
  fetch_verified "$desktop" desktop || die "desktop package verification failed"
  say "Installing desktop and its matching CLI packages via sudo $PACKAGE_MANAGER"
  if ! sudo "$PACKAGE_MANAGER" install -y "$WORK/$cli" "$WORK/$desktop"; then
    warn "Desktop package installation failed (check sudo and GTK/libadwaita requirements); continuing with CLI only"
    return 1
  fi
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
DESKTOP_SKIP=
plan_desktop

if [[ $DRY_RUN == 1 ]]; then
  say "dry run: no downloads, writes or service changes"
  echo "  platform:  $PLATFORM"
  echo "  release:   ${VERSION:-latest stable or newest prerelease from github.com/$REPO}"
  echo "  source:    ${BASE_URL:-https://github.com/$REPO/releases/download/<tag>}"
  if [[ -n $DESKTOP_SKIP ]]; then
    echo "  desktop:   skipped ($DESKTOP_SKIP)"
  else
    echo "  desktop:   verify metiq$PACKAGE_SUFFIX and metiq-desktop$PACKAGE_SUFFIX against the signed manifest"
    echo "             sudo $PACKAGE_MANAGER install -y both packages (CLI in /usr/bin)"
  fi
  echo "  CLI-only:  metiq-${VERSION:-<tag>}-$PLATFORM.tar.gz (+ signed manifest) -> $BIN_DIR"
  if [[ $NO_ONBOARD == 1 ]]; then echo "  onboard:   skipped"; else echo "  onboard:   metiq onboard (interactive terminal only)"; fi
  exit 0
fi

need curl
[[ -n $BASE_URL ]] || BASE_URL="https://github.com/$REPO/releases/download/$VERSION"
BASE_URL="${BASE_URL%/}"
ASSET="metiq-$VERSION-$PLATFORM.tar.gz"

# ---- download and install ---------------------------------------------------

WORK="$(mktemp -d "${TMPDIR:-/tmp}/metiq-install.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
# apt distinguishes local package paths from repository names by their prefix.
WORK=$(cd -- "$WORK" && pwd -P)

install_cli() {
  need tar
  fetch_verified "$ASSET" cli-daemon
  check_archive "$WORK/$ASSET"
  mkdir "$WORK/x"
  tar -xzf "$WORK/$ASSET" -C "$WORK/x"
  local bin
  for bin in metiq metiqd; do
    [[ -f "$WORK/x/$bin" ]] || die "archive is missing $bin"
    chmod 0755 "$WORK/x/$bin"
  done
  "$WORK/x/metiq" version >/dev/null 2>&1 || die "downloaded metiq does not run on this machine"

  mkdir -p "$BIN_DIR"
  [[ -w $BIN_DIR ]] || die "$BIN_DIR is not writable; choose another --prefix (CLI-only install does not use sudo)"
  for bin in metiq metiqd; do
    # Same-directory rename keeps each switch atomic for running shells/services.
    cp "$WORK/x/$bin" "$BIN_DIR/.$bin.new"
    mv -f "$BIN_DIR/.$bin.new" "$BIN_DIR/$bin"
  done
  say "Installed metiq $VERSION to $BIN_DIR"
}

for metadata in manifest.json manifest.json.sig; do
  fetch "$BASE_URL/$metadata" "$WORK/$metadata" || die "download failed: $BASE_URL/$metadata"
done
release_trust manifest "$WORK" "$VERSION" ""
check_installed_version "$BIN_DIR/metiqd"
if [[ -z $DESKTOP_SKIP ]]; then check_installed_version /usr/bin/metiqd; fi
if [[ -n $DESKTOP_SKIP ]]; then
  say "Skipping desktop: $DESKTOP_SKIP"
  install_cli
elif install_desktop; then
  # Keep earlier prefix paths working without retaining a second binary pair.
  if [[ ! $BIN_DIR -ef /usr/bin ]]; then
    for bin in metiq metiqd; do
      if [[ -f $BIN_DIR/$bin || -L $BIN_DIR/$bin ]]; then
        ln -sfnT -- "/usr/bin/$bin" "$BIN_DIR/$bin" || warn "could not replace $BIN_DIR/$bin with a link to /usr/bin/$bin"
      fi
    done
  fi
  BIN_DIR=/usr/bin
  say "Installed Metiq desktop and metiq $VERSION in /usr/bin"
else
  install_cli
fi

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) warn "$BIN_DIR is not on PATH; add: export PATH=\"$BIN_DIR:\$PATH\"" ;;
esac
# An older install elsewhere (e.g. /usr/local/bin from the legacy installer)
# would shadow this one or keep serving an existing service.
for bin in metiq metiqd; do
  found="$(command -v "$bin" 2>/dev/null || true)"
  if [[ -n $found && ! $found -ef $BIN_DIR/$bin ]]; then
    warn "another $bin is first on PATH: $found (remove it or reinstall with --prefix $(dirname "$(dirname "$found")"))"
  fi
done

METIQ="$BIN_DIR/metiq"

# An upgrade restarts an existing service and leaves configuration alone.
# It only counts as an upgrade when the default bootstrap already holds an
# identity: a service left behind after ~/.metiq was removed or moved aside
# points at nothing, so fall through to onboarding, which replaces it.
service_state="$("$METIQ" daemon --service --json status 2>/dev/null \
  | sed -n 's/.*"state":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1 || true)"
bootstrap_onboarded() {
  local f="$HOME/.metiq/bootstrap.json"
  [[ -f $f ]] && grep -Eq '"(private_key|signer_url)"[[:space:]]*:[[:space:]]*"[^"]+' "$f"
}
if [[ -n $service_state && $service_state != not-installed ]] && bootstrap_onboarded; then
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
