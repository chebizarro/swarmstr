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

The 8.4 updater can use `internal/releasetrust` and Windows
`ReleaseManifest.VerifyPinned` with `CheckUpgrade`. The explicit
`CheckLocalRollback` hooks are only for 8.4 to call after user authorization,
using a previously verified generation and its tag from protected local
state, after reverifying retained bytes. There is no network downgrade flag
or automatic activation/rollback implementation in this item.

## Owner provisioning

Fill in `internal/releasetrust/release-identity.json` **before the first
signed release**. This is the one repository identity and trust-root source.

- `rsa_public_keys`: one or more PEM SubjectPublicKeyInfo RSA public keys
  (`BEGIN PUBLIC KEY`, at least 2048 bits). Never commit private keys.
- `sparkle_public_key`: standard padded base64 of the raw 32-byte Ed25519
  public key, not PEM or DER. It must match the Sparkle signing secret.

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

RSA rotation: distribute an overlap release pinned to both old and new keys,
signed by the old key. Switch signing only after clients have the overlap
build. Retire the old key in a later release. Sparkle embeds one key per
bundle; follow [Sparkle's key rotation guidance](https://sparkle-project.org/documentation/#3-securing-updates)
and keep the Developer ID identity unchanged during that transition.

Tagged release builds fail without both pins. Development and unsigned
workflow rehearsals do not publish and do not use signing secrets. The
release workflow signs and notarizes platform payloads first, then signs the
manifest and creates one Sparkle feed per Mac architecture. The
`sparkle:edSignature` signs the final DMG bytes, not the RSS text. Feeds and
`SUPublicEDKey` are ready for the 8.4 Sparkle client integration; this item
does not install or activate an updater. The signed candidate is reverified
after artifact transfer; only a draft whose uploaded assets match all
verified local bytes is promoted. Prereleases are never marked latest.
