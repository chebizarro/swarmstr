# Signed Metiq releases

The release owner is Biz. The official HTTPS bootstrap is the rendered
`install.sh` or `install.ps1` attached to a signed release in
[chebizarro/swarmstr](https://github.com/chebizarro/swarmstr/releases).
For tagged releases, get the bootstrap from the tagged release page; the
stable bootstrap URL only starts working after the first signed stable release.
Use a copy from that channel or independently verify the bootstrap. A payload
signature cannot establish trust in modified installer text. A mirror can
supply release bytes but cannot supply or replace pins.

The Unix installer requires Bash, Python 3, curl and OpenSSL. It invokes
`openssl dgst -sha256 -verify` on the detached binary signature before using
the manifest. Windows uses PowerShell 7.4+ and the same .NET RSA verifier
source embedded in the native app and rendered into the installer. Go release
tooling uses the standard library verifier. None trusts `SHA256SUMS` as install
authority.

## Format and policy

`manifest.json` is UTF-8 JSON. Schema 1 has exactly `schema_version`, `tag`,
`commit` (full Git commit), and `artifacts`. Every artifact has `name`, `os`,
`arch`, `component`, `size` (bytes), and `sha256` (lowercase hex).
`manifest.json.sig` is a raw RSA PKCS#1 v1.5/SHA-256 signature over the exact
manifest bytes. Do not reformat the JSON before verifying. For example, with
an independently obtained release public key:

```sh
openssl dgst -sha256 -verify release-public.pem \
  -signature manifest.json.sig manifest.json
```

Signature verification is only the first step: require the requested tag
(and the checked-out commit at publication), a matching asset for the selected
target, unique safe asset names, and matching file types, lengths and hashes.
The publisher also requires the entire release matrix and no extra payloads.
Installers refuse older versions at the destination and stop on an unknown
installed version rather than guessing. Discovery via the GitHub API is not
an install authorization. NIP-82 publication is not enabled.

The 8.4 updater uses `internal/releasetrust` for the same pinned verification
and downgrade policy. Rollback is local only: it uses a retained generation
named in protected installation state, reverifies its bytes, and checks the
local rollback policy. Network releases cannot request a downgrade.

## Owner provisioning

Fill in `internal/releasetrust/release-identity.json` **before the first
signed release**. This is the one repository identity and trust-root source.

- `rsa_public_keys`: one or more PEM SubjectPublicKeyInfo RSA public keys
  (`BEGIN PUBLIC KEY`, at least 2048 bits). Never commit private keys.
- `sparkle_public_key`: standard padded base64 of the raw 32-byte Ed25519
  public key, not PEM or DER. It must match the Sparkle signing secret.
- `macos_team_id`: the 10-character Developer ID Application team ID.
  `macos_helper_identifier_prefix` is the shared code identifier prefix;
  the helper names are appended to it by the signer and verifier.
- `windows_signer_sha256`: one or more hex SHA-256 fingerprints of allowed
  Authenticode leaf certificates (DER bytes). Provision the pins before use;
  neither desktop trusts the signer of its own running executable as a pin.

Use the GitHub **release-signing** environment, restricted to protected
`v*` tags and release-owner approval. Set the repository variable
`METIQ_RELEASE_SIGNING_ENABLED=true`. Provision these environment secrets:

| Secret | Required value |
| --- | --- |
| `METIQ_RELEASE_RSA_PRIVATE_KEY` | Unencrypted RSA private-key PEM matching one RSA pin. |
| `METIQ_SPARKLE_PRIVATE_KEY` | Unencrypted Ed25519 PKCS#8 private-key PEM matching the Sparkle pin. This is a standard Ed25519 key, not a Sparkle Keychain/export blob. |
| `METIQ_MAC_SIGN_CREDENTIALS` | JSON with `pkcs12_base64` (Developer ID Application certificate/private key and chain) and `password`. |
| `METIQ_MAC_NOTARY_CREDENTIALS` | JSON with `api_key_pem` (App Store Connect team API key), `key_id` and `issuer_id` authorized for notarization. |
| `METIQ_WINDOWS_SIGN_CREDENTIALS` | JSON with `pkcs12_base64` (Authenticode certificate/private key and chain trusted by the signing runner) and `password`. The current adapter uses an exportable PKCS#12 and a trusted RFC 3161 timestamp; hardware/cloud signers need an owner-approved adapter. |

macOS is outside the release gate by default because hosted macOS runners are
rate limited and routinely cancelled. While the repository variable
`METIQ_RELEASE_MACOS` is unset, the producer skips the darwin builds and
installer lanes and omits darwin from the release matrix and manifest
(`RELEASE_OMIT_OS=darwin`), and no Sparkle feed is generated; the
`METIQ_MAC_*` and `METIQ_SPARKLE_PRIVATE_KEY` secrets are unused. Set
`METIQ_RELEASE_MACOS=true` once another macOS CI/CD path is available.

Unsigned Linux prereleases: while `METIQ_RELEASE_SIGNING_ENABLED` is not
`true`, a protected prerelease tag (`vX.Y.Z-alpha.N`, `-beta.N` or `-rc.N`)
runs the full release tests, builds and Linux/Windows installer lanes, then
publishes only the Linux `.deb`/`.rpm` packages and CLI tarballs as a GitHub
prerelease marked unsigned, with `manifest.unsigned.json` and `SHA256SUMS`
(`RELEASE_OMIT_OS=darwin,windows`). There is no signed manifest, so `metiq
update` and the pinned bootstraps reject these builds by design. Stable tags
fail without signing.

RSA rotation: distribute an overlap release pinned to both old and new keys,
signed by the old key. Switch signing only after clients have the overlap
build. Retire the old key in a later release. Sparkle embeds one key per
bundle; follow [Sparkle's key rotation guidance](https://sparkle-project.org/documentation/#3-securing-updates)
and keep the Developer ID identity unchanged during that transition.

Tagged release builds fail without both pins. Development and unsigned
workflow rehearsals do not publish and do not use signing secrets. The
release workflow signs and notarizes platform payloads first, then signs the
manifest and creates one Sparkle feed per Mac architecture. The
`sparkle:edSignature` signs the final DMG bytes, not the RSS text. Sparkle on
macOS verifies the enclosure before extraction. The app and its DMG are
stapled separately so the app retains its ticket outside the image.
The Windows producer signs the MSIX with the pinned Authenticode identity and
publishes an architecture-matched `.appinstaller` feed alongside it. Install
through the feed to get App Installer updates; a standalone MSIX does not
register an update source. Keep the certificate subject stable to preserve
the package family. A signed helper manifest inside the MSIX lets the desktop
install or refresh the per-user pair offline. The signed candidate is reverified
after artifact transfer; only a draft whose uploaded assets match all
verified local bytes is promoted. Prereleases are never marked latest.

## Per-user CLI installations and updates

The bootstrap verifies the release manifest and the target archive before
executing anything from it. The verified CLI verifies the same files with its
compiled release pins and stages the two executables under the installation
prefix. Both stable paths in `<prefix>/bin` select the same generation.
Unix uses symlinks; Windows uses executable launchers and a single replaced
pointer file, without requiring permission to create symlinks. The default
prefix is `~/.local`. The installers do not elevate or edit PATH.

Use `metiq update` on a managed installation. `--tag` selects an exact
release; `--base-url` requires an exact tag and an HTTPS mirror. The mirror
cannot replace pins. OS packages instead update through their package manager.
Use `metiq update rollback` to reverify and restore the retained older helper
pair, preserving the configuration and service registration. It accepts no
download tag or mirror. It does not downgrade the desktop application.
`metiq update status` is advisory and does not install. An authenticated
gateway admin can run `metiq update hold on` or `metiq update hold off` (add
gateway flags before the value when needed). The `update.hold` request is
`{"held": true}` or `{"held": false}`; its result reports the committed value.
The per-user `.metiq/update.hold` policy affects every prefix for that OS
user and is checked again at activation.

A previously running service registered against the stable launcher is
stopped before activation and restarted and checked afterwards. The installer
reverifies the old generation before rolling back and does not change its
state directory. Unattended installation creates no identity and leaves an
unconfigured daemon stopped. Interactive CLI setup uses `metiq onboard`;
Mac desktop setup uses the existing setup handoff. Existing unmanaged CLI
files must be moved aside explicitly. Do not point a Windows SCM registration
at the per-user launcher; the installer manages Windows per-user tasks, not
machine-owned SCM registrations.

`metiq uninstall` removes the managed generation paths and its matching
service registration, leaving bootstrap, config, secrets, sessions, and
unrelated files. On Windows invoke uninstall from an external copy of the
verified CLI if the installed executable is locked. The per-prefix lock file
stays in place to preserve serialization. A first-run Mac app verifies the
bundle helpers, then requests self-install into the same per-user layout.
A newer active generation is not replaced by an older app's helpers.
