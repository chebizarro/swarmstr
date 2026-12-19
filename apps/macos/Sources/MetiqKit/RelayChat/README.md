# macOS relay chat: v1 exclusion

MetiqKit does not discover, advertise, connect to, or publish on the relay chat
transport in v1. The native v4 gateway remains available independently. There
is no fallback to plaintext DMs, a public relay, a local Go daemon, or an in-app
Go archive. Kinds 1450/1451 remain provisional pending `swarmstr-uzwv`.

The investigated first-choice dependency is Nostr Dev Kit `nostr-sdk-swift`
0.45.2 (UniFFI XCFramework; see the native-client investigation §8). Its custom
unsigned-event, gift-wrap and NIP-44 APIs are a better starting point than
using a NIP-17 DM helper or writing new primitives. That source inventory is
not qualification. In particular, no Swift test in this change proves a
NIP-46 signer can perform seal signing and both decryptions without exposing
the long-lived private key to the SDK, or that the XCFramework ships correctly
inside a signed, notarized application on arm64 and x86_64. CryptoKit and the
existing Ed25519 device identity are not Nostr Schnorr/NIP-44 substitutes.
Accordingly no relay-chat package is linked. The separate `MetiqIdentity`
target now covers NIP-46 pairing and a scoped `sign_event` permission check;
it does not qualify NIP-17 seal/unwrap custody or enable relay-chat discovery,
advertising, or delivery.

To lift the exclusion: pin the candidate and its binary checksum; verify
custom kinds and external custody (with opt-in local-key custody tested
separately); run the scoped NIP-11/65 discovery, challenge-specific AUTH,
positive/negative OK, extended CLOSED, EOSE/backfill, duplicate, cleanup, and
Go interoperability traces on both architectures; then verify signing and
notarization of the release bundle. Neither the Swift gateway CI matrix nor
the C relay fixtures qualify Swift relay chat. The v1 Swift CI job continues
to run gateway conformance on both architectures only.
