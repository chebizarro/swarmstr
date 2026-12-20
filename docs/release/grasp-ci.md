# Metiq releases on GRASP CI

GRASP produces unsigned release candidates and independently verifies signed
NIP-82 releases. It does not sign software, notarize DMGs, sign Nostr release
events, or promote an image to a registry. GitHub's
[release.yml](../../.github/workflows/release.yml) remains a parallel path. The
[legacy HiveCI release](../../.github/workflows/hiveci-release.yml) is
superseded for new GRASP releases; its Harbor/Bahia side effects are not part
of this workflow.

## Prerequisites

- Publish nostrc commit `a69c848d` and its pinned recursive submodules so the
  committed flake lock is fetchable on a fresh provider.
- Announce the metiq repo on the GRASP host via NIP-34 (kind 30617). Configure
  the repository relay hint so providers can read the exact 3063 events there;
  serve release artifacts on a Blossom server accessible to the owner and
  verification provider. Keep the blobs and signed result events available.
- From the announced repository, a confirmed maintainer runs
  `ngit ci request <coordinator-npub>`. Use coordinator/provider versions
  supporting `.grasp`, named individual artifact manifests, input selection
  and release context.
- Register an approved Firecracker x86_64-linux provider with enough disk and
  artifact capacity for two architectures' images and all archives. ARM
  runtime packages need cache coverage or an ARM builder on a cache miss. Register
  an approved Tart aarch64-darwin provider advertising
  `/configuration/full-xcode: true`; see ngit-ci
  [docs/deploy-macos.md](https://gitworkshop.dev/danconwaydev.com/ngit-ci/docs/deploy-macos.md).
  The macOS verifier inspects both slices but executes only native arm64
  helpers; qualify amd64 runtime behavior separately.
- Desktop .deb/.rpm are separate manual jobs in `release-desktop.yaml`.
  They require an offering advertising the opt-in
  `/configuration/guest/kvm: true` predicate and actual nested KVM available
  to Nix. No current Firecracker guest qualifies (swarmstr-ivy2). These jobs
  never gate Linux or aggregate results and their optional assets are not
  included in the core manifest. arm64 distro packages are not produced.
  Windows executables are cross-built only: no native provider, install or
  runtime qualification.

## Cut a release

1. With CI green and the workflows present in the intended commit, create and
   push the protected stable tag `vMAJOR.MINOR.PATCH`. The provider matches
   `v*` and the jobs reject everything outside the existing stable tag
   grammar (4/2/2 component digits at most, no leading zeroes). To run the same
   release manually, bind the signed ref explicitly:
   `ngit ci trigger --workflow .grasp/nix/workflows/release.yaml --ref refs/tags/<tag> <coordinator-npub> <tag>`.
   A manual request without a tag ref is not a release rehearsal.
2. Check `ngit ci status <commit> --json` and inspect the exact signed run.
   Require successful Linux, macOS and aggregate Job Results bound to the
   expected commit and ref. Linux produces the six target pairs of stamped
   executables, Linux/Windows archives, four container image tarballs and
   CLI .deb/.rpm. macOS uses the exact materialized Darwin executables for
   the corresponding archives and DMG helpers. The provider verifies and
   materializes the signed predecessor Blossom manifests before aggregate.
3. Download the aggregate's `manifest.unsigned.json` and `SHA256SUMS` from its
   artifact manifest (also exposed as public scalars); confirm tag, commit and
   hashes. Download the Linux result's **linux** and **darwin-raw** and the
   macOS result's **macos** artifact manifests (the JSON URL, not the payload).
   The 26-entry candidate inventory uses the unchanged schema_version 1
   (8.2/8.3 fields). The regular 16-file GitHub inventory is unchanged.
4. Produce local-only templates:

   ```sh
   python3 -B scripts/release/nostr-release-templates.py manifest.unsigned.json \
     linux.json darwin-raw.json macos.json \
     --app-id org.metiq.desktop --publisher '<owner-pubkey-hex>' \
     --repo '30617:<repo-pubkey>:metiq' > templates.json
   ```

   This emits a 32267 application template, 14 kind-3063 templates keyed by
   filename, and a draft 30063 release template. The owner public key is used
   in the release's application coordinate; no signing key is read. Only the raw standalone
   executables and DMGs are NIP-82 assets. Archives, images and distro packages
   are separate Blossom downloads: the owner can link the manifest in the
   release notes (`--notes`). Linux desktop NIP-82 publication would need an
   AppImage or Flatpak; Windows MSI is optional future work.
5. The release owner (DEC-OWNER swarmstr-j62i.49, not yet decided) reviews the
   identities and signs externally, for example with `nak event` and a NIP-46
   bunker. Use the same confirmed maintainer key for all three kinds and set
   the release timestamp when publishing. Publish the 32267 application and
   3063 assets first. Record the returned signed asset event IDs in a JSON
   object keyed by filename. Re-run the template command adding
   `--asset-ids signed-asset-ids.json`; review the exact 3063 references before
   signing and publishing the completed 30063 release. Never publish the
   first-pass 30063 draft without those references. Publish to the repository
   relays and check acceptance; do not put signing credentials in CI.
6. The stable 30063 publication starts `release-verify.yaml` with NIP-C1
   `o=release` context. Check the signed Workflow Result and successful
   verification job, matching the exact release revision and source commit.
   The verifier requests the frozen kind-3063 IDs on the repository's
   allocation-provided relay hints, checks their signatures and metadata,
   and compares hashes and sizes against the rebuilt executables. Verification
   uses separate executable derivations keyed by the frozen release event ID
   so it cannot reuse producer derivations. It downloads
   and hashes DMGs but does not rebuild them. DMG filesystem metadata, Xcode,
   signing/notarization, distro packaging and image builds are outside the
   reproducibility gate. The check does not qualify installers or runtime
   behavior on other platforms.

## Pure release identity

The run commands check that the clean checkout's HEAD equals the signed
`NGIT_CI_COMMIT_SHA`, then validate the tag from `NGIT_CI_REF`. A release
verification allocation has no Git ref: its stable `NGIT_CI_RELEASE_VERSION`
and signed commit replace that input. The shell constructs a locked
`git+file` flake reference with the exact commit and passes the validated tag
as a literal `.override { releaseTag = ...; }` argument to the producer
derivations. Pure evaluation does not read environment variables; the flake
checks the revision again. The macOS and metadata scripts need a local tag for
their existing identity check. If absent in the provider's no-tags clone,
the command binds it locally to the allocation commit; it refuses a conflicting
ref and never pushes it.

## Rollback

Before signing, discard a failed run's candidates. After publication, stop
promoting the bad version and direct users to a known-good verified release.
Have the owner follow repository policy for a signed correction or withdrawal;
do not silently move a published Git tag, rewrite content-addressed blobs or
assume deletion retracts cached events. NIP-C1 freezes the first admitted
revision at a release coordinate. Use a new stable version for corrected
source or assets; use `ngit ci rerun` on the exact old result only to retry
verification of that same frozen publication.
