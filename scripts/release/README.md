# Metiq release producer (8.2)

Use GitHub Actions **Run workflow** to rehearse the entire unsigned matrix
without publishing. Pushing a protected `vMAJOR.MINOR.PATCH` tag builds from
that exact commit and publishes the validated candidate to GitHub Releases.
Tags ending in `-alpha.N`, `-beta.N` or `-rc.N` publish as prereleases, not as
`latest`. The older Docker workflow still handles container images separately.

Before pushing a tag, create an **Active tag ruleset** in **Settings → Rulesets**
that includes `v*`. Enable **Restrict updates** and **Restrict deletions** so
release tags cannot be moved or removed by ordinary contributors. If you also
restrict creation, the release owner must be on the bypass list to push the new
tag. The workflow requires `GITHUB_REF_PROTECTED=true` and never creates a tag.

## Local unsigned build

From a native macOS or Linux checkout, with `bash`, `git`, Go, and Python ≥3.11:

```sh
bash scripts/release/assemble.sh --dry-run
# Or supply an existing release tag at a clean HEAD:
bash scripts/release/assemble.sh v1.2.3
```

On macOS use Xcode with Swift 6 (CI selects Xcode 26.2); the app requires macOS
15+. The bundle and its mounted DMG can be inspected without launching the app,
using a daemon profile, or invoking Keychain:

```sh
bash scripts/release/verify-macos.sh --dry-run arm64 "$PWD/dist/release/v0.0.0-darwin-arm64"
```

Pass `amd64` and the corresponding output directory on Intel. The verifier
checks the tag/commit in the plist, the architecture, archive/helper byte
identity, and executable version output under a scratch HOME. A dry run stamps
`v0.0.0` and the current HEAD; it is a rehearsal and can include local edits.
Linux packaging uses Ubuntu 24.04 (deb) and Fedora 43 (rpm) in CI. For a native
Linux build set `RELEASE_NOSTRC_SOURCE` to an absolute clean checkout of
`e56af6891c4337e0f78ed6327a5d5f6afefbe2de` with its recursive submodules, and
install the build dependencies listed in `release.yml` ahead of time. Set
`RELEASE_LINUX_FORMAT=none` for a CLI-only build without native dependencies.
The scripts do not install packages, change services, or publish artifacts.

Output is under ignored `dist/release/<tag>-<os>-<arch>/` (`RELEASE_RUN` may
set a different new directory name). `stage/` holds the loose binaries and,
on macOS, `image/Metiq.app`; only `assets/` holds distributable bytes. Delete
that run directory to clean up. `RELEASE_REPRO_CHECK=1` recompiles both Go
binaries and compares executable and archive bytes. Go is selected from the
exact `go.mod` directive; builds use `CGO_ENABLED=0`, `-trimpath`, tag/commit
linker values and no implicit working-tree stamp. Tar and gzip use the
commit `SOURCE_DATE_EPOCH`; ZIP uses a fixed portable timestamp. Linux builds
normalize paths and package timestamps where supported. Distro dependency
updates, Xcode/SDK differences, DMG filesystem metadata, and signing/notary
services are **not** covered by the CLI reproducibility claim.

Run `python3 -B scripts/release/test_metadata.py` for the version, archive and
manifest contract tests.

## Candidate assets (16 files, plus metadata)

| Target | Assets per architecture |
| --- | --- |
| Linux amd64 / arm64 | CLI + daemon `.tar.gz`; `metiq` and `metiq-desktop` each as `.deb` and `.rpm` |
| Darwin amd64 / arm64 | CLI + daemon `.tar.gz`; `.dmg` containing `Metiq.app` and the matching `Contents/Helpers/{metiq,metiqd}` |
| Windows amd64 / arm64 | CLI + daemon `.zip` with both `.exe` files; no desktop app |

Linux desktop packages declare the native library requirements and an exact
version dependency on `metiq`. The GTK binary incorporates the existing relay
transport and its nostrc dependencies statically; GTK, GLib and other system
libraries remain shared. The producer checks the linked symbols and rejects
private shared dependencies. This does **not** enable relay chat in the GTK
UI. Packages contain no service activation scripts. `LicenseRef-Metiq` in RPM
metadata is a project-license placeholder pending owner confirmation; included
nostrc and nsync notices are carried in the desktop package. Older distro
compatibility beyond the build baselines is not asserted without install tests.

`release-candidate` is an Actions artifact containing the platform assets,
`SHA256SUMS` and `manifest.unsigned.json`. The latter has the 8.3
schema (`schema_version`, `tag`, `commit`, and an ordered array of name, OS,
arch, component, byte size and SHA-256). It is **not** a trust assertion or
install authority. CI fails if a required asset is missing or unexpected.
Hashes are taken after any protected platform finalization. The publish job
rechecks `SHA256SUMS` and uploads the same files to GitHub Releases. Linux
package filenames use the tag without `v` (e.g. `metiq_0.1.0-alpha.1_amd64.deb`
and `metiq-0.1.0-alpha.1-1.x86_64.rpm`). Inside both packages, the version is
`0.1.0~alpha.1`, which sorts before `0.1.0`; desktop dependencies require that
exact native package version. Stable package names and versions are unchanged.
Archives, disk images and embedded release tags use the full tag; the macOS
bundle version fields use the numeric core.

Stable tags require all 16 platform assets. GitHub prereleases can omit both
assets for a Darwin target whose build fails or is cancelled. Linux and Windows
remain required, as does signing success when signing is enabled. Prerelease
manifests list `missing_targets`; the release notes also identify any missing
targets. Prerelease `SHA256SUMS` covers the manifest and every published
platform asset (not itself).

To exercise the partial path without a tag or publication, dispatch the release
workflow with `omit_darwin_arm64=true`. This skips the ARM Mac build and uses
the synthetic `v0.0.0-alpha.0` identity. The manifest job should log
`Missing prerelease target: darwin-arm64` and upload `release-candidate`;
signing and publishing should both be skipped.

## 8.3 adapter boundary

Only the GitHub Release publish job has `contents: write`.
`workflow_dispatch` and local assembly never use signing credentials. On
protected tag pushes only, the repository
variable `METIQ_RELEASE_SIGNING_ENABLED=true` enables a separate job using the
`release-signing` environment. Configure that environment with release tag
restrictions and required reviewers before enabling it. Its inputs are the
tested unsigned build stages; it does not rebuild the executables. The job
only passes the relevant platform credential to the adapter step. Missing
credentials log a skip. A present credential with a missing adapter or an
adapter failure is a hard error, not a successful signature.

8.3 supplies the executable behavior behind these shell adapters under
`scripts/release/hooks/` and defines the opaque secret format for each:

| Environment secret | Adapter arguments and responsibility |
| --- | --- |
| `METIQ_MAC_SIGN_CREDENTIALS` | `macos-sign.sh BIN_DIR APP_PATH`: sign standalone helpers, copy the signed bytes into `Contents/Helpers`, sign and verify the app inside-out with Developer ID and the necessary entitlements. Use a disposable signing keychain on the runner. |
| `METIQ_MAC_NOTARY_CREDENTIALS` | `macos-notarize.sh DMG`: after Developer ID signing and image creation, submit, require acceptance, staple and validate the final image. |
| `METIQ_WINDOWS_SIGN_CREDENTIALS` | `windows-sign.sh METIQ_EXE METIQD_EXE`: apply and verify Authenticode in place before ZIP creation. This adapter runs on Linux; use a compatible tool/service or move the signing lane to Windows in 8.3. |

Release-manifest signatures cover all platforms, including Linux. The release
owner, key provisioning, signed manifest, appcast and signed update path remain
8.3/8.4 work. GitHub Releases can publish unsigned assets; `SHA256SUMS` detects
byte mismatches but is not a signature.

## Nix release candidates (GRASP CI)

Nix owns the build graph. On `x86_64-linux`, `nix build --no-link .#release-go`
builds six `metiq-<tag>-<os>-<arch>` archives (Linux and Darwin `.tar.gz`,
Windows `.zip`; amd64 and arm64 each), four
`metiq-<tag>-image-<default|slim>-linux-<amd64|arm64>.tar.gz` Docker-loadable
archives, and a `SHA256SUMS` covering all ten files. The individual outputs are
`go-<os>-<arch>`, `archive-<os>-<arch>`, and
`image-<default|slim>-linux-<arch>`. On Linux and Darwin, native `default`
contains both executables; `metiq` and `metiqd` expose them separately. The Go archive contract is unchanged; for the native
macOS producer use the tarballs alongside the DMGs from the same run.

`nix flake check -L` on x86_64 Linux runs the offline Go vet/unit checks, compares
all 16 named assets against the Python 8.2 release matrix, runs headless Meson
tests, executes both extracted
Linux amd64 binaries to check their stamps, and checks the executable format and
architecture of both binaries in each archive. Use a Nix runner with sandboxing
enabled for network isolation. The exact pinned Go version is checked against
`go.mod` at evaluation. On dependency updates, rebuild `.#go-vendor` with a
temporary fake hash and replace it with the reported hash before committing.

The default tag is `v0.0.0` (dry run). To build for a stable tag, run from the
repository root at the committed tag:

```sh
tag=v1.2.3
test -z "$(git status --porcelain)" &&
test "$(git rev-parse "refs/tags/$tag^{commit}")" = "$(git rev-parse HEAD)" &&
nix build --no-link --impure --expr "
  (builtins.getFlake (\"git+file://\" + toString ./.)).packages.x86_64-linux.release-go.override {
    releaseTag = \"$tag\";
  }"
```

The override only supplies the tag; Nix supplies the commit and archive epoch
from the Git flake. The override rejects a dirty Git flake or a source without
`self.rev`. The Git preflight additionally checks untracked files (outside the
Nix Git snapshot) and confirms the tag points at HEAD. Do not use a `path:`
flake reference for a tagged release.

The images use pinned Nix runtime packages rather than Debian bookworm and apt.
Both include the baseline command-line tools, Go Task, the bundled skills, the
same entrypoint, and the root-to-`metiq` (UID/GID 1000) drop via `gosu`. Default
includes extra general-purpose shell tools; slim omits them. Package builds and
versions differ from Debian (including Go Task 3.48.0 instead of 3.50.0),
Git uses the minimal build, and Dockerfile opt-in
Python/Node/browser/Docker layers and arbitrary apt packages are not included.
The ARM image uses ARM runtime packages from the Nix binary cache when built on
x86_64; a cache miss requires an ARM builder for those packages. The Go
executables themselves are always built by the x86_64 builder for all targets.

### Native producers

`nix eval --json .#releaseAssetMatrix` lists the 16 release names and their
producer (or why the entry is unimplemented). OCI images are separate from 8.2.

- `nix build .#metiq-desktop` builds the wrapped x86_64 Linux GTK4/libadwaita
  app for Nix users. The `desktop` flake check runs the Meson suite headless
  with vendored Go modules. It consumes nostrc's `nostrc-relay` package.
- `nix build .#release-deb .#release-rpm` yields two packages per format:
  `metiq` (static CLI and daemon) and `metiq-desktop`. These jobs use
  `vmTools.runInLinuxImage` with nixpkgs' pinned Ubuntu 24.04 and Fedora 43
  package snapshots. The same packaging script runs inside each distro,
  rebuilding nostrc statically and linking the desktop against distro GTK
  and GLib, not Nix libraries. The release-tag override works as for
  `release-go`. Both image preparation and package builds need usable KVM;
  the Firecracker provider needs KVM **inside the build guest** (host KVM
  alone is not sufficient). Evaluate only on Docker Desktop. ARM64 distro
  assets are declared but not implemented; there is no aarch64-linux provider.
- The GRASP `release-cli` output packages the static Linux amd64 CLI and daemon
  as .deb/.rpm without KVM. The optional desktop distro workflow still needs
  KVM as described above.
- The effectful `release-macos` command takes the stamped Darwin executables
  from the Linux job's verified Blossom inputs and uses the guest's full Xcode
  to build the arm64 and amd64 Swift apps. Both disk images and tarballs go
  into `$NGIT_CI_OUTPUT_DIR/macos`. Verification checks each bundle's stamps,
  slices and archived helpers, executing helpers only for the native slice.
  No signing or notarization.

See the [GRASP release runbook](../../docs/release/grasp-ci.md) for provider
requirements and the pure stable-tag mechanism used by these workflows.

The nostrc lock was generated from the local Git commit
`a69c848d4c09187daa216c010d587ed0c39cee93` including submodules. The
checked-in input and lock point to HTTPS at the same revision and NAR hash.
CI can fetch it once that commit is published on the nostrc remote. Until
then, local Nix verification can use `--no-write-lock-file --override-input
nostrc 'git+file:///absolute/path/to/nostrc?rev=a69c848d4c09187daa216c010d587ed0c39cee93&submodules=1'`.
