# Gateway v4 shared vectors

`device_auth_v3.json`, `fips_derivation.json` and `native_profile.json` cover
native gateway contracts. [`private_message.json`](private_message.json)
([schema](private_message.schema.json)) instead covers Nostr relay wire
interoperability. It does not carry gateway RPCs, tokens or outbox entries.

## Private message profiles

| Profile | Unsigned rumor | Consumer |
| --- | --- | --- |
| `nip17` | Standard kind 14, plain text and recipient `p` tag | Daemon DM path; desktop fixture primitives only |
| `chat_input` | Experimental kind 1450 with Metiq input JSON | Daemon relay-chat ingress |
| `chat_run` | Experimental kind 1451 with Metiq run JSON | Linux/macOS relay-chat ingress |

Both contracts use a signed kind 13 seal with empty tags, and a signed
kind 1059 gift wrap with a recipient `p` tag. These are single-recipient
examples, not rules for all NIP-17 rooms or sender backup copies. The
strict envelope checks bind the unsigned rumor author to the verified seal
signer. `reject_at` is empty for a valid message; otherwise it names the
invalid layer/field. The signature negatives preserve event IDs and all
ciphertexts still decrypt; the inner negatives have authenticated outer
layers except for the named defect.

**Public fixture keys only.** Top-level secrets are the sender and recipient
scalars; each case fixes the ephemeral scalar and the two 32-byte NIP-44
nonces, all in lowercase hex. `now` is the frozen validation clock;
`created_at` is recorded inside each event. `rumor_json` and `seal_json` are
the exact UTF-8 plaintext at each layer: do not parse and reserialize them
for ciphertext comparisons. NIP-01 IDs commit to the canonical event array,
not the property order of the wire objects.

Regenerate from the repository root:

```sh
METIQ_REGENERATE_PRIVATE_MESSAGE_VECTORS=1 go test ./internal/nostr/runtime -run '^TestPrivateMessageVectors$' -count=1
```

The ordinary Go test regenerates in memory, compares the complete file and
checks daemon receive/validation paths. Swift also reproduces both NIP-44
ciphertexts byte for byte with fixed nonces. Pinned nostrc exposes only
random-nonce encryption; the Linux Meson test instead asserts exact
plaintext bytes, event validity and production chat-run decoding. Neither
desktop test adds a NIP-17 messaging implementation.

The daemon's generic NIP-17 path differs from the strict relay-chat path:
`nip59.GiftUnwrap` replaces the wire rumor author with the verified seal
signer and recomputes its ID. The `nip17/rumor_author` case records that
normalization separately from strict-envelope rejection. No production
cryptographic behavior is changed by these fixtures.
