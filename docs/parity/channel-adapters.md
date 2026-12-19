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
| Discord | Fixed gateway worker shutdown, replay by message ID, concurrent heartbeat writes, and typing rejection handling. The feature deltas below add audio attachments. |
| Email | Fixed UID fetch and Message-ID replay admission, RFC message/sender normalization, and IDLE worker shutdown; exercises SMTP send and threading. |
| Feishu | Fixed dedup by message ID rather than envelope ID and joins the credential worker on close. |
| IRC | Fixed worker shutdown; scripted registration, JOIN, PING/PONG and PRIVMSG. Base IRC has no guaranteed message ID; identical text is not a replay key. |
| Matrix | Fixed cancellation/join of outstanding sync, dedup by event ID and redaction of the reaction (not the target message). |
| Mattermost | Fixed post-ID dedup and worker shutdown. |
| QQ Bot | Fixed dispatch dedup and connection-scoped heartbeat shutdown. Typing is tested for c2c only; other target types are explicitly rejected. |
| Signal | Fixed replay admission by sender/timestamp and worker shutdown. The feature deltas below add quotes. |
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

## Feature deltas (swarmstr-wtxi)

The shared runner invokes each advertised wire operation, checks the native
request and checks that rejection is surfaced. The multi-account flag describes
instance topology, not a wire operation; the separate account-runtime suite
covers account lifecycle and isolated credentials. No fixture uses a vendor
account or claims live interoperability.

### Capability vocabulary

| Capability | Meaning |
| --- | --- |
| Typing | Send a real transient typing indication to a supported destination; a duration is a hint. An assistant-thread status may serve as the indication where that is the vendor mechanism. |
| Reactions | Add **and** remove an emoji reaction using the native message identity. |
| Reply | Attach a native reply/quote to a specific message. Does not imply threads. |
| Threads | Send inside a native thread rooted at a message or topic. A group chat alone is not a thread. |
| Edit | Update a previously sent message by native message ID. |
| Audio | Upload raw audio bytes as playable audio; does not imply a vendor-specific voice-note format. |
| Media / DirectTextMedia | Outbound text plus media via the shared `SendMedia` contract. Formats and whether local bytes or vendor-rendered URLs are supported vary by adapter. Neither flag claims inbound download. |
| MultiAccount | Multiple independently configured account instances; not multi-recipient send. |
| E2EEncryption | SDK NIP-44 wrapping opt-in, not a claim about the vendor's transport. None of these adapters sets it. |

### Advertised SDK features

All rows deliver base text. `M` means both outbound media flags. **Bold**
indicates new coverage with a new implementation; the other wire capabilities
are exercised by the same shared harness.

| Adapter | Typing | Reactions | Reply | Threads | Edit | Audio | M | MultiAccount |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| BlueBubbles | **yes** | yes | — | — | — | — | yes | yes |
| Discord | yes | yes | — | yes | yes | **yes** | yes | yes |
| Email | — | — | — | yes | — | — | **yes** | yes |
| Feishu | — | yes | — | yes | — | — | yes | — |
| Google Chat | — | — | — | yes | — | — | — | yes |
| iMessage | **yes** | yes | — | — | — | — | yes | yes |
| IRC | — | — | — | — | — | — | — | yes |
| LINE | yes | — | — | — | — | — | — | yes |
| Matrix | yes | yes | — | yes | yes | — | yes | yes |
| Mattermost | **yes** | yes | — | yes | yes | — | yes | yes |
| MS Teams | yes | yes | — | yes | yes | — | **yes** | — |
| Nextcloud Talk | — | — | — | — | — | — | yes | yes |
| QQ Bot | yes, c2c only | — | — | — | — | — | — | yes |
| Signal | yes | yes | **yes** | — | — | — | yes | yes |
| Slack | yes, assistant threads | yes | — | yes | yes | — | yes | yes |
| SMS | — | — | — | — | — | — | — | yes |
| Synology Chat | — | — | — | — | — | — | — | — |
| Telegram | yes | yes | — | yes | yes | yes | yes | yes |
| Twitch | — | — | — | — | — | — | — | — |
| WhatsApp Business | yes, after inbound | yes | yes | — | — | — | yes | yes |
| WhatsApp Web | yes | yes | — | — | — | — | **yes** | yes |
| Zalo OA | — | — | — | — | — | — | — | — |
| Zalo Personal | yes | yes | — | — | — | — | — | yes |

### Qualification and remaining gaps

- **Typing:** BlueBubbles and iMessage use the bridge's Private API; the
  helper has to be enabled and working on the Mac. Mattermost uses the
  authenticated user's typing REST endpoint (server 5.26+). SMTP/IMAP and
  Twilio SMS do not offer recipient-facing typing. No supported bot typing
  operation was established for Google Chat or Feishu; reactions and placeholder
  messages are not typing. Base IRC and Twitch IRC do not guarantee a supported
  typing capability; no unnegotiated IRC tag is sent.
- **Media send:** Teams supports bounded staged inline PNG/JPEG/GIF images,
  not Teams file-consent uploads. Email sends bounded MIME attachments without
  fetching URLs. WhatsApp Web sends staged documents through the bundled bridge
  (1 MiB per file); the Baileys call receives a Buffer, not an arbitrary path or
  URL. Google Chat's `media.upload` requires user authorization, which the
  service-account `chat.bot` adapter does not have.
- **Media receive:** Discord attachments map to the inbound envelope. Its
  optional resolver restricts downloads to the Discord CDN under the shared
  HTTPS policy (validated addresses, redirect checks, byte limit, and MIME
  sniffing). The shared fixture exercises attachment ingress, not a live CDN;
  local gateway tests cover byte limits and MIME sniffing. The runtime does not
  yet consume that resolver. Teams emits attachment references only; authenticated
  inline image and OneDrive/SharePoint file reads need separate credential and
  host qualification. Email does not stage inbound MIME parts as SDK attachments.
  WhatsApp Web emits captions/placeholders but does not retrieve or decrypt
  inbound media. No adapter advertises inbound-byte delivery via the outbound
  media flags.
- **Telegram native commands:** No `setMyCommands` registration. The daemon's
  `autoreply.Router` is populated in `cmd/metiqd`, outside the edit scope,
  and no command registry is passed to channel Connect. Native sync needs that
  host integration (including handling addressed commands such as
  `/help@botname`); copying the registry into the adapter would drift.
- **Signal:** Quotes carry the original author and sent timestamp on
  `POST /v2/send`. This is independent of threads and only qualifies outbound
  quote delivery against the REST sidecar fake.
- **Discord:** Raw MP3/WAV/Ogg uploads are ordinary audio attachments. Native
  voice-note objects are not claimed: Discord requires accurate duration and
  waveform metadata not carried by `AudioHandle`.
- **Matrix:** The homeserver is the durable receipt source. A fresh handle
  finds reactions through paginated relations and can only look up its own
  matching annotation for redaction. Transaction IDs do not restart at 1.
- **Manual:** Live Slack threaded-reply verification remains outstanding.
