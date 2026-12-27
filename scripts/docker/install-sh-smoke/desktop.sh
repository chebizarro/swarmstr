#!/usr/bin/env bash
# Run as root only inside a disposable Ubuntu 24.04 container.
set -euo pipefail
installer=$1
repo=$2
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
chmod 755 "$work"
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends ca-certificates curl openssl python3
useradd -m tester

# A session marker selects the desktop path without launching a GUI.
run() { runuser -u tester -- env -i HOME=/home/tester PATH=/usr/bin:/bin "$@"; }
run_install() { run WAYLAND_DISPLAY=wayland-0 bash "$installer" "$@"; }
assert_output() { grep -Fq -- "$1" <<< "$out" || { printf '%s\n' "$out"; return 1; }; }
arch=$(dpkg --print-architecture)
tag=v0.0.1-alpha.2
# Filenames carry the tag version; package metadata sorts prereleases with ~.
filever=${tag#v}
pkgver=0.0.1~alpha.2
cli="metiq_${filever}_${arch}.deb"
desktop="metiq-desktop_${filever}_${arch}.deb"
asset="metiq-$tag-linux-$arch.tar.gz"

out=$(run_install --version "$tag" --dry-run)
assert_output 'desktop:   skipped (sudo not found)'
apt-get install -y --no-install-recommends sudo
printf 'tester ALL=(root) NOPASSWD: /usr/bin/apt-get\n' > /etc/sudoers.d/metiq-smoke
chmod 440 /etc/sudoers.d/metiq-smoke

out=$(run_install --version "$tag" --dry-run)
assert_output "verify $cli and $desktop against the signed manifest"
assert_output 'sudo apt-get install -y both packages (CLI in /usr/bin)'
out=$(run_install --dry-run)
assert_output 'latest stable or newest prerelease'
assert_output "metiq-desktop_<version>_${arch}.deb"
out=$(run_install --dry-run --no-desktop)
assert_output 'desktop:   skipped (disabled)'
out=$(run WAYLAND_DISPLAY=wayland-0 METIQ_NO_DESKTOP=1 bash "$installer" --dry-run)
assert_output 'desktop:   skipped (disabled)'
out=$(run bash "$installer" --dry-run)
assert_output 'desktop:   skipped (no graphical session)'
[[ ! -e /home/tester/.local/bin ]]

mkdir -p "$work/release" "$work/cli/DEBIAN" "$work/cli/usr/bin" \
  "$work/desktop/DEBIAN" "$work/desktop/usr/bin" "$work/desktop/usr/share/applications"
cat > "$work/cli/usr/bin/metiq" <<'EOF'
#!/bin/sh
case "$1" in
  version) printf '%s\n' 'metiq version v0.0.1-alpha.2' ;;
  --version) printf '%s\n' 'metiqd v0.0.1-alpha.2 (fixture)' ;;
  *) exit 1 ;;
esac
EOF
cp "$work/cli/usr/bin/metiq" "$work/cli/usr/bin/metiqd"
printf '#!/bin/sh\nexit 0\n' > "$work/desktop/usr/bin/metiq-desktop"
chmod 755 "$work/cli/usr/bin/"* "$work/desktop/usr/bin/metiq-desktop"
cat > "$work/desktop/usr/share/applications/org.metiq.Desktop.desktop" <<'EOF'
[Desktop Entry]
Type=Application
Name=Metiq (installer fixture)
Exec=metiq-desktop
EOF
control() {
  printf 'Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Installer smoke <nobody@example.invalid>\nDescription: Metiq install smoke fixture\n' "$1" "$pkgver" "$arch"
}
control metiq > "$work/cli/DEBIAN/control"
dpkg-deb --root-owner-group --build "$work/cli" "$work/release/$cli"
tar -czf "$work/release/$asset" -C "$work/cli/usr/bin" metiq metiqd
build_desktop() {
  { control metiq-desktop; printf 'Depends: metiq (= %s), libgtk-4-1 (>= %s), libadwaita-1-0 (>= 1.5)\n' "$pkgver" "$1"; } > "$work/desktop/DEBIAN/control"
  dpkg-deb --root-owner-group --build "$work/desktop" "$work/release/$desktop"
  python3 -B "$repo/scripts/release/fixture.py" "$work" "$tag" "$work/release"
}
args=(--version "$tag" --base-url "file://$work/release" --no-onboard)

# An unsatisfiable GTK dependency should fall back to the unprivileged CLI install.
build_desktop 999
installer="$work/install.sh"
out=$(run_install "${args[@]}" 2>&1)
assert_output 'continuing with CLI only'
[[ -x /home/tester/.local/bin/metiq && ! -L /home/tester/.local/bin/metiq ]]
[[ ! -e /usr/bin/metiq-desktop ]]

build_desktop 4.14
for package in "$cli" "$desktop"; do
  cp "$work/release/$package" "$work/original"
  printf X | dd of="$work/release/$package" bs=1 seek=0 conv=notrunc 2>/dev/null
  if out=$(run_install "${args[@]}" 2>&1); then echo 'tampered package installed' >&2; exit 1; fi
  assert_output "checksum mismatch for $package"
  [[ ! -e /usr/bin/metiq && ! -e /usr/bin/metiq-desktop ]]
  mv "$work/original" "$work/release/$package"
done

# The successful desktop path must not download a second copy of the CLI.
rm "$work/release/$asset"
out=$(run_install "${args[@]}" --prefix /home/tester/fresh 2>&1) || { printf '%s\n' "$out"; exit 1; }
printf '%s\n' "$out"
assert_output "Checksum verified: $cli"
assert_output "Checksum verified: $desktop"
[[ ! -e /home/tester/fresh/bin ]]
for package in metiq metiq-desktop; do
  [[ $(dpkg-query -W -f='${Status}:${Version}' "$package") == "install ok installed:$pkgver" ]]
done
[[ $(run metiq version) == "metiq version $tag" ]]
[[ -x /usr/bin/metiqd && -x /usr/bin/metiq-desktop ]]
[[ -f /usr/share/applications/org.metiq.Desktop.desktop ]]

# Upgrade the earlier CLI-only prefix without leaving shadow copies.
out=$(run_install "${args[@]}" 2>&1)
assert_output 'Installed Metiq desktop'
for bin in metiq metiqd; do
  [[ $(readlink "/home/tester/.local/bin/$bin") == "/usr/bin/$bin" ]]
done
echo 'OK: Ubuntu desktop package smoke'
