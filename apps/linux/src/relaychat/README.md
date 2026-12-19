# Native relay chat v1 (provisional)

`-Drelay_chat=enabled` builds `libmetiq-relay-chat.a` and its loopback suite.
It needs nostrc `nostr`, `nip44`, and `nip59` pkg-config modules (CI pins
`e56af6891c4337e0f78ed6327a5d5f6afefbe2de`). Use the static pkg-config closure
when linking an installed consumer. The gateway-only build does not need
nostrc. The production constructor fails closed until `swarmstr-uzwv` reserves
the kinds. Only the separate fixture executable exposes the loopback constructor.

This is a one-pairing, one-owner-context library. Give it the pinned daemon
pubkey and exact session reference, an explicit relay allowlist, and signer
callbacks for public event signing and NIP-44 encryption/decryption. The
library never holds the pairing's private key. The in-memory signer exists
only in the fixture executable. NIP-55L/NIP-46 backend adapters and user approval
UI are separate from this library. A blocking signer adapter must enforce its
own deadline; the interface does not yet provide async signer cancellation.

libsoup provides a bounded WebSocket on the GLib owning context (no redirects,
proxies or websocket compression); nostrc supplies canonical event validation,
Schnorr, NIP-44, and NIP-59 timestamp/ephemeral-key helpers. Explicitly composing
the seal and outer wrap keeps long-lived key custody behind the signer seam.
The client owns frame dispatch rather than letting generic pool readiness
stand in for positive ACK of this connection's AUTH. Only verified, EOSE-complete
NIP-65 discovery on NIP-11 eligible endpoints participates in initial selection.
Discovery and AUTH deadlines are failure bounds, never success signals.

The callbacks distinguish relay ACK from admission and report transport loss,
CLOSED (including its optional JSON parameter), and unresolved publications.
The caller should mark incomplete turns stale/unknown when disconnected. The
library does not replay turns. It correlates output to message IDs submitted
by the current instance, retains at most 1024 turns without evicting their
terminal decisions, and deduplicates recent verified outer and rumor IDs across
relays and reconnects. Persistence of message IDs across app restarts and UI
history reconciliation are not provided here.

The loopback suite scripts NIP-11, NIP-65, challenge-bound AUTH, EOSE, event ACKs,
extended CLOSED, duplicate events, reconnect, and explicit CLOSE on shutdown.
The exchange runs the production Go `RemoteChatTransport.ServeRelay` and
`WrapRun` methods with ephemeral fixture identity on the same local mock relay;
it does not start stock `metiqd` or qualify the receipt database, a real signer,
TLS deployment, or a public relay. The independent Go daemon tests cover
admission and receipt recovery.
