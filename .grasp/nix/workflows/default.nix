{ pkgs, go }:
let
  system = pkgs.stdenv.hostPlatform.system;
  command = name: extra: text: pkgs.writeShellApplication {
    inherit name;
    runtimeInputs = [ pkgs.bash pkgs.coreutils pkgs.git pkgs.python3 pkgs.nix ] ++ extra;
    text = ''
      export release_system=${system}
      export GIT_TERMINAL_PROMPT=0
      ${builtins.readFile ./release-common.sh}
      ${text}
    '';
  };
  distro = format: command "release-desktop-${format}" [] ''
    release_identity
    output=$(build_release release-${format})
    mkdir "$NGIT_CI_OUTPUT_DIR/desktop"
    cp "$output"/metiq-desktop* "$NGIT_CI_OUTPUT_DIR/desktop/"
  '';
in if pkgs.stdenv.hostPlatform.isDarwin then {
  release-macos = command "release-macos" [ go ] ''
    release_identity
    bind_tag
    export PATH="$PATH:/usr/bin:/bin:/usr/sbin:/sbin"
    xcodebuild -version
    mkdir "$NGIT_CI_OUTPUT_DIR/macos"
    raw="$NGIT_CI_INPUTS/linux/artifacts/darwin-raw"
    for arch in arm64 amd64; do
      run="grasp-darwin-$arch"
      RELEASE_PREBUILT_BIN_DIR="$raw" RELEASE_TARGET="darwin-$arch" RELEASE_RUN="$run" \
        bash scripts/release/assemble.sh "$tag"
      release="$PWD/dist/release/$run"
      bash scripts/release/verify-macos.sh "$tag" "$arch" "$release"
      cp "$release"/assets/*.dmg "$release"/assets/*.tar.gz "$NGIT_CI_OUTPUT_DIR/macos/"
    done
  '';
} else {
  release-linux = command "release-linux" [] ''
    release_identity
    archives=$(build_release release-go 'includeDarwin = false;')
    raw=$(build_release release-binaries)
    packages=$(build_release release-cli)
    out="$NGIT_CI_OUTPUT_DIR/linux"
    mkdir "$out" "$NGIT_CI_OUTPUT_DIR/darwin-raw"
    cp "$archives"/metiq-* "$packages"/* "$raw"/*-{linux,windows}-* "$out/"
    cp "$raw"/*-darwin-* "$NGIT_CI_OUTPUT_DIR/darwin-raw/"
  '';
  release-aggregate = command "release-aggregate" [ pkgs.findutils ] ''
    release_identity
    bind_tag
    # ngit-ci authenticates and materializes both signed Blossom manifests.
    out="$NGIT_CI_OUTPUT_DIR/metadata"
    mkdir "$out"
    cp "$NGIT_CI_INPUTS/linux/artifacts/linux/"* "$NGIT_CI_INPUTS/linux/artifacts/darwin-raw/"* \
      "$NGIT_CI_INPUTS/macos/artifacts/macos/"* "$out/"
    python3 -B scripts/release/metadata.py manifest --grasp --complete "$tag" "$out"
    find "$out" -type f ! -name manifest.unsigned.json ! -name SHA256SUMS -delete
  '';
  release-desktop-deb = distro "deb";
  release-desktop-rpm = distro "rpm";
  release-verify = command "release-verify" [ pkgs.nak ] ''
    event="''${NGIT_CI_RELEASE_EVENT_ID:?missing frozen release context}"
    [[ $event =~ ^[0-9a-f]{64}$ ]]
    release_identity
    raw=$(build_release release-binaries "verification = \"$event\";")
    python3 -B scripts/release/verify-nostr-release.py "$raw"
  '';
}
