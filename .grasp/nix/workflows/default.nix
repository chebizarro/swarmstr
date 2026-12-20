{ pkgs, go }:
{
  release-macos = pkgs.writeShellApplication {
    name = "release-macos";
    runtimeInputs = [ go pkgs.python3 pkgs.git ];
    text = ''
      : "''${NGIT_CI_OUTPUT_DIR:?missing job artifact directory}"
      ref=--dry-run
      if [[ ''${NGIT_CI_REF:-} == refs/tags/* ]]; then
        ref=''${NGIT_CI_REF#refs/tags/}
        # The provider fetches the signed commit with --no-tags.
        [[ $(git rev-parse HEAD) == "''${NGIT_CI_COMMIT_SHA:?missing allocation commit}" ]]
        if ! git show-ref --verify --quiet "$NGIT_CI_REF"; then
          git update-ref "$NGIT_CI_REF" "$NGIT_CI_COMMIT_SHA"
        fi
      fi
      export PATH="$PATH:/usr/bin:/bin:/usr/sbin:/sbin"
      export GIT_TERMINAL_PROMPT=0
      xcodebuild -version
      mkdir "$NGIT_CI_OUTPUT_DIR/macos"
      for arch in arm64 amd64; do
        run="grasp-darwin-$arch"
        RELEASE_TARGET="darwin-$arch" RELEASE_RUN="$run" \
          bash scripts/release/assemble.sh "$ref"
        release="$PWD/dist/release/$run"
        bash scripts/release/verify-macos.sh "$ref" "$arch" "$release"
        cp "$release"/assets/*.dmg "$release"/assets/*.tar.gz "$NGIT_CI_OUTPUT_DIR/macos/"
      done
    '';
  };
}
