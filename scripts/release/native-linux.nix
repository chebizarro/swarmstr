{ pkgs, src, nostrc, nostrcRelay, go, vendor }:
let
  inherit (pkgs) lib vmTools;
  sqlcipherSource = pkgs.fetchurl {
    url = "https://codeload.github.com/sqlcipher/sqlcipher/tar.gz/refs/tags/v4.14.0";
    hash = "sha256-Z/sn6WekppaMCQVpHInJCOclDd3FgbiHwZ75gcc35HM=";
  };
  seedSqlcipher = root: ''
    mkdir -p ${root}/apps/linux/subprojects/packagecache
    ln -s ${sqlcipherSource} ${root}/apps/linux/subprojects/packagecache/sqlcipher-4.14.0.tar.gz
  '';
  desktop = pkgs.stdenv.mkDerivation {
    pname = "metiq-desktop";
    version = "0.1.0";
    inherit src;
    nativeBuildInputs = with pkgs; [ meson ninja pkg-config python3 tcl wrapGAppsHook4 dbus ] ++ [ go ];
    buildInputs = with pkgs; [
      gtk4 libadwaita vte-gtk4 glib libsoup_3 jansson libsodium libsecret gdk-pixbuf
      pipewire qrencode openssl libarchive nostrcRelay
    ];
    preConfigure = ''
      ln -s ${vendor} vendor
      ${seedSqlcipher "."}
      cd apps/linux
    '';
    env = {
      GOFLAGS = "-mod=vendor";
      GOTOOLCHAIN = "local";
      GOWORK = "off";
      GOPROXY = "off";
    };
    mesonFlags = [ "-Ddesktop=enabled" "-Drelay_chat=enabled" "--default-library=static" ];
    preCheck = ''
      export HOME="$TMPDIR/home" XDG_CONFIG_HOME="$TMPDIR/home/config" XDG_DATA_HOME="$TMPDIR/home/data"
      export GOCACHE="$TMPDIR/go-cache"
      mkdir -p "$HOME"
    '';
    meta.mainProgram = "metiq-desktop";
  };
  diskImages = {
    deb = vmTools.diskImageFuns.ubuntu2404x86_64 {
      size = 8192;
      extraPackages = [
        "cmake" "meson" "ninja-build" "binutils" "libgtk-4-dev" "libadwaita-1-dev" "libvte-2.91-gtk4-dev"
        "libglib2.0-dev" "libsoup-3.0-dev" "libjansson-dev" "libsodium-dev"
        "libsecret-1-dev" "libsecp256k1-dev" "libwebsockets-dev" "libssl-dev" "libarchive-dev"
        "libcurl4-openssl-dev" "libportal-dev" "libqrencode-dev" "libgstreamer-plugins-base1.0-dev" "tcl"
      ];
    };
    rpm = vmTools.diskImageFuns.fedora43x86_64 {
      size = 8192;
      extraPackages = [
        "cmake" "meson" "ninja-build" "rpm-build" "python3" "binutils"
        "gtk4-devel" "libadwaita-devel" "vte291-gtk4-devel" "glib2-devel" "libsoup3-devel" "jansson-devel"
        "libsodium-devel" "libsecret-devel" "libsecp256k1-devel" "libwebsockets-devel"
        "openssl-devel" "libarchive-devel" "libcurl-devel" "libportal-devel" "qrencode-devel" "gstreamer1-plugins-base-devel" "tcl"
      ];
    };
  };
  packageNames = format: tag: arch:
    let number = lib.removePrefix "v" tag;
    in map (pkg: if format == "deb" then "${pkg}_${number}_${arch}.deb"
      else "${pkg}-${number}-1.${if arch == "amd64" then "x86_64" else "aarch64"}.rpm")
      [ "metiq" "metiq-desktop" ];
  distro = format: release: bins: vmTools.runInLinuxImage (pkgs.stdenv.mkDerivation {
    name = "metiq-${release.tag}-${format}-amd64";
    diskImage = diskImages.${format};
    diskImageFormat = "qcow2";
    memSize = 4096;
    dontUnpack = true;
    dontConfigure = true;
    buildPhase = ''
      cp -R ${src} source
      chmod u+w source source/apps/linux/subprojects
      ${seedSqlcipher "source"}
      ln -s ${vendor} source/vendor
      mkdir -p release/stage/bin release/assets home
      cp ${bins}/bin/* release/stage/bin/
      env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin:${go}/bin HOME="$PWD/home" \
        SOURCE_DATE_EPOCH=${toString release.epoch} TZ=UTC LC_ALL=C \
        GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOWORK=off GOPROXY=off \
        RELEASE_NOSTRC_SOURCE=${nostrc.outPath} /bin/bash source/scripts/release/linux-packages.sh \
        "$PWD/release" ${lib.removePrefix "v" release.tag} amd64 ${format} --nix-snapshot
    '';
    installPhase = ''
      mkdir "$out"
      for asset in ${lib.escapeShellArgs (packageNames format release.tag "amd64")}; do
        install -m 644 "release/assets/$asset" "$out/$asset"
      done
    '';
  });
in { inherit desktop distro packageNames; }
