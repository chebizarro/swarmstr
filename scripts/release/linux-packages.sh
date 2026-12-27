#!/usr/bin/env bash
set -euo pipefail
root=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
out=$1 tagver=$2 arch=$3 format=$4
[[ $(uname -s) == Linux ]]
# Package managers sort ~ before the final release; public assets retain the tag spelling.
version=${tagver/-/\~}
work="$out/linux"
mkdir -- "$work"
cd -- "$work"
packages=(metiq)
if [[ ${5:-} != --cli-only ]]; then
  packages+=(metiq-desktop)
  nostrc=${RELEASE_NOSTRC_SOURCE:?set RELEASE_NOSTRC_SOURCE to the pinned checkout}
  if [[ ${5:-} == --nix-snapshot ]]; then
    # Immutable, submodule-complete source from the caller's flake lock.
    [[ $nostrc == /nix/store/* && -r $nostrc/third_party/nsync/LICENSE ]]
  else
    [[ $(git -C "$nostrc" rev-parse HEAD) == 00f57699da3ae067924b71dc1e54d30b29580eba ]]
    [[ -z $(git -C "$nostrc" status --porcelain --ignore-submodules=none) ]]
  fi
  export CFLAGS="-O2 -ffile-prefix-map=$root=. -ffile-prefix-map=$nostrc=nostrc -ffile-prefix-map=$work=build"
  cmake -S "$nostrc" -B "$work/nostrc-build" -G Ninja \
    -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX="$work/nostrc-stage" -DCMAKE_INSTALL_LIBDIR=lib \
    -DBUILD_SHARED_LIBS=OFF -DNOSTR_USE_SYSTEM_NSYNC=OFF -DCMAKE_POLICY_VERSION_MINIMUM=3.10 \
    -DBUILD_TESTING=OFF -DBUILD_NOSTR_GTK=OFF -DBUILD_NOSTR_GOBJECT=OFF -DBUILD_APPS=OFF \
    -DBUILD_RELAYD=OFF -DSIGNET_ENABLE=OFF -DWITH_NOSTRDB=OFF -DBUILD_FIPS=OFF \
    -DBUILD_LIBHANAMI=OFF -DBUILD_LIBMARMOT=OFF -DBUILD_MARMOT_GOBJECT=OFF \
    -DBUILD_LIBBLOSSOM=OFF -DBUILD_LIBVAULT=OFF -DBUILD_LIBPORTHOME=OFF
  cmake --build "$work/nostrc-build" --parallel 4
  cmake --install "$work/nostrc-build"
  export PKG_CONFIG_PATH="$work/nostrc-stage/lib/pkgconfig"
  meson setup "$work/gtk" "$root/apps/linux" --prefix=/usr --buildtype=release \
    --default-library=static -Ddesktop=enabled -Drelay_chat=enabled -Dtalk_audio=enabled -Dwake_word=enabled \
    -Dservice_package_binaries="$out/stage/bin"
  meson compile -C "$work/gtk"
  mkdir -- "$work/home"
  HOME="$work/home" XDG_CONFIG_HOME="$work/home/config" XDG_DATA_HOME="$work/home/data" \
    meson test -C "$work/gtk" --print-errorlogs
  DESTDIR="$work/installed" meson install -C "$work/gtk" --no-rebuild
  exe="$work/installed/usr/bin/metiq-desktop"
  nm --defined-only "$exe" > "$work/symbols"
  grep -Eq '[[:space:]]nostr_event_new$' "$work/symbols"
  readelf -d "$exe" > "$work/dynamic"
  readelf -l "$exe" > "$work/segments"
  if grep -F /nix/store/ "$work/segments"; then
    echo 'Unexpected Nix-store ELF interpreter' >&2; exit 1
  fi
  if grep -E '(NEEDED.*(libnostr|libnsync|libmetiq|libnip)|RPATH|RUNPATH)' "$work/dynamic"; then
    echo 'Unexpected dependency on a private shared library or build path' >&2; exit 1
  fi

  desktop="$work/metiq-desktop"
  install -Dm755 "$exe" "$desktop/usr/bin/metiq-desktop"
  install -Dm755 "$out/stage/bin/metiq" "$desktop/usr/libexec/metiq-bootstrap/metiq"
  for file in share/applications/org.metiq.Desktop.desktop share/icons/hicolor/scalable/apps/org.metiq.Desktop.svg; do
    install -Dm644 "$work/installed/usr/$file" "$desktop/usr/$file"
  done
  install -Dm644 "$nostrc/LICENSE" "$desktop/usr/share/doc/metiq-desktop/nostrc-LICENSE"
  install -Dm644 "$nostrc/third_party/nsync/LICENSE" "$desktop/usr/share/doc/metiq-desktop/nsync-LICENSE"
  install -Dm644 "$work/installed/usr/share/doc/metiq-desktop/SQLCipher-LICENSE" \
    "$desktop/usr/share/doc/metiq-desktop/SQLCipher-LICENSE"
  # Grotto panels are linked statically for the signer; Meson installs their notice.
  install -Dm644 "$work/installed/usr/share/doc/metiq-desktop/grotto-panels-LICENSE" \
    "$desktop/usr/share/doc/metiq-desktop/grotto-panels-LICENSE"

  mkdir -p "$desktop/usr/libexec"
  cp -a "$work/installed/usr/libexec/metiq-wake" "$desktop/usr/libexec/"
  for notice in LICENSE MODEL-LICENSE; do
    install -Dm644 "$desktop/usr/libexec/metiq-wake/$notice" "$desktop/usr/share/doc/metiq-desktop/wake-$notice"
  done

fi
cli="$work/metiq"
install -Dm755 "$out/stage/bin/metiq" "$cli/usr/bin/metiq"
install -Dm755 "$out/stage/bin/metiqd" "$cli/usr/bin/metiqd"

if [[ $format == deb ]]; then
  if [[ ${5:-} != --cli-only ]]; then
  mkdir -- "$work/debian"
  printf 'Source: metiq-desktop\nSection: utils\nMaintainer: Metiq release producer <noreply@invalid.example>\n\nPackage: metiq-desktop\nArchitecture: any\nDescription: Metiq GTK desktop\n' > "$work/debian/control"
  deps=$(dpkg-shlibdeps -O -e"$exe")
  [[ $deps == shlibs:Depends=* ]]
  fi
  for pkg in "${packages[@]}"; do
    mkdir -- "$work/$pkg/DEBIAN"
    {
      printf 'Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Metiq release producer <noreply@invalid.example>\nSection: utils\nPriority: optional\n' "$pkg" "$version" "$arch"
      if [[ $pkg == metiq-desktop ]]; then
        printf 'Depends: metiq (= %s), libgtk-4-1 (>= 4.14), libadwaita-1-0 (>= 1.5), libglib2.0-0t64 (>= 2.80), gstreamer1.0-plugins-base, gstreamer1.0-plugins-good, gstreamer1.0-plugins-bad, gstreamer1.0-pipewire, %s\nRecommends: grotto\n' "$version" "${deps#shlibs:Depends=}"
      fi
      printf 'Description: Metiq %s\n' "$([[ $pkg == metiq ]] && echo 'CLI and daemon' || echo 'GTK desktop')"
    } > "$work/$pkg/DEBIAN/control"
    deb="$out/assets/${pkg}_${tagver}_$arch.deb"
    dpkg-deb --root-owner-group --build "$work/$pkg" "$deb"
    test "$(dpkg-deb -f "$deb" Version)" = "$version"
    test "$(dpkg-deb -f "$deb" Architecture)" = "$arch"
    if [[ $pkg == metiq-desktop ]]; then
      dpkg-deb -c "$deb" | grep -q '/usr/share/doc/metiq-desktop/grotto-panels-LICENSE$'
    fi
  done
fi

if [[ $format == rpm ]]; then
  case $arch in amd64) rpm_arch=x86_64;; arm64) rpm_arch=aarch64;; esac
  for pkg in "${packages[@]}"; do
    spec="$work/$pkg.spec"
    {
      printf 'Name: %s\nVersion: %s\nRelease: 1\nSummary: Metiq %s\nLicense: LicenseRef-Metiq\nBuildArch: %s\n' "$pkg" "$version" "$pkg" "$rpm_arch"
      if [[ $pkg == metiq-desktop ]]; then
        printf 'Requires: metiq = %s-1\nRequires: gtk4 >= 4.14\nRequires: libadwaita >= 1.5\nRequires: glib2 >= 2.80\nRequires: gstreamer1-plugins-base\nRequires: gstreamer1-plugins-good\nRequires: gstreamer1-plugins-bad-free\nRequires: pipewire-gstreamer\nRecommends: grotto\n' "$version"
      fi
      printf '\n%%description\nMetiq %s\n\n%%install\nmkdir -p "%%{buildroot}"\ncp -a "%s/usr" "%%{buildroot}/usr"\n\n%%files\n' "$pkg" "$work/$pkg"
      if [[ $pkg == metiq ]]; then
        printf '/usr/bin/metiq\n/usr/bin/metiqd\n'
      else
        printf '/usr/bin/metiq-desktop\n/usr/share/applications/org.metiq.Desktop.desktop\n/usr/share/icons/hicolor/scalable/apps/org.metiq.Desktop.svg\n/usr/libexec/metiq-wake/\n/usr/libexec/metiq-bootstrap/metiq\n%%license /usr/share/doc/metiq-desktop/*-LICENSE\n'
      fi
    } > "$spec"
    rpmbuild -bb --define "_topdir $work/rpmbuild" --define "_rpmdir $work/rpmbuild/RPMS" \
      --define '_buildhost metiq-release' --define 'use_source_date_epoch_as_buildtime 1' \
      --define 'clamp_mtime_to_source_date_epoch 1' --define '__os_install_post %{nil}' \
      --define 'debug_package %{nil}' "$spec"
    rpm="$out/assets/$pkg-$tagver-1.$rpm_arch.rpm"
    cp -- "$work/rpmbuild/RPMS/$rpm_arch/$pkg-$version-1.$rpm_arch.rpm" "$rpm"
    test "$(rpm -qp --qf '%{VERSION}-%{RELEASE}.%{ARCH}' "$rpm")" = "$version-1.$rpm_arch"
    if [[ $pkg == metiq-desktop ]]; then
      rpm -qpL "$rpm" | grep -qx '/usr/share/doc/metiq-desktop/grotto-panels-LICENSE'
    fi
  done
fi
