# Metiq for macOS

Build the native developer bundle with `bash apps/macos/build-app.sh` from the
repo root, then `open "$PWD/apps/macos/.build/Metiq.app"`. It connects to an
existing local gateway v4 daemon; no installer or service is started. The
[manual checklist](../../docs/clients/macos-app-manual-checklist.md) describes
safe test setup and the unsigned bundle's limits. `macos-native` builds the
bundle and runs the executable's isolated pairing and streaming smoke test.

## MetiqKit

SwiftPM library for the [gateway v4 contract](../../docs/protocols/gateway-v4-client-contract.md), macOS 15+, Swift 6. The app does not link Go. Production dependencies are Foundation (`URLSessionWebSocketTask`), CryptoKit (Ed25519 and SHA-256), and Security (Data Protection Keychain). The device key is not a Nostr signer. No third-party packages or Secure Enclave support are required.

## MetiqIdentity

Settings shows the Nostr operator `npub` separately from the gateway's Ed25519
fingerprint. Pair with an explicitly reviewed `bunker://` link, or generate a
one-time `nostrconnect://` QR for a selected relay. The app stores the disposable
NIP-46 client key and the pinned public identity/relay binding in its own profile
Keychain item. It does not import the user's Nostr private key, store the QR or
bunker secret, or copy the gateway device key into Nostr. Disconnect and rotation
remove local custody; revoke stale connections in the signer separately.

`MetiqIdentity` uses the same system CryptoKit/Security approach for SHA-256,
HKDF, HMAC and randomness. CryptoKit has neither secp256k1 Schnorr/ECDH nor
raw counter-zero ChaCha20. For those operations the package pins [swift-secp256k1
0.21.1](https://github.com/21-DOT-DEV/swift-secp256k1/tree/0.21.1)'s source-built
Bitcoin Core `libsecp256k1` product and [CryptoSwift
1.8.4](https://github.com/krzyzanowskim/CryptoSwift/tree/1.8.4) for ChaCha20 only.
No Go runtime or binary SDK is linked. See [notices](ThirdPartyNotices.txt).
NIP-44 messages use the daemon-compatible 65,535-byte plaintext cap.

A successful `get_public_key` or verified test signature confirms that operation,
not a blanket permission grant. Metiq does not publish the signed test note.
Transport retries do not replay an unconfirmed request. Relay lists are taken
from the operator-reviewed link or relay field; signer-directed relay switching
and signer-side revocation are not automated in this build. macOS relay-chat
remains excluded.

## App integration

- Create a `DeviceVault` per profile and principal. Call `createKey()` only after user consent. `KeychainDeviceVault` is for the signed app and its Keychain access group; `MemoryDeviceVault` is for tests. `GatewayOptions` defaults to reading the vault device token on each dial; supply a credential callback for explicit shared-token or setup-code use. Bootstrap admission is not returned to the caller until the replacement token is stored. Do not reuse the bootstrap callback for reconnect.
- Use `GatewayConnection.withConnection` for a scoped connection or `dial` and `await close()` for app-owned lifetimes. Each connection pins `[4,4]`, and `grant` exposes the daemon's version, methods, events and actual privileges. The app owns any minimum-daemon release policy. `call` accepts canonical `JSONValue` parameters and checks advertised methods and scope. The daemon remains the authorization authority. Unknown optional fields are compatible; omitted payload and explicit `.null` stay distinct.
- `subscribe` installs a bounded single-consumer `AsyncThrowingStream<GatewayEvent, Error>` before asking the server to subscribe. Each push is tagged with the connection's `generation`. Canceling the stream consumer closes its generation. Buffer overflow, malformed frames and unexpected response IDs invalidate the connection; watch `waitForClose()`/`closeReason` and resync rather than applying buffered events from a failed generation. A canceled RPC discards the waiter, not server work. `indeterminate` means a request may have reached the server; never replay a mutation on reconnect.
- `reconnect` backs off only after transient transport/deadline failures. Treat it as a new generation: subscribe before reconciling `chatHistory` and `exec.approval.list`. `ChatPreview` handles one provisional run and rejects stale generations/sequence numbers; `ChatHistory.reconciling` applies a full or delta read to a same-session snapshot. Keep history cursors within the same trusted profile; without a snapshot watermark, use buffered notifications as invalidations. Endpoint/session selection and `@MainActor` UI fencing remain the app's responsibility.
- Cleartext `ws` is loopback-only; `wss` uses system TLS validation. This package derives FIPS addresses for the shared vectors but does not implement FIPS routing, DNS verification or a peer-bound FIPS transport.

## Verification

Run `swift test` here for codecs, signing and FIPS derivation vectors, and read models. The Go signatures in the vectors are deterministic; the Swift tests pin the same preimage/key/ID and verify both the fixture signatures and those generated by CryptoKit, which can randomize signing.

From the repo root, `bash scripts/client-conformance.sh swift` runs those tests, drives the shared JSONL traces over real loopback WebSockets, checks cancellation with a late response, and runs `MetiqConformance` against the same isolated built `metiqd` fixture as the Go runner. Swift rejects a v3 hello on both sockets of the skew trace; the successful legacy negotiation belongs to the Go CLI. The live gate uses a temporary profile, `secret_backend: {type: none}`, a fixture relay, a local SSE provider, and only memory vaults. It does not test login Keychain access, public relays, FIPS reachability, or a previous-release `metiqd`.

### Encrypted desktop cache

Use Swift 6.1 or newer. SwiftPM resolves Zetetic's GRDB 7.12.1 fork and the
official SQLCipher 4.14.0 framework (SQLite 3.51.3); `build-app.sh` embeds it
in the app. The namespace key is held in the Data Protection Keychain.
See [the desktop store notes](../../docs/clients/desktop-store.md).

### Native terminal

The Workspace terminal uses the SwiftTerm CoreText view and a dedicated
gateway connection. An authorized administrator can opt in at pairing
(default off); a remote setup code must grant the requested scopes.
Swift Build toolchains that compile package Metal resources require
Xcode's Metal Toolchain even though Metiq does not enable Metal rendering.
On development hosts without that optional toolchain, SwiftPM's native
backend can build and test the CoreText path with
`swift test --build-system native`.
