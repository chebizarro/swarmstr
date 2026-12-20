# Metiq Remote Chat v1

**Revision:** 1. This freezes the v1 wire contract for fixtures. The kind numbers below are provisional until reserved by Cascadia; production startup and interoperability are disabled until then. Full remote control uses authenticated gateway WebSocket, not a relay fallback.

## Cascadia registry proposal

| Proposed kind | Registry name | Family and semantics |
|---:|---|---|
| 1450 | `CAS_METIQ_REMOTE_CHAT_INPUT` | `metiq-remote-chat-v1`; regular, unsigned application rumor; client → daemon |
| 1451 | `CAS_METIQ_REMOTE_CHAT_RUN` | `metiq-remote-chat-v1`; regular, unsigned application rumor; daemon → client |

Register both in the external `cascadia-nips` event-family registry and regenerate its consumers. Neither is published directly. No reuse of Groundhog 1200–1202 and no public activity projection. These numbers were checked against the [Nostr registry-of-kinds at `c3fb60f`](https://github.com/nostr-protocol/registry-of-kinds/blob/c3fb60fe13e9015f118f1f8df20c527cc51f9075/schema.yaml) and the local Cascadia event-family registry at `7091c8f`; these checks do not reserve the numbers. Constants and the startup registration gate live in `internal/nostr/runtime/remote_chat.go`.

## Envelope and trust

Both directions use a stored NIP-59 kind-1059 gift wrap, with a kind-13 seal and a NIP-44 encrypted, unsigned rumor. The outer event and rumor each have exactly one tag, `["p","<recipient lowercase hex pubkey>"]`. The seal has no tags. The seal signer must be the exact original rumor pubkey; verify both signed IDs and signatures, and verify the unsigned rumor ID without rewriting it. Do not accept unsigned/unauthenticated outer messages, kind 21059, a mismatched recipient, or an ordinary NIP-17 DM as relay chat. All fields below are encrypted inside the rumor content. Relay operators still see routing metadata and the authenticated relay principal; this is not a metadata-privacy promise.

Signed discovery is a routing hint only. A client pins its expected daemon pubkey independently and verifies the seal against it. The daemon maps the authenticated client pubkey and session reference to an explicit, local grant for a durable owner subject. It resolves an existing session and checks exact ownership (sharing owner if present, otherwise placement owner). Public/shared visibility, admin-like targets, discovery, DM allowlists and ordinary relay AUTH do not grant chat access. Unauthorized, expired or malformed inputs receive no response or receipt. No relay message can create grants or a session.

## Payloads

Rumor `content` is a UTF-8 JSON object. Fields listed below are required; duplicate fields, extra fields, `null`, and other versions are invalid. JSON field order is not significant. `v` is an integer equal to `1`. `message_id`, `session` and `run_id` are case-sensitive ASCII strings of 1–128 bytes, using only letters, digits, `.`, `_`, `:` or `-`. The client generates a fresh `message_id` per intentional message; the daemon generates the `run_id` (UUID string). The `session` is the exact paired reference, not a session selector or a method name.

`chat_input` (1450):

```json
{"v":1,"message_id":"m01","session":"session-a","text":"hello"}
```

`text` must contain non-whitespace and is at most 4096 UTF-8 bytes. There are no attachment or command fields. `chat_run` (1451):

```json
{"v":1,"message_id":"m01","session":"session-a","run_id":"3bbe3557-7adc-455e-bf73-c58462a4d29a","seq":3,"state":"final","text":"hello back"}
```

`seq` is an integer from 1 through 9007199254740991, increasing within each run. Gaps are legal. `state` is v4 `status`, `delta`, `final`, `aborted`, or `error`. `text` is always present, may be empty, and is a complete replacement snapshot (a UTF-8 prefix bounded to 4096 bytes), not an append operation. `status` has empty text; `aborted` and `error` carry no internal diagnostics. A newer non-terminal snapshot replaces older text; the first verified terminal observed wins and later frames cannot reopen that run. A client must deduplicate and correlate by verified event ID, daemon pubkey, session, message ID, run ID and sequence; it must not interpret snapshots from unrelated runs as acceptance.

## Transport and limits

- Use approved `wss` relays only: intersect the recipient's latest verified kind-10002 NIP-65 inbox list (read or unmarked) with the local relay allowlist. Fetch metadata on approved relays, completing each bounded query on EOSE. NIP-11 must advertise 42 and 59, `auth_required: true`, and no payment requirement. Each connection must receive positive OK for its own challenge-bound AUTH before the first REQ/EVENT. Never retry a protected event on an unauthenticated connection. Check OK acceptance and text and preserve extended CLOSED reasons. A policy rejection is not turn acceptance. Reconnect on transport failure with exponential backoff, keeping the randomized history window; policy closures `restricted`, `blocked` and `invalid` stop that listener.
- Subscribe with kind 1059, exact `#p`, `since = now - 72h`, and a requested stored-event limit of 256 per relay. Arrival does not imply creation order. Accept seal and gift-wrap timestamps from `now - 72h` through `now + 5m`, and input rumor timestamps from `now - 24h` through `now + 5m`. The outer window accommodates up to 48h randomized backdating on top of the 24h input window. Bound application JSON at 26 KiB and incoming WebSocket messages at 256 KiB. EOSE is only a backfill-to-live transition; keep the REQ open until CLOSED, transport loss or shutdown.
- The daemon coalesces best-effort text deltas to at most one offer per 100 ms, dropping older unsent snapshots if needed. Output generation is bounded to two minutes and a 1024 output-token hint. Terminal delivery is independent of best-effort snapshots. Relay OK says only that the relay accepted that frame. A verified `chat_run` is evidence of daemon admission. No secrets, tools, approvals, node invocation, gateway requests, config mutation or privileged transcript context enter this path. A workflow requiring approval must move to a separately authorized gateway client; no implicit allow.

## Durable admission and recovery

The atomic unique ingress insert allocates the run before generation, keyed independently by inner rumor ID and by `(sender, session, message_id)`. Rewrapping or modifying a repeated message ID cannot create another turn during the replay window. The daemon retains receipts for seven days (pruned on startup or authorized ingress). Pending receipts survive restart and are never replayed automatically. The first terminal is persisted as the exact encrypted gift wrap on the receipt before publication; startup recovery republishes unpublished terminals for receipts accepted within the last 24h, after rechecking authorization. Recovery never regenerates an answer. The relay may keep kind-1059 events longer or drop them sooner; no relay retention guarantee is assumed. The receipt DB does not store input or output text in plaintext.

A client missing its terminal shows stale/unknown. It may reconcile via bounded encrypted history, or separately query authoritative gateway history if available and authorized. Never poll or resend a turn to learn its status.

## Fixtures

| Fixture | Trace and assertions |
|---|---|
| `TestRemoteChatDuplicateIngress` | Admit the first rumor, present the same ID and a fresh rumor ID with the same message ID while it runs. One model call. Mock a rejected terminal publication, reopen the real receipt DB and recover the same encrypted terminal event ID once; replay still creates no new run. |
| `TestRemoteChatEOSEIsNotTerminal` | AUTH → matching OK → scoped REQ → EOSE → EVENT with a forged rumor author → valid EVENT → CLOSED. Only the valid post-EOSE input is admitted to the callback; EOSE did not close the subscription. |
| `TestRemoteChatRecoveryLeavesAmbiguousRunPending` | Reopen the DB with an accepted receipt that has no terminal; neither startup recovery nor replay starts the run or manufactures a terminal. |
| `TestRemoteChatRejectsUnauthorizedSender` | An authenticated but unpaired sender, then a granted sender whose session owner changed: both rejected before any receipt or run. |
| `TestRemoteChatInputSchema` | Reject wrong version, duplicate field, `null`, unknown approval field. |
| `TestProtectedRelayAUTHAndExtendedCLOSED` | Exercise first protected EVENT after AUTH, separate EVENT OK, and `auth-required`, `restricted`, and `rate-limited` extended CLOSED with the reason parameter intact. |
| `TestProtectedRelayAUTHRejectionDoesNotReuseReadiness` | Positive AUTH on one connection does not authorize another; negative AUTH produces no ready connection or application frame. |

## Operator enablement

The daemon does not advertise relay chat today. When the registry gate is cleared, `METIQ_REMOTE_CHAT_CONFIG` points to an operator-controlled local JSON file, e.g. `{"relays":["wss://relay.example.test"],"grants":{"<client lowercase hex>":{"session-a":"operator-device"}}}`. The file accepts one to four approved relays and explicit grants; changing it requires restart. The daemon identity is the existing keyer. The chat-only path uses the configured environment provider without tool definitions, executors, or privileged context. The daemon writes `remote-chat-v1.sqlite` beside that file; protect the directory with the same access policy as other daemon state. Provisioning client grants and app-native client qualification are not relay operations.
