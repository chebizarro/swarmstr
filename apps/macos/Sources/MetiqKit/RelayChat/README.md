# Experimental macOS relay chat

Relay chat is **off by default**. For an unsigned private qualification build:

```sh
METIQ_EXPERIMENTAL_RELAY_CHAT=1 bash apps/macos/build-app.sh "$PWD/apps/macos/.build/qualification/Metiq.app"
```

Use a fresh output path. The flag enables the experimental window and the
non-fixture transport; it does not enable the daemon, reserve kinds 1450/1451,
or change any gateway authorization. Do not distribute this as a production
feature. The gateway stays independent; there is no plaintext or public-relay
fallback, relay-side session provisioning, or automatic message replay.

Pair an NIP-46 signer in Identity Settings, and grant `sign_event:22242`,
`sign_event:13`, `nip44_encrypt`, and `nip44_decrypt`. Existing bindings may need
approval in the signer or re-pairing. Metiq resumes and verifies the saved user
identity before connecting. The Keychain stores the signer binding and its
connection credential, **not** the user's Nostr signing key. The gateway's
Keychain-held Ed25519 device key is not a Nostr key. Relay chat uses the remote
signer for AUTH and seal signing, input encryption, and both incoming
decryptions; only the outgoing wrap uses an ephemeral local Schnorr key.

Open Experimental Relay Chat from the menu bar. Supply the independently
pinned daemon pubkey, the exact granted session reference and the explicit
private relay allowlist. NIP-11 eligibility and the latest verified, EOSE-complete
NIP-65 discovery select an inbox from that allowlist. This client uses one
selected inbox at a time; it does not fan out publications. A relay ACK is
not daemon admission. A verified run snapshot is admission, and the first
verified terminal is final. The UI keeps chat and turn correlations only in
memory; on disconnect an incomplete result is unknown, not retried.

## Verification and remaining qualification

`bash scripts/client-conformance.sh swift` runs the Swift tests and drives
`MetiqRelayChatFixture` through the **same Go loopback harness** that drives
Linux's C fixture. It checks challenge-specific AUTH (including negative ACK),
EOSE/history and live frames, relay OK, extended CLOSED, bounded REQ, duplicate
and forged runs, reconnect, NIP-11 rejection, and shutdown CLOSE. The exchange
uses Go's production wrapping and ingress validation, not a stock daemon or
the durable receipt store. The fixture key is in memory, loopback only, and not
in the app target. NIP-46 tests exercise the signer bridge on a separate local
mock. Neither suite touches the login Keychain or a public relay.

Before enabling in production:

- Reserve the kinds (`swarmstr-uzwv`) and enable them in the daemon with an
  explicit owner/session grant as in [the wire contract](../../../../../docs/protocols/metiq-remote-chat-v1.md).
- Complete 8.3 signing and notarization. Run the shared traces and verify the
  shipped, signed and notarized bundles on **both arm64 and x86_64**.
- On a private approved relay and disposable macOS account, pair and resume a
  real external signer, approve and deny the scoped operations, and verify no
  signing key is imported. Verify the disabled build has no chat entry point.
- In the enabled app, check edited/mismatched pins and session grants,
  negative relay ACK vs. verified admission, snapshot replacement, first
  terminal, disconnect/reconnect without replay, and cleanup on window close,
  profile switch, signer revocation, and app quit. Keep gateway chat separate.
