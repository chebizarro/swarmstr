# Phase 5.2 — NIP support dispositions

Checked against NIPs `5478be7` (upstream through `6de9d24`) and the [kind registry](https://github.com/nostr-protocol/registry-of-kinds/blob/c3fb60fe13e9015f118f1f8df20c527cc51f9075/schema.yaml), not the old README. Implemented means the stated Metiq surface has callers and tests, not full coverage of every optional role or live interoperability. Excluded rows identify the product or wiring boundary rather than treating library constants as implementation.

| NIP | Disposition | Caller and protocol evidence or exclusion reason |
|---|---|---|
| 09 | Implemented: deletion requests | Daemon registers `toolbuiltin.RegisterNIPTools`; `nostr_delete` / `nostr_event_delete` sign kind 5 with `e` targets and observe relay OK. `TestNIP09DeleteRequestWire` proves a signed owner request and removal on an in-process relay; relay acceptance is not global deletion. Existing daemon message actions and runtime NIP-17 have separate deletion paths. Generic address-target `a` and feed-wide redaction are not claimed for this tool. |
| 10 | Implemented: event thread decoding | `cmd/metiqd/nostr_inbound_meta.go` calls `nostrmeta.Build`, reaching `ParseThreadRefs` in `internal/nostr/metadata`; `TestParseNip10ThreadRefs` covers marked and positional `e` tags. Existing group outbound code builds marked `root`/`reply` references; generic kind-1 reply publishing is not claimed by 5.2 (the general comment tool emits NIP-22). |
| 18 | Excluded | No dedicated kind-6/16 repost writer/reader flow found. A `q` tag or NIP-21 reference on an ordinary event is not a repost; no operator repost workflow in this lane. |
| 25 | Implemented: reactions | `nostr_react` registers in `RegisterNIPTools`; `cmd/metiqd/message_action_nostr.go` and `internal/gateway/channels/outbound.go` emit kind 7; daemon inbox renders it. `TestBuildNIP29ReactionEvent` covers wire tags; `TestRenderInboundBlockReactionMinimal` covers ingress presentation. Not an assertion of NIP-25 external-content reactions. |
| 29 | Implemented: scoped group channel; expansion excluded | Daemon creates NIP-29 group channels and `control_rpc_conversations.go` exposes joined channels. `TestNIP29GroupChannelSendReturnsRelayRejection`, `TestNIP29GroupChannel_rejectsInvalidOrWrongGroupEvents` and `TestNIP29GroupChannel_reconnectsAfterStreamClosureAndDedupesReplay` cover ACK, validation, and replay on the existing integration. This does not qualify group management or the full NIP; broader group work stays excluded without its own scope and conformance suite. |
| 39 | Excluded: low-priority profile proof verification | Agent profile fetch/publisher handle kind 0 and NIP-05, not verification of kind-10011 `i` claims. Pinned spec uses shared proof text with legacy text compatibility; Bluesky proof is a post record key, Discord is a guild/channel/message locator requiring reader access. An unverified claim or inaccessible proof must not become identity/authorization evidence. No proof-fetch or claim publisher added. |
| 47 | Implemented: NWC wallet client | `cmd/metiqd/lightning_nwc.go` constructs `lightning.NewNWCClient` and registers `nwc_*`; `lightning_runtime.go` uses it as payer. `internal/lightning/nwc.go` handles verified kind-13194 info, request/response bindings and notification subscriptions. `TestNWCEncryptedPayRequestAndVerifiedResponse`, `TestNWCInfoDiscoveryParsesCurrentWireFormat`, `TestNWCRequestUsesNegotiatedLegacyNIP04WireFormat` and `TestNWCNotificationSubscriptionUsesNegotiatedKindAndDecrypts` cover protocol paths. No new client or wallet service. |
| 68 | Excluded: picture feed | NIP-92 `imeta` and attachment parsing exist, but kind-20 photo timeline/publisher is not wired; attachment rendering is not a NIP-68 product. |
| 69 | Excluded: marketplace | No kind-38383 order workflow; payment tool support is not order matching, state, or settlement. |
| 71 | Excluded: video feed | General video attachments do not implement regular 21/22 or addressable 34235/34236 video publishing/discovery. No dedicated video surface. |
| 72 | Excluded: moderated public communities | Kind-10004 list support or NIP-29 group channels are not the kind-34550 definition/kind-4550 approval flow. No scoped community moderator integration. |
| B7 | Implemented: operator Blossom tools; automatic media fallback excluded | Daemon configures `RegisterBlossomTools`, which calls `blossom.NewClient` for explicit upload/download/list/delete/mirror. `TestUpload_Success` and `TestDownload_HashMismatch` exercise HTTP authorization and integrity behavior. `internal/blossom/discovery.go` separately has scoped, validated kind-10063 discovery and `FallbackURLs` with `TestDiscoverServerListUsesScopedFilterAndLatestReplaceableEvent` and `TestFallbackURLsRetainHashAndExtension`. Those helpers have no production media-ingress caller; don't claim automatic fallback without a media-fetch policy and call path. |
| C7 | Implemented: chat send/fetch and configured channel | `cmd/metiqd/main.go` registers `nostr_chat_send/fetch` and constructs `channels.NewChatChannel` for configured chat. `TestNIPC7QuoteReplyWire` covers the existing tool's signed kind-9 quote reply. Channel ID/root/dedupe tests are in `internal/gateway/channels/chat_test.go`; not a multi-client conformance claim. |
| EE | Excluded | No MLS group epoch/key-package/welcome implementation. Existing NIP-17 wrapping, NIP-29 and Concord group transport do not imply MLS conformance. Requires a separately scoped integration and conformance suite. |

NIP-82 kinds 32267, 30063, 3063, 30267, 30509 and 10067 were checked against the kind registry. Publishing remains 8.3; evaluation for plugin/skill distribution remains 4.5. No change to 5.3 or to the future 6.4 rumor kinds.


## Memory graph dispositions

See the [changed wire matrix](changed-nip-matrix.md#memory-graph-wire-additions)
for implementation and fixture references.

| NIP / method | Metiq memory disposition |
|---|---|
| NIP-AE | Implemented for single-owner graph replication: kind-30174 heads and `core`, with the Metiq encrypted companion log for application history. |
| NIP-AB | Implemented for encrypted local key copy with bilateral code confirmation. Not used for managed signer connections or gateway login. |
| NIP-46 `nip44_derive` | Memory client, key-holder integration and fixture signer only. Production signer support is external; no agent key or conversation key is handed to the client. |
| NIP-77 | Implemented for authenticated memory reconciliation when available. EOSE-driven fallback and explicit incomplete health are supported; not a guarantee of complete backfill on arbitrary relays. |
| NIP-70 | Required on graph replication relays; heads and companion operations are protected. The protected tag is not encryption. |
| NIP-09 | Implemented for graph sync relay deletion requests by event ID, separate from legacy session-projection address deletion. Application revocation and local lifecycle guards, not relay acknowledgments, govern local admission. |
