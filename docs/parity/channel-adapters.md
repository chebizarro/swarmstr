# Channel adapter dispositions and conformance (2.5)

Comparison: OpenClaw `6462ce248aba93d1c858816d05a02969c28e2b1c`, from
`extensions/*/openclaw.plugin.json` and the extension READMEs at that commit.
Hermes uses the plan's unversioned source snapshot (`plugins/platforms` and
`gateway/platforms`). A planned disposition means a candidate, not a committed
delivery date. No disposition claims vendor interoperability.

## Upstream-only surfaces

| Upstream | Adapter | Disposition | Reason |
| --- | --- | --- | --- |
| OpenClaw | voice-call | Planned | Telephony (Twilio, Telnyx, Plivo) needs a provider webhook/auth model and a verified bidirectional audio lifecycle; Twilio SMS is not equivalent. |
| OpenClaw | zoom-meetings | Rejected | The browser-guest meeting worker is not a messaging adapter; no browser participant runtime in scope. |
| OpenClaw | teams-meetings | Rejected | Browser guest attendance, unlike the existing Teams Bot Framework text adapter, requires a separate meeting worker. |
| OpenClaw | slack-huddles | Rejected | Dedicated Slack user plus browser audio session is not the Slack Events API channel; do not automate a user session for count parity. |
| OpenClaw | facetime | Rejected | Experimental realtime voice depends on an OS/user call session; no supported daemon-side call API or credential model verified here. |
| OpenClaw | x | Planned | Public mentions/replies require verified API access and explicit public-post authorization, unlike private channel replies. |
| OpenClaw | tlon | Planned | Requires a verified Urbit ship/session credential model and inbound/outbound lifecycle fixtures. |
| OpenClaw, Hermes | a2a | Planned | External A2A task, discovery and auth semantics need a dedicated interoperability contract; Nostr ACP does not speak A2A v1.0. |
| OpenClaw | reef | Accepted deviation | Metiq has Nostr ACP and encrypted NIP-17 messaging for agent communication. Neither implements Reef relay enrollment, friendships or guard policy. |
| OpenClaw | google-meet | Rejected | Chrome/Twilio meeting participation adds a separate media runtime and operator-consent boundary, not a text adapter. |
| OpenClaw | imap | Accepted deviation | The email extension already covers IMAP mailbox receipt and SMTP replies; its IDLE fixture exercises EXISTS-driven delivery. Does not claim OpenClaw's isolated-session routing. |
| OpenClaw | session-share | Accepted deviation | Read-only remote publication of selected conversations is not a channel. Existing session history access is not remote sharing; no sharing protocol added. |
| OpenClaw | mcp-events | Planned | Event-to-automation bindings belong at the MCP integration boundary with explicit config and admission, not in a chat adapter. |
| OpenClaw | mcp-relay | Accepted deviation | Remote MCP connectivity is reviewed under 4.6; no OpenClaw relay compatibility claimed. |
| OpenClaw | nostr | Accepted deviation (native equivalent) | Metiq is Nostr-native and NIP-17-first; no duplicate NIP-04-specific plugin or plaintext downgrade. |
| OpenClaw | buzz | Planned | Buzz rooms require a verified service API and bot account model before an adapter can be admitted. |
| OpenClaw | clickclack | Planned | Requires verification of service-issued linking credentials, event scope and outbound delivery. |
| OpenClaw | raft | Rejected | CLI wake bridge semantics aren't a conversation channel. |
| OpenClaw | qa-channel | Rejected | Synthetic upstream QA transport; Metiq uses local contract fixtures instead. |
| Hermes | ntfy | Planned | Validate authenticated topic subscription and publishing, including private topic ACLs. |
| Hermes | simplex | Planned | Requires verified SimpleX CLI/sidecar event and send contracts and account ownership. |
| Hermes | webhook | Accepted deviation | Keep provider-specific authenticated routes and local gateway admission; do not expose generic inbound callbacks as a conversation channel. |
| Hermes | api_server | Accepted deviation | Metiq's authenticated gateway is the API boundary; no Hermes HTTP API compatibility claimed. |

OpenClaw's `imessage` uses a signed-in Mac with `imsg`; Metiq's `imessage`
kind delegates to BlueBubbles. OpenClaw's `whatsapp` is Web transport;
Metiq separates Business Cloud API (`whatsapp`) and the Web sidecar
(`whatsappweb`). Those are overlapping platforms, not missing adapters.

## Shared fixture coverage

`internal/extensions/conformtest` connects the actual SDK plugin, dispatches
scripted ingress through the registered webhook, WebSocket, byte stream, or
long-poll endpoint, and checks the normalized SDK envelope and the outbound
wire effects and errors. Stream fixtures send a replay followed by a distinct
message: delivery of the distinct message proves the adapter consumed the
replay, with no negative time wait. Close is checked against route removal,
peer EOF, IMAP DONE/LOGOUT, bridge stop, or cancellation of an outstanding
request as appropriate. All endpoints and credentials are fakes.

| Metiq adapter | Shared fixture status |
| --- | --- |
| Google Chat, LINE, MS Teams, Nextcloud Talk, Slack, Telegram, WhatsApp Business | Fixed message replay admission and covered the webhook lifecycle. Nextcloud also exposes its message ID on ingress. Telegram also tears down its remote webhook only once. |
| SMS | Pass; already deduplicated by message SID. |
| Synology Chat | Pass for text delivery and lifecycle; current normalized webhook has no native message ID, so dedup is not exercised. |
| BlueBubbles / iMessage | Fixed worker shutdown; both kinds run the Socket.IO seed/backfill, GUID replay and Tapback wire fixture. |
| Discord | Fixed gateway worker shutdown, replay by message ID, concurrent heartbeat writes, and typing rejection handling. No audio claim. |
| Email | Fixed UID fetch and Message-ID replay admission, RFC message/sender normalization, and IDLE worker shutdown; exercises SMTP send and threading. |
| Feishu | Fixed dedup by message ID rather than envelope ID and joins the credential worker on close. |
| IRC | Fixed worker shutdown; scripted registration, JOIN, PING/PONG and PRIVMSG. Base IRC has no guaranteed message ID; identical text is not a replay key. |
| Matrix | Fixed cancellation/join of outstanding sync, dedup by event ID and redaction of the reaction (not the target message). |
| Mattermost | Fixed post-ID dedup and worker shutdown. |
| QQ Bot | Fixed dispatch dedup and connection-scoped heartbeat shutdown. Typing is tested for c2c only; other target types are explicitly rejected. |
| Signal | Fixed replay admission by sender/timestamp and worker shutdown. Reply remains unadvertised. |
| Twitch | Fixed tagged message-ID replay, joined shutdown, exponential reconnects, synchronous send errors and sender-to-room routing. |
| WhatsApp Web | Fixed joined shutdown, failed-connect session cleanup and repeated reconnect backoff. The scripted sidecar verifies one start/stop, opaque reaction refs and group delivery. |
| Zalo OA | Fixed message-ID replay and credential worker shutdown. |
| Zalo Personal | Fixed joined shutdown and repeated reconnect backoff. Group conversations are not SDK threads. |
| Native Nostr channels | Outside the SDK extension suite; exercised separately in `internal/gateway/channels`. |

### Polling and qualification boundaries

- **Matrix** uses the homeserver's `/sync` long poll with `since` and the
  requested server timeout; it does not sleep between successful batches.
  The fixture verifies cursor progression and cancellation of the next request.
- **Email** fixtures use IMAP IDLE/EXISTS. An IMAP server that does not advertise
  IDLE can use SEARCH polling only with explicit opt-in. This fallback is not
  used by the conformance fixture.
- **BlueBubbles, Mattermost, Signal** prefer their stream. The legacy polling
  option requires explicit opt-in and a missing/unimplemented stream route
  (HTTP 404/501), not transient disconnects, throttling, or auth failures. The
  fixture uses the stream; the fallback gate has separate tests. Signal's
  legacy REST sidecar mode is separate from the JSON-RPC/WebSocket mode.
- **BlueBubbles** uses REST once to seed history and once per successful
  connection for catch-up; those reads are not periodic polls.

The stream fixtures also exercise typing and threading where advertised;
media remains covered by the adapter-specific wire tests, not by the shared
runner. Provider-specific native behavior (including Tapback semantics and
bridge interoperability) is not proved by the fakes. This tranche does not
implement remaining plan features such as Signal replies, Discord audio, or
additional media support. Matrix reaction receipts are handle-local; a new
handle cannot remove reactions whose receipt it did not record.
