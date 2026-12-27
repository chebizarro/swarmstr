# NIP-AE interoperability fixtures

Public test keys only. Never use them in production.

- `derivation-vectors.json` is an unmodified copy of `schemas/memory/derivation-vectors.json` from [cascadia-nips](https://git.sharegap.net/cascadia/cascadia-nips), commit `bff3ae94c5ba6ea0a3f5d8b1a721c67c6294f63f` (NIP-CAS-0012).
- `buzz-events.json` transcribes the four signed events, exact plaintexts and NIP-44 nonces in the Reference test vectors of `docs/nips/NIP-AE.md` from [block/buzz](https://github.com/block/buzz), commit `d7270330ee26aecb411b080976a5e69a88818b2f`. This is fixture provenance only; the implementation tracks the latest draft.
