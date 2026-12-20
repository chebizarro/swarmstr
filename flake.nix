{
  description = "Metiq Go release candidates";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/0e2dde18830097658f3ca17be8bc44da96460bc5";
  inputs.nostrc.url = "git+https://github.com/chebizarro/nostrc?rev=a69c848d4c09187daa216c010d587ed0c39cee93&submodules=1";
  # Keep the static relay library and GTK consumers on one dependency set.
  inputs.nostrc.inputs.nixpkgs.follows = "nixpkgs";

  outputs = { self, nixpkgs, nostrc }:
    let
      inherit (nixpkgs) lib;
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      targets = lib.cartesianProduct { os = [ "linux" "darwin" "windows" ]; arch = [ "amd64" "arm64" ]; };
      targetName = t: "${t.os}-${t.arch}";
      extension = t: lib.optionalString (t.os == "windows") ".exe";
      archiveName = tag: t: "metiq-${tag}-${targetName t}.${if t.os == "windows" then "zip" else "tar.gz"}";
      src = self.outPath;
      goVersion = builtins.head (builtins.head (lib.filter (m: m != null)
        (map (builtins.match "go[[:blank:]]+([^[:space:]]+)[[:blank:]]*")
          (lib.splitString "\n" (builtins.readFile ./go.mod)))));
      identity = releaseTag:
        assert lib.assertMsg (releaseTag == null ||
          builtins.match "v(0|[1-9][0-9]{0,3})[.](0|[1-9][0-9]?)[.](0|[1-9][0-9]?)" releaseTag != null)
          "releaseTag must be a stable vMAJOR.MINOR.PATCH tag";
        assert lib.assertMsg (releaseTag == null || (self ? rev && !(self ? dirtyRev)))
          "releaseTag requires a clean Git flake with self.rev";
        {
          tag = if releaseTag == null then "v0.0.0" else releaseTag;
          commit = self.rev or (lib.removeSuffix "-dirty" (self.dirtyRev or "unknown"));
          epoch = self.lastModified or 0;
        };
      forSystem = system:
        let
          pkgs = import nixpkgs { inherit system; };
          go = pkgs.go_1_25;
          native = {
            os = if pkgs.stdenv.hostPlatform.isDarwin then "darwin" else "linux";
            arch = if pkgs.stdenv.hostPlatform.isAarch64 then "arm64" else "amd64";
          };
          vendorHash = "sha256-hHkcWr1mlR4Z2kBXLtBqrBdWEjPzfOYXZ5EIIUbU6rI=";
          vendor = (pkgs.buildGoModule.override { inherit go; } {
            pname = "metiq";
            version = goVersion;
            inherit src vendorHash;
            env.GOENV = "off";
            env.GOWORK = "off";
          }).goModules;
          goBuild = name: script: pkgs.runCommand name {
            nativeBuildInputs = [ go ];
            inherit src;
            env = {
              CGO_ENABLED = "0";
              GOENV = "off";
              GOWORK = "off";
              GOTOOLCHAIN = "local";
              GOPROXY = "off";
              GOSUMDB = "off";
              GOFLAGS = "-mod=vendor";
              GOAMD64 = "v1";
              GOARM64 = "v8.0";
            };
          } ''
            export HOME="$TMPDIR/home" GOCACHE="$TMPDIR/go-cache" GOMODCACHE="$TMPDIR/go-mod"
            mkdir -p "$HOME" source
            cp -R "$src"/. source/
            chmod u+w source
            cd source
            ln -s ${vendor} vendor
            ${script}
          '';
          binaries = release: t: goBuild
            "metiq-${targetName t}-${release.tag}${lib.optionalString ((release.verification or null) != null) "-verify-${release.verification}"}" ''
            export GOOS=${t.os} GOARCH=${t.arch}
            mkdir -p "$out/bin"
            for bin in metiq metiqd; do
              go build -trimpath -buildvcs=false \
                -ldflags="-s -w -X main.version=${release.tag} -X main.commit=${release.commit}" \
                -o "$out/bin/$bin${extension t}" "./cmd/$bin"
            done
          '';
          archive = release: t: pkgs.runCommand (archiveName release.tag t) {
            nativeBuildInputs = [ pkgs.python3 ];
          } ''
            mkdir bin
            cp -L ${binaries release t}/bin/* bin/
            python3 -B ${src}/scripts/release/metadata.py archive bin "$out" ${toString release.epoch}
          '';
          images = release: lib.listToAttrs (lib.concatMap (arch:
            map (variant: lib.nameValuePair "image-${variant}-linux-${arch}"
              (image release arch variant)) [ "default" "slim" ]
          ) [ "amd64" "arm64" ]);
          image = release: arch: variant:
            let
              runtime = import nixpkgs { system = if arch == "amd64" then "x86_64-linux" else "aarch64-linux"; };
              bins = binaries release { os = "linux"; inherit arch; };
              tools = pkgs.buildEnv {
                name = "metiq-${variant}-runtime-${arch}";
                paths = with runtime; [
                  bashInteractive coreutils curl wget gitMinimal openssl procps inetutils
                  jq poppler-utils tzdata gosu go-task cacert findutils gnugrep gnused
                ] ++ lib.optionals (variant == "default") [
                  gawk diffutils less file gzip gnutar xz which
                ];
                pathsToLink = [ "/bin" "/etc/ssl/certs" "/share/zoneinfo" ];
                ignoreCollisions = true;
              };
            in pkgs.dockerTools.buildLayeredImage {
              name = "metiq";
              tag = "${release.tag}-${variant}-${arch}";
              architecture = arch;
              contents = [ tools pkgs.dockerTools.fakeNss ];
              extraCommands = ''
                mkdir -p usr/local/bin usr/bin app data run/secrets home/metiq tmp
                chmod 1777 tmp
                cp -r ${src}/skills app/skills
                find app/skills -type d -exec chmod 755 {} +
                find app/skills -type f -exec chmod 644 {} +
                install -m 755 ${src}/scripts/docker/metiqd-entrypoint.sh entrypoint.sh
                ln -s ${bins}/bin/metiq usr/local/bin/metiq
                ln -s ${bins}/bin/metiqd usr/local/bin/metiqd
                ln -s metiq usr/local/bin/mq
                ln -s /bin/env usr/bin/env
                install -m 0400 /dev/null run/secrets/metiq-nip46-client-key
                # Replace the generated links before extending the account files.
                for f in passwd group; do
                  cp -L "etc/$f" "$f"
                  rm "etc/$f"
                  mv "$f" "etc/$f"
                  chmod u+w "etc/$f"
                done
                echo 'metiq:x:1000:1000:Metiq:/home/metiq:/bin/bash' >> etc/passwd
                echo 'metiq:x:1000:' >> etc/group
              '';
              fakeRootCommands = ''
                chown 1000:1000 data home/metiq
                chown -R 1000:1000 app
              '';
              config = {
                Entrypoint = [ "/entrypoint.sh" ];
                WorkingDir = "/app";
                Env = [
                  "HOME=/data" "PATH=/usr/local/bin:/bin"
                  "METIQ_BUNDLED_SKILLS_DIR=/app/skills"
                  "SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt"
                  "TZDIR=/share/zoneinfo"
                ];
                Volumes."/data" = {};
                ExposedPorts."7423/tcp" = {};
                Healthcheck = {
                  Test = [ "CMD-SHELL" "curl -fsS http://127.0.0.1:7423/health || kill -0 1" ];
                  Interval = 60000000000;
                  Timeout = 10000000000;
                  StartPeriod = 15000000000;
                  Retries = 3;
                };
              };
            };
          releaseOutput = lib.makeOverridable ({ releaseTag ? null, includeDarwin ? true }:
            let
              release = identity releaseTag;
              imageSet = images release;
            in pkgs.runCommand "metiq-${release.tag}-release-go" {} ''
              mkdir "$out"
              ${lib.concatMapStringsSep "\n" (t:
                ''cp ${archive release t} "$out/${archiveName release.tag t}"'') (lib.filter (t: includeDarwin || t.os != "darwin") targets)}
              ${lib.concatStringsSep "\n" (lib.mapAttrsToList (name: value:
                ''cp ${value} "$out/metiq-${release.tag}-${name}.tar.gz"'') imageSet)}
              cd "$out"
              sha256sum -- * > SHA256SUMS
            '') {};
          releaseBinaries = lib.makeOverridable ({ releaseTag ? null, verification ? null }:
            let
              release = (identity releaseTag) // { inherit verification; };
            in assert verification == null || builtins.match "[0-9a-f]{64}" verification != null;
            pkgs.runCommand "metiq-${release.tag}-raw" {} ''
              mkdir "$out"
              ${lib.concatMapStringsSep "\n" (t: lib.concatMapStringsSep "\n" (bin:
                ''install -m755 ${binaries release t}/bin/${bin}${extension t} "$out/${bin}-${release.tag}-${targetName t}${extension t}"''
              ) [ "metiq" "metiqd" ]) targets}
            '') {};
          dryRun = identity null;
          archives = lib.listToAttrs (map (t:
            lib.nameValuePair "archive-${targetName t}" (archive dryRun t)) targets);
          linux = import ./scripts/release/native-linux.nix {
            inherit pkgs src nostrc go vendor;
            nostrcRelay = nostrc.packages.${system}.nostrc-relay;
          };
          distroRelease = format: lib.makeOverridable ({ releaseTag ? null }:
            let release = identity releaseTag;
            in linux.distro format release (binaries release { os = "linux"; arch = "amd64"; })
          ) {};
          assetMatrix = lib.listToAttrs (
            map (t: lib.nameValuePair (archiveName dryRun.tag t)
              (if t.os == "darwin" then "tart/release-macos" else "firecracker/archive-${targetName t}")) targets
            ++ map (arch: lib.nameValuePair "Metiq-${dryRun.tag}-darwin-${arch}.dmg" "tart/release-macos")
              [ "amd64" "arm64" ]
            ++ lib.concatMap (format:
              map (name: lib.nameValuePair name "firecracker/release-${format} (kvm)")
                (linux.packageNames format dryRun.tag "amd64")
              ++ map (name: lib.nameValuePair name "unimplemented: aarch64-linux distro builder")
                (linux.packageNames format dryRun.tag "arm64")
            ) [ "deb" "rpm" ]);
        in assert lib.assertMsg (go.version == goVersion)
          "go.mod requires Go ${goVersion}, but the pinned nixpkgs supplies ${go.version}";
        {
          packages = rec {
            default = binaries dryRun native;
            metiq = pkgs.runCommand "metiq-cli" {} ''
              mkdir -p "$out/bin"
              ln -s ${default}/bin/metiq "$out/bin/metiq"
            '';
            metiqd = pkgs.runCommand "metiq-daemon" {} ''
              mkdir -p "$out/bin"
              ln -s ${default}/bin/metiqd "$out/bin/metiqd"
            '';
          } // lib.optionalAttrs (system == "x86_64-linux") (
            archives // images dryRun // lib.listToAttrs (map (t:
              lib.nameValuePair "go-${targetName t}" (binaries dryRun t)) targets) // {
              release-go = releaseOutput;
              release-binaries = releaseBinaries;
              release-cli = lib.makeOverridable ({ releaseTag ? null }:
                let release = identity releaseTag;
                    bins = binaries release { os = "linux"; arch = "amd64"; };
                in pkgs.runCommand "metiq-${release.tag}-cli-packages" {
                  nativeBuildInputs = [ pkgs.dpkg pkgs.rpm ];
                } ''
                  mkdir -p stage/bin assets "$out"
                  cp ${bins}/bin/* stage/bin/
                  export SOURCE_DATE_EPOCH=${toString release.epoch} TZ=UTC LC_ALL=C
                  for format in deb rpm; do
                    bash ${src}/scripts/release/linux-packages.sh "$PWD" ${lib.removePrefix "v" release.tag} amd64 "$format" --cli-only
                    rm -rf linux
                  done
                  cp assets/* "$out/"
                '') {};
              release-deb = distroRelease "deb";
              release-rpm = distroRelease "rpm";
              metiq-desktop = linux.desktop;
              go-vendor = vendor;
            }
          );
          inherit assetMatrix;
          commands = import ./.grasp/nix/workflows { inherit pkgs go; };
          checks = {
            desktop = linux.desktop.overrideAttrs { doCheck = true; };
            go-unit = goBuild "metiq-go-unit" ''
              go vet ./cmd/metiq ./cmd/metiqd ./internal/daemonservice
              go test ./cmd/metiq ./cmd/metiqd ./internal/daemonservice
              touch "$out"
            '';
            archive-names = pkgs.runCommand "metiq-archive-names" {
              nativeBuildInputs = [ pkgs.python3 ];
            } ''
              PYTHONPATH=${src}/scripts/release python3 -B - ${dryRun.tag} \
                ${lib.escapeShellArg (builtins.toJSON assetMatrix)} <<'PY'
              import sys
              import json
              from metadata import matrix

              expected = matrix(sys.argv[1]).keys()
              actual = json.loads(sys.argv[2]).keys()
              if actual != expected:
                  raise SystemExit(f"release asset names: missing={expected - actual}, extra={actual - expected}")
              PY
              touch "$out"
            '';
            archive-binaries = pkgs.runCommand "metiq-archive-binaries" {
              nativeBuildInputs = [ pkgs.file pkgs.unzip ];
            } ''
              export HOME="$TMPDIR/home"
              mkdir "$HOME"
              ${lib.concatMapStringsSep "\n" (t: let
                ext = extension t;
                format = { linux = "ELF"; darwin = "Mach-O"; windows = "PE32[+]"; }."${t.os}";
                machine = if t.arch == "arm64" then "arm64|aarch64|Aarch64|ARM64"
                  else "x86-64|x86_64";
              in ''
                mkdir ${targetName t}
                cd ${targetName t}
                ${if t.os == "windows" then "unzip -q" else "tar -xzf"} ${archive dryRun t}
                test "$(ls -A)" = "$(printf '%s\n' metiq${ext} metiqd${ext})"
                for binary in metiq${ext} metiqd${ext}; do
                  file -b "$binary" | grep -E '${format}.*(${machine})'
                done
                ${lib.optionalString (targetName t == "linux-amd64") ''
                  test "$(./metiq --no-color version)" = "metiq version ${dryRun.tag}"
                  test "$(./metiqd --version)" = "metiqd ${dryRun.tag} (${dryRun.commit})"
                ''}
                cd ..
              '') targets}
              touch "$out"
            '';
          };
        };
    in {
      packages = lib.genAttrs systems (system: (forSystem system).packages);
      releaseAssetMatrix = (forSystem "x86_64-linux").assetMatrix;
      ngit-ci.commands = lib.genAttrs [ "x86_64-linux" "aarch64-darwin" ] (system: (forSystem system).commands);
      checks.x86_64-linux = (forSystem "x86_64-linux").checks;
    };
}
