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
inbound through the registered route, checks the normalized SDK envelope,
replays a platform message ID, and verifies send/edit/reaction effects and
transport error propagation. Close must unregister the route; repeated close
must not repeat remote teardown. The transport is an in-process HTTP fake.

| Metiq adapter | Shared fixture status |
| --- | --- |
| Google Chat, LINE, MS Teams, Nextcloud Talk, Slack, Telegram, WhatsApp Business | Fixed message replay admission and covered the webhook lifecycle. Nextcloud also exposes its message ID on ingress. Telegram also tears down its remote webhook only once. |
| SMS | Pass; already deduplicated by message SID. |
| Synology Chat | Pass for text delivery and lifecycle; current normalized webhook has no native message ID, so dedup is not exercised. |
| BlueBubbles / iMessage | Not run in shared suite; needs a socket fixture and alias coverage. |
| Discord, Mattermost, QQ Bot, Signal | Not run in shared suite; need gateway/sidecar event and shutdown fixtures. |
| Email | Not run in shared suite; needs combined IMAP/SMTP conformance fixture. |
| Feishu, Zalo OA | Not run in shared suite; need a fixture for the Connect-time credential refresh worker and its teardown. |
| IRC, Twitch | Not run in shared suite; need an IRC fake with read/write and close assertions; plain IRC does not guarantee a message ID. |
| Matrix | Not run in shared suite; needs sync cancellation and fake homeserver endpoints. |
| WhatsApp Web, Zalo Personal | Not run in shared suite; need bridge-protocol conformance fixtures. |
| Native Nostr channels | Outside the SDK extension suite; exercised separately in `internal/gateway/channels`. |

The shared fixture does not qualify the remaining plan feature work (typing,
media, Telegram native commands, Signal reply, Discord audio, or optional
capability vocabulary). Existing adapter-specific tests remain in place.
