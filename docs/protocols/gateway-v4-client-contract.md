# Metiq gateway v4 native client contract

The GTK C and Swift clients implement this protocol natively; they do not link
Go. `pkg/metiqclient` is the in-module Go reference, not a C ABI. The versioned
artifacts live in [schema/gateway-v4](schema/gateway-v4/). These rules are
normative for clients. An observed server gap is not permission to invent a
wire operation.

## Legacy config revision preconditions

`config.put` still accepts `expected_event`. The check and the config-file commit run under the same lock. The precondition matches only the accepting relay event ID of the **current local revision**. If projection is pending or rejected, the daemon returns a precondition conflict naming that state even if the supplied ID still appears on a relay. Re-read `config.get` and review before retrying. An unconditional write does not wait for a relay. `expected_version` and `baseHash`, when supplied, compare with the local config.

`config.get` exposes `revision`, `projection` (`pending`, `accepted`, or `rejected`), and optional `projected_event_id`. An event ID is not an acknowledgement unless the projection is `accepted`. Older daemons may omit these fields. Do not replay the write merely because projection has not yet been accepted.

`mcp.put` and `mcp.remove` acknowledge the local config commit. Their receipts include `revision`, `hash`, and `projection`; `event_id` is optional and can identify an attempt. A new write normally returns `pending`. Read `config.get` to see the projected ID once known, checking that the revision still matches the receipt. See [desktop config authority](schema/gateway-v4/desktop-config.md#commit-authority-and-relay-projection).

## Native terminal byte stream

`terminal.open` and `terminal.attach` accept `encoding: "base64"`. In this
mode `terminal.data` contains `sessionId`, `dataBase64` and `offset`; the
attach reply contains `bufferBase64` and `offset` instead of `buffer` and `seq`.
Each offset is the **exclusive** byte position in the session stream. Subtract
the decoded length to find the inclusive start. Decode each chunk separately;
do not interpret it as UTF-8. Queue data events that arrive before the attach
reply, apply the reply's replay first, and discard overlap by byte offset.
An offset gap means bytes were lost (for example, replay ring truncation).
Omitting encoding selects the unchanged string stream for that attachment.

`terminal.open` may opt into `detachOnDisconnect: true`. The PTY retains its
session slot and keeps buffering but has no event recipient. `terminal.list`
reports `attached: false, owner: "detached"`; an admin may attach or close it.
An attached PTY retains the previous takeover and ownership rules. There is
no detach timeout. Shutdown and shell exit still terminate the session.

## Talk relay

`talk.catalog` lists the registered gateway-relay providers that declare a
usable audio format. `configured` reports daemon setup, not a live provider
health check. `talk.session.create` with `transport: "gateway-relay"` returns
`inputAudio` and `outputAudio`, each with `encoding`, `sampleRateHz`, and
`channels`. `pcm16` is signed little-endian PCM. Transcription-only transport
returns `outputAudio: {encoding: "none", sampleRateHz: 0, channels: 0}`.
Providers with no declared format are not offered; do not assume a default
format. Managed-room results are unchanged.

Start an explicit turn before streaming microphone input. `talk.session.endTurn`
requests commit on the provider bridge; success means the bridge sent the
request, not that transcription or playback has completed. Treat a provider
transport failure as an interrupted turn rather than silently replaying audio.
Use a dedicated connection; disconnect closes the talk session.

## Managed worktree review

`worktrees.status {id, cursor?}` and `worktrees.diff {id, base?, paths?, cursor?}`
require `operator.read` and use the same daemon-wide managed registry as
`worktrees.list`. The `id` must name a live record. Neither operation accepts
a directory. Status returns the branch, upstream (empty if none), ahead and
behind counts, and up to 32 porcelain v2 index/worktree states per page (at
most 256 KiB of JSON payload). `truncated: true` and an opaque `cursor` mean
more status entries are available. Pass the cursor back with the same `id`;
status and diff cursors are not interchangeable. Status pages order files by
path and do not snapshot concurrent edits; refresh from the first page to
start a new review. Older daemons may omit both pagination fields.

Diff compares a commit (default `HEAD`) with the tracked working tree,
including staged changes. Untracked files appear in status only. `paths`
contains literal root-relative Git paths. Each reply returns the resolved
commit as `base`, up to 32 file entries and at most 256 KiB of JSON payload;
patch text is limited to 32 KiB per file. Binary entries have `binary: true`
and no patch. `files[].truncated` means that file's patch is a preview, not
an apply-ready patch. `cursor` indicates more files; repeat the call with the
same `id` and `paths` and the resolved `base` to keep the comparison commit
fixed. Pagination does not snapshot concurrent working-tree edits; refresh
from the start when the tree changes. A repository with an oversized status
or diff inventory fails instead of returning silently incomplete metadata.

## Handshake, trust, and framing

A connection starts with `event(connect.challenge)` containing `nonce` and
Unix milliseconds `ts`. Send one `req` named `connect`, then require its
matching successful `res` with `payload.type:"hello-ok"`, a server connection
ID, and a negotiated version in range. Native clients request exactly
`[4,4]`; legacy CLI profiles can request 1–4. Grant only what the server
reports in `hello-ok.auth`, and gate calls on advertised methods, granted role
and scopes, and explicit server errors. No successful connect means no usable
generation. Never treat locality, transport trust, or a signed device alone
as a scope grant.

Use UTF-8 JSON, one envelope per WebSocket text message: `req`, `res`, or
`event`. Requests use string IDs and canonical request spellings from the
schema; do not send unknown request fields or depend on legacy aliases.
Responses and events may gain optional fields; ignore unknown fields while
validating the envelope, response ID, success/error state and fields you
consume. Arbitrary `params`, `payload` and error details are JSON values,
validated by their method/event definition where defined. Missing,
`null`, and empty are distinct; only treat them interchangeably where the
read model says so. Read at most 16 MiB per handshake frame. Treat the
advertised server maximum and local bounded read limit as separate limits.

### Device signatures and first run

Sign this exact UTF-8 preimage with Ed25519 using a platform library. There is
no trailing newline, JSON encoding, Unicode normalization, or escaping.

```text
v3|deviceId|clientId|mode|role|scopes|signedAtMs|credential|nonce|platform|deviceFamily
```

- `deviceId` is lowercase hex SHA-256 of the raw 32-byte public key. Encode
  the raw key and 64-byte signature as unpadded base64url.
- Trim the ID, client ID, mode and nonce using Go-compatible Unicode whitespace:
  ASCII U+0009–000D and U+0020; U+0085, U+00A0, U+1680, U+2000–200A, U+2028,
  U+2029, U+202F, U+205F, and U+3000. Platform and family also trim and
  lowercase **only ASCII A–Z**. Use the normalized role literal
  `operator` or `node` (absent role defaults to `operator`).
- Join **sent** scopes with commas in original order, without trimming
  individual scopes, deduplication, or sorting. A missing list is an empty
  segment. Keep all separators even for empty segments.
- Render `signedAt` in Unix milliseconds as a base-10 integer in both the
  JSON request and preimage. Set both `auth.nonce` and `device.nonce` to the
  exact received challenge. Handshake cutoff and timestamp skew are server
  enforced. Obtain current credentials and a fresh signature on every dial.
- Credential selection is first nonblank after trim from `token`,
  `deviceToken`, `password`. This is selection, not authentication fallback.
  Bootstrap redemption instead uses the exact sole `bootstrapToken` (v3 only).
  Compatibility tokens `approvalRuntimeToken` and
  `agentRuntimeIdentityToken` are ignored, not alternate credentials.
- An authorized operator can create `device.pair.code {scopes}`. Its result
  contains `code`, `expiresAtMs`, and `scopes`. Use a nonempty subset on
  redemption; the code is single-use and expires after ten minutes or daemon
  restart. The D8 local shared-token issuer must present a signed device on
  loopback and the code is bound to it. Loopback alone does not pair anything.
  Persist the returned `hello-ok.auth.deviceToken` in the vault before
  saving the profile row or considering pairing complete. Use the device
  token afterwards, over system-PKI WSS or verified FIPS for remote profiles; never put credentials in URLs or logs. If delivery
  or vault storage fails after commitment, an authorized operator can rotate
  the token or remove the pairing and issue a new code. Ordinary control
  ACLs still apply to a paired identity.

[Signing vectors](schema/gateway-v4/vectors/device_auth_v3.json) contain
synthetic seeds, wire connect objects, raw public keys, expected preimage hex,
and signatures. The seeds are not deployable identities.
[FIPS vectors](schema/gateway-v4/vectors/fips_derivation.json) contain public
Nostr npubs and expected IPv6 addresses: decode the `npub` to 32 x-only bytes,
then concatenate byte `fd` with the first 15 bytes of SHA-256 of those bytes.
Hash neither the text form nor a compressed SEC1 key. These vectors qualify
address derivation only, not routing, DNS, listener reachability, or transport
authorization.

### Opt-in paired operator role ceilings

`control.enforce_user_roles` defaults to `false`. A daemon that offers the
switch includes it in `config.desktopSchema`; `config.desktopPatch` uses the
same base hash and durable commit as other live settings. Configure role
ceilings in the runtime config under `extra.gateway.roles`, for example:

```json
{"extra":{"gateway":{"roles":{"reader":{"scopes":["operator.read"]}}}}}
```

Before enabling, pair each operator device, create its profile with
`users.self`, and assign a configured role with `users.setRole`. Each device
subject has its own profile. When enabled, the operator WebSocket requires
an approved device credential and a valid role mapping. The scopes in
`hello-ok.auth` are the intersection of the credential's grant and the role
ceiling, including the WebSocket implications `write` → `read` →
`sessions.read`. Admin, approvals, pairing, and questions are separate
scopes. The existing control ACL still applies. A change that invalidates a
generation closes it; reconnect and consume the new hello grant. Do not
replay an indeterminate write when a role or config edit closes its own
connection.

A writable local runtime config file is required for the daemon account to
recover without a WebSocket grant. Setting `control.enforce_user_roles` to
`false` in that file and reloading or restarting restores the legacy gateway
admission policy. Use that local path if necessary to onboard new devices
before assigning their roles and enabling enforcement again. This policy
changes neither node admission nor the ACLs of non-WebSocket transports.
It is not tenant isolation: mutually untrusted users need separate daemons
and state homes for sessions, secrets, memory, tools, and execution.

## Generation and read models

The [native app-state contract](../clients/native-app-state.md) specifies
per-daemon profiles, D8 trust, UI selection fences, approval restart
reconciliation and the launch/background/Quit lifecycle. Its
[profile schema](schema/gateway-v4/native-profile.schema.json) is a local
storage format and is not a gateway frame or authorization grant.

- Keep a single reader per socket. Dispatch responses only to the pending
  request with the same ID and dispatch pushes in receive order. Serialize
  writes. IDs, waiters, subscriptions and queued UI callbacks belong to one
  generation. Drop callbacks from an old generation even if their session
  keys match. Allocate bounded decoded-frame, request and event buffers (Go
  reference: 64 pending requests and up to 32 buffered subscription events).
- Malformed response state, an unexpected live response ID, or event overflow
  invalidates that generation and signals resync. Do not silently skip a
  notification and continue. Canceling a caller's context discards its
  waiter; a late response cannot complete another request. Cancellation of
  the waiter is not cancellation of server work.
- If a call may have been sent and the socket drops, report an indeterminate
  outcome. Never replay a mutation automatically, even if it carried an
  idempotency key. Close is idempotent and must release all local waiters.
- Reconnect is caller-owned. Back off on transient transport failures. Stop
  on trust, authorization or protocol failure pending explicit action.
  On reconnect, install event buffers and subscribe **before** fetching
  authoritative read models. Apply buffered events only under a usable
  revision/ID fence. Without a snapshot watermark, use them as invalidations
  and re-read after the batch. Approval events are invalidations too:
  `exec.approval.list` reconciles changes missed while offline. Do not
  optimistically apply an approval decision after an indeterminate call.
- Key provisional chat text by `(sessionKey,runId)`. Ignore sequence
  duplicates/regressions; gaps are legal coalescing. An append adds text;
  `replace:true` replaces it, including with `deltaText:""` (clear).
  An empty append without `message` or `usage` need not be sent. A delta
  carrying only metadata leaves the draft text unchanged. Coalescing keeps
  the latest supplied snapshot of each field independently; usage is not
  summed. Pending metadata is emitted before a terminal event. Keep the first
  terminal (`final`, `aborted`, `error`); later events cannot reopen the preview.
  `yielded`, `errorKind`, abort diagnostics and `status.retry` are optional.
  Retry attempt numbers include the initial attempt; `retryAt` is Unix ms.
  An abort can say the local model may still be finishing; that does not
  make the chat nonterminal. See [chat fixtures](../parity/protocol-v4-chat-streaming.md).
- A disconnected nonterminal preview is interrupted, not successful. Reload
  authoritative history. If `chatHistoryDelta` is advertised, pass the prior
  same-session cursor and state revision as `cursor` and `knownState`.
  Append only on `kind:"delta"`; replace on a full reply or legacy `entries`.
  On delta, an omitted read-model projection is unchanged; an explicit null
  (e.g. `inFlightRun`) clears it. Once reconciled, an old generation's
  preview cannot overwrite history.

### Desktop method slice

| Operation | Canonical request | Reply / effect |
|---|---|---|
| `events.subscribe`, `events.unsubscribe` | `{events:[name...]}` | `{events:[name...]}`; changes this connection's subscription |
| `chat.send` | `{to,text,idempotency_key?,run_id?,attachments?}` | Acknowledges DM publication; not a terminal or proof of a local agent run |
| `chat.history` | `{sessionKey,limit?,cursor?,knownState?,beforeCursor?}` | Latest full or delta history, or an older transcript page |
| `chat.abort` | `{session_id}` | `{ok,aborted,aborted_count,...}`; **never omit the session selector** in a native client |
| `sessions.list` | Optional filters in schema | Object with `sessions` rows, including their `key` |
| `exec.approval.list` | `{}` | Array of pending approval summaries |
| `exec.approval.resolve` | `{id,decision,reason?}` | Resolve using an advertised decision; re-list on uncertainty |
| `device.pair.code` | `{scopes:[...]}` | Authorized code issuance, described above |

A full `chat.history` reply returns the latest `limit` messages in transcript
order (default 50, maximum 500). If older messages remain, it includes an
opaque `olderCursor`. To fetch the preceding page on the same session's active
path, send it as `beforeCursor` without `cursor` or `knownState`. The returned
full page excludes the boundary entry; follow its `olderCursor` until it is
absent. Older pages use `messages`, not the legacy `entries` projection.
Keep the **latest** reply's `deltaCursor` and `stateRevision` for subsequent
live reconciliation; older pages must not replace that checkpoint.
Appends don't invalidate an older cursor, but a changed prefix or a different
session rejects it. After rejection, obtain a fresh latest page before paging
again. Servers without paging support omit `olderCursor`.

Treat the schema as the canonical v4 client subset, not an exact transcript of
every legacy decoder. For example, the server accepts positional requests
and parameter aliases for some methods, and ignores the run ID in session
abort. The exec approval registry also generates its own approval ID even when
a request supplied one; always use the returned ID. The daemon may accept
formats outside this client contract.
This also means schema checks are not an authorization oracle.

## Desktop plan amendments (DD1, DD2, DD4)

These are decisions from the [desktop plan](../plans/metiq-desktop-app-2026-12-24.md#3-decisions),
not evidence that a daemon implements a planned operation. Use the
[W1.1 handler traces](schema/gateway-v4/traces/desktop-w1.1/) for the
captured baseline, and require both advertised capability and current grant
before using a feature. Do not synthesize an RPC or an authorization grant
when a method or field is absent.

### Profile trust and connection ownership

The landed [W1.3 profile schema](schema/gateway-v4/native-profile.schema.json)
keeps `local`, `fips` and `relay-chat` in v1 and admits only `wss` in v2,
without `peer_pubkey`. Store v2 in a sibling `Profiles-v2` / `profiles-v2`,
merge by ID, reject conflicting duplicates and do not rewrite v1 on read.
The schema validates structure, not reachability, peer trust or authorization.

- `local` is literal-loopback WS only (`127.0.0.1` or `[::1]`); same-UID
  bootstrap is explicitly consented for the exact endpoint and pair.
- `wss` uses a matching DNS/IP certificate under system PKI, with immutable
  scheme/host/port/path (not certificate bytes), explicit port 1–65535 if
  supplied, and no redirect, URL credentials, query, fragment, trust
  bypass or plaintext fallback. Remote profiles pair by authorized setup
  code, never local-file import, including forwarded endpoints used remotely.
- `fips` requires the configured canonical server `npub`, matching derived
  address and verified host FIPS routing before accessing credentials. No
  proxy, redirect or ordinary IPv6 fallback. A verified transport peer is
  not a gateway principal. Unqualified platforms report unavailable, not
  an implicit transport switch.
- `relay-chat` authenticates its inner sender separately. It never carries
  gateway RPCs, tokens or outbox entries.

The planned DD1 workspace owns one operator connection and subscription per
activated profile, not per window, plus a separate node connection when
needed. Reject stale transport callbacks by profile, owner and socket
generation, and stale presentation actions by window, selection epoch and
resource. Subscribe and buffer before snapshot reads; use events to
invalidate authoritative reads, not as durable cursors. See the
[native state contract](../clients/native-app-state.md) for lifecycle rules.

### Planned local-turn receipts and cache policy

`chat.submit` (W4.2) takes `{sessionKey, clientMessageId, text, agentId?}`.
The message ID is a lowercase UUID. It requires a paired operator with write
access and current session ACL; reject unknown sessions and mismatched agent
assertions. Use the existing session's agent, not DM dispatch; no attachments.
The receipt includes `clientMessageId`, `sessionKey` and `state`: `accepted`
requires `runId` and means admitted, not completed; `rejected` carries a
stable reason; `unknown` means admission cannot be established.

`chat.submitStatus {clientMessageId}` (W4.2) returns the same receipt or
`{clientMessageId, state:"notFound"}`. It requires operator read, the paired
owner and current session ACL. Authorize before exposing receipts. The W4.1
store durably claims an ID before launch, binds it to the stable paired
subject and method, assigns the run ID, and conflicts on a different
normalized request digest. Duplicates never launch; crash reconciliation
requires positive durable evidence. Claims survive as tombstones, giving
at-most-one launch per retained claim, not exactly-once execution.

`chat.history` and session rows carry a planned cache-policy decision (W4.3);
only a positive decision allows transcript caching or durable text sends,
and incognito is never eligible. History also projects the durable user
entry's `clientMessageId`. Reconcile ambiguous sends by status and positive
transcript identity. Neither `unknown` nor `notFound` authorizes replay.
Legacy `chat.send` and `sessions.send` remain online-only and are never
retried on ambiguity. Offline edits require review and use the planned
conditional writes below, not automatic replay.

### Other planned desktop wire changes

| Row | Planned contract |
|---|---|
| W2.2, W2.3 | `setup.verify` live provider checks bind to the prepared revision; `diagnostics.doctor` returns sanitized admin checks. |
| W3.1 | `config.desktopSchema` exposes verified typed fields; `config.desktopGet` returns an allowlisted projection with `baseHash` and presence only for sensitive values. |
| W3.2 | `config.desktopPatch` requires `baseHash` and distinct typed field assignments; rejects managed, sensitive and unknown fields. Desktop sends `restart:"defer"`; the daemon reports restart pending without scheduling it. `config.updated` is a value-free invalidation. |
| W3.4 | `tasks.update` requires `expected_revision` and editable state, checks dependencies and agent, and returns the updated task. `plans.get` returns the authorized plan and approval projection. |
| W3.5 | `channels.status.changed` is a minimal invalidation gated like `channels.status`; re-read on push. A channel row may include `health`: `connecting`, `connected`, `disconnected`, or `auth_failed`. This is transport health, separate from whether the configured account owns a running handle. Webhook-only integrations do not infer disconnection from inactivity. On older daemons refresh on entry or by explicit action. |
| W3.6 | With `control.enforce_user_roles` enabled, `hello-ok.auth` reports the intersection of the credential grant and role ceiling; a missing or malformed role denies. Admission rechecks requests and private events, and changes close affected sockets. Reauthenticate rather than reuse an old grant. |
| W9.5 | `memory.list` pages stably under `memory.get` access checks; `memory.put` atomically supersedes with operator provenance; `canvas.deleted` is gated like `canvas.get`. |

## Native node invocation (gateway v4)

A native node uses a separate connection, vault key and **approved node device
token**. A signed key by itself, the shared gateway token, and a pending pairing
do not grant the node role. The approval records the command allowlist.
`connect.caps` names capabilities and `connect.commands` names implemented,
locally enabled commands; these declarations do not expand the approved
allowlist. The local runtime checks consent again for each invocation. Nodes
may subscribe only to `node.invoke.request` and `node.invoke.cancel`. Subscribe
to both after verifying the advertised progress, result and upload methods.
The subscription makes the connection eligible for targeted delivery. Node
replies are bound to the paired connection rather than granted operator privileges.

In the common control RPC dispatcher, Nostr relay ingress and shared-token
operators retain the configured control-admin ACL. A paired WebSocket operator can call ordinary
methods, including `chat.send`, after the live gateway admits the method's
scope; its device fingerprint need not be in that ACL. Sensitive methods still
require ACL authorization as well as the gateway scope. An administrator can
list the fingerprint as `control.admins[].device_id` with explicit methods;
this does not grant Nostr authority or expand the device's scopes. A paired
operator denied by that sensitive-method ACL receives the detail code
`CONTROL_ADMIN_ACL_REQUIRED`.

| Surface | Parameters or payload |
|---|---|
| Operator-admin `node.invoke` | `{node_id,command,args?,timeout_ms?,run_id?}` → `{ok,run_id,node_id,command,status,created_at}`. An omitted ID is generated; supply an ID if the operation may be retried. Default timeout 30 seconds; maximum 300 seconds. |
| Targeted `node.invoke.request` | `{node_id,run_id,command,args,deadline_ms}`. The deadline is Unix epoch milliseconds. A request is queued only for one ready approved connection advertising the command, never broadcast or sent over DM by the WS method. |
| Operator-admin `node.invoke.cancel` | `{node_id,run_id}` → `{ok,node_id,run_id,cancel_requested}`. Cancelling an active invocation queues one `node.invoke.cancel` push with those IDs on the original connection. The receipt is not proof that the adapter finished cancelling. |
| Node `node.invoke.progress` | `{invoke_id,node_id,seq,chunk}` → `{ok,ignored}`. Zero-based sequence, at most 128 positions per invocation and 16,384 UTF-8 bytes per chunk. Duplicate, stale and cancelled progress is ignored. Accepted contiguous progress is observable by operators with `ts_ms`. |
| Node `node.invoke.result` | `{run_id,node_id,status,result?,error?}` → `{ok,run_id,node_id,status,result,error,updated_at}`. Status is `ok`, `error` or `cancelled`; first terminal result wins. Cancelled results use `error:"cancelled"` and omit `result`. Expired/cancelled invocations no longer accept success. A first terminal result also produces `node.invoke.result` for subscribed operators with the same receipt fields. |
| Node `node.artifact.upload` | One **binary** WS message: compact UTF-8 v4 request envelope, LF byte, then unencoded artifact bytes. Header params: `{node_id,run_id,mime_type,sha256}`. The JSON response payload is `{node_id,run_id,artifact_id,sha256,size_bytes}`. |
| Node `node.pending.pull` / `node.pending.ack` | Separate legacy queue. Pull actions have `id,node_id,command,args?,idempotency_key?,enqueued_at_ms,expires_at_ms?`; empty list may be null. Ack `{node_id,ids}` → `{node_id,acked_ids,remaining_count,revision?}`. This does not acknowledge invocation completion. |

The binary header limit is 4,096 bytes, the payload limit is 524,288 bytes
(nonempty), and the entire message counts against hello's `maxPayload`. The
daemon checks the lowercase hexadecimal SHA-256 against the actual bytes.
One artifact is accepted per invocation; retrying the same bytes on the
original connection returns the same receipt. Durable metadata is keyed by
invocation and node even when another invocation produces identical bytes.
An operator can retrieve it through the existing `artifacts.download` surface
with the ID returned by upload. File names from nodes are not accepted.

The original paired connection owns progress, upload and result. An exact
operator retry with the same invocation ID returns the current receipt without
issuing another capture; reusing the ID for different inputs fails. The daemon
keeps the ID for 24 hours past its deadline in the current process. Reconnect
does not replay active commands; deduplication does not survive daemon restart.
An invocation receipt confirms enqueue, not physical capture. Native adapters
use private staging, discard late results and remove staged files. On explicit
Quit the runtime cancels its adapter and waits for the cancellation result
receipt before closing the healthy connection. These guarantees assume a
cooperative trusted adapter; no hardware adapter is enabled by this release.

## Conformance artifacts and runner

- [JSON Schema](schema/gateway-v4/gateway.schema.json) is Draft 2020-12, with
  frame branches at the root and payload schemas in `$defs`. Seed output
  comes from `go run ./internal/gateway/protocol/contract/cmd/schema-seed`.
  Do not replace the curated definitions with reflection output: the claims
  about discriminators, strict objects, JSON values and nullability are
  deliberate. The Go gate validates serialized push variants and actual WS
  challenge/hello output and compares structural rejections to server decoders.
- [JSONL traces](schema/gateway-v4/traces) are independent sockets and client
  steps, not captured timestamps. Each line has `side` and `op`. Server
  steps are grouped by one-based `generation`: `expect` matches a request
  method and optionally exact JSON params, binding its opaque request ID
  under the record's `id`. `hello` responds to a binding with a fixture
  feature set and grant; `pad` adds exactly that many ASCII bytes to an
  unknown field. `reply` echoes a binding and includes a payload or named
  gateway error code. `push` sends an event; `close` breaks the socket.
  Handshake fixtures may omit fields irrelevant to that scenario.
- Client `dial` optionally supplies protocol bounds and asserts scopes or
  an error class. `subscribe` sets event names and optional buffer size.
  `call` is synchronous; `start`/`await` split a concurrent call by
  their fixture `id`. `seen` is an event barrier for a server request,
  not a delay. `event` checks one buffered event and, for chat, the resulting
  preview `text`, `state` and `terminal` flag. `closed` checks connection
  failure/resync, `interrupt` freezes unconfirmed text, `stale` probes an old
  generation, `history` checks reconciliation kind/count, and `close`
  checks idempotent local shutdown. No case depends on sleeps or random
  ordering; deadlines only fail a stalled fixture.
- App-state traces: `NativeProfileStorage` uses `profileSave`, `profileLoad`
  and `profileRemove` against the v1 schema and native in-memory stores.
  `ApprovalsSurviveClientRestart` uses `restart` after closing to discard
  client state (a fresh process for C and Swift) without restarting the
  fixture daemon side; it re-lists after an approval race. The existing
  reconnect trace checks an old generation cannot accept new work.
  `QuitDuringCaptureReportsCancelled` starts an admitted fixture adapter
  with `capture`; `quitCapture` cancels it and waits for the cancellation
  report before closing. The server rejects missing or out-of-order frames.
- Run `bash scripts/client-conformance.sh go` for the Go gate. A built
  `metiqd` runs against a loopback fixture relay and scripted local SSE
  model, in a private temporary profile. The fixture explicitly disables the
  OS secret backend; a temporary HOME alone does not isolate a login vault.
  This exercises real daemon pairing,
  admission, subscription, streaming, approval reconciliation, reconnect and
  legacy v3 negotiation with the current executable,
  not a remote relay, production provider, or previous-version daemon. The
  fixture preconfigures the independent control ACL for its synthetic device.
  It starts the stream via the daemon’s `agent` method and does not treat
  `chat.send` as a local-run trigger.
  Add C and Swift runners as separate matrix entries only when implemented.
  Version skew with a previous daemon executable remains a separate test.

**Change policy:** update the versioned schema, relevant vectors, and traces
with any v4 wire change. Additive optional response fields are permitted;
requests remain strict. Run the Go and available native conformance gates
on the same contract revision. Do not claim C/Swift, FIPS transport, or
native-node conformance from a passing Go run.

### Meeting transcripts (optional)

`transcripts.list`, `transcripts.get`, `transcripts.export`, and
`transcripts.status` are WebSocket methods requiring an authenticated operator
with `operator.read` (or its write/admin implication). Discover them in
`hello-ok.features.methods`; they are absent unless a meeting provider was
configured at startup. There are no transcript events.

- **list** returns newest-first `sessions` and nullable `nextCursor`. The
  default page is 50 (max 200). Filters are exact `providerId`, `accountId`,
  `agentId`, inclusive `startedAfter`, exclusive `startedBefore`, and
  case-insensitive `query` over title, selector and saved summary.
- **get** takes the opaque `selector` returned by list and returns `session`,
  optional stored `summary`, and nullable `nextCursor`. Set
  `includeUtterances: true` to receive utterances. Explicit `limit` (1–100),
  `cursor`, or `query` selects full-text paging (default 50); without those
  parameters the recent window is capped at 2,000 rows and 4,000 characters per row.
  List and get responses are capped at 1 MiB; use smaller pages if necessary.
- **export** takes `selector` and `format` (`markdown` or `jsonl`), and returns
  `selector`, `filename`, `mimeType`, `encoding: "base64"`, `data`, and
  decoded `sizeBytes` (max 4 MiB).
- **status** takes no parameters. It reports provider capability and the latest
  saved transcript (or null). The manual provider has no active captures or
  configured live sources.

Keep filters fixed when reusing a cursor. Selectors and cursors are not portable
between gateway implementations. See [meeting transcript archive](../parity/meeting-transcripts.md)
for provider configuration and storage.

### Experimental FIPS transport (Go, Linux)

FIPS v4 is a separate WebSocket endpoint at `ws://[<derived-peer-ipv6>]:1339/ws`.
Set `fips.enabled` and `fips.gateway_enabled` in metiqd's runtime config; the
ordinary gateway WebSocket must also be configured. Set
`fips.gateway_allowed_peers` to the admitted FIPS npubs or 32-byte hex pubkeys
(empty denies all). Changes to these settings require a daemon restart.
Ports 1337 and 1338 and the ordinary WebSocket path are unchanged.

The daemon binds the exact IPv6 address derived from its identity, on the TUN
reported by the local FIPS sidecar. The accepted socket's peer npub grants only
transport admission and is logged for audit. A FIPS connection still uses
the normal v4 signed device handshake and must present a paired device
credential or complete the existing proof-of-possession bootstrap flow.
Shared gateway tokens, trusted-proxy headers, and loopback status do not grant
access on this listener. The listener serves no UI or other HTTP endpoints.

With `-tags experimental_fips` on Linux, Go consumers can call
`metiqclient.DialFIPS(ctx, opts, expectedPeer)`. Leave `opts.Endpoint` empty
and optionally set `opts.FIPSInterface` to require a specific local TUN. Use the
local sidecar's DNS resolver for `.fips`; the client requires its answer to
include the exact IPv6 address derived from the independently trusted peer.
The client verifies the sidecar-reported TUN and its derived local address;
interface binding must succeed before TCP connects. There are no proxies,
redirects, TLS pins, or automatic fallbacks. Credentials and the device signer
are consulted only after the constrained WebSocket receives its gateway
challenge. FIPS supplies the peer-authenticated encrypted transport; ordinary
remote WebSocket profiles continue to use their existing WSS trust policy.

Untagged builds and non-Linux platforms refuse this transport. Linux also
refuses it if the TUN cannot be verified or the kernel rejects socket binding.
The local sidecar and network administrator are trusted. Native clients and
existing ordinary-WS CLI profiles are not implicitly opted into FIPS.

### Memory graph and replication

Use the method list in the v4 hello, not a static assumption about the backend. Graph editor methods require an initialized SQLite or portable JSON authority; sync status/retry are advertised when the replication worker exists at gateway startup. Ceremony methods are separately conditional on pairing readiness, so they can be available before replication is enabled. All methods below use the operator WebSocket; `read` and `admin` denote `operator.read` and `operator.admin`. Scope does not bypass private-memory admission. Request objects are closed; see the [v4 JSON schema](schema/gateway-v4/gateway.schema.json) for exact fields and bounds.

| Method | Scope | Request and result |
|---|---|---|
| `memory.list` | read | `{agentId?, scopes?, types?, tags?, order?, limit?, cursor?}` → `{records, nextCursor?, truncated?}`. Lists admitted head summaries. Default order is `lineage`; `recent` is newest first. |
| `memory.put` | admin | `{agentId?, id?, text, type?, scope?, subject?, tags?, confidence?, pinned?, durable?}` → `{record, previousId?}`. The edit ID is the expected current version. A content edit returns a successor and previous ID; a pin-only change does not create a version or return `previousId`. Current daemons return record detail; the baseline W9.5 reply may contain only the summary. |
| `memory.record.forget` | admin | `{agentId?, id, expectedRevision?}` → `{id, lineageId, lineageForgotten}`. The ID is a record version, not a lineage ID. Forgetting the head retires the lineage and applies MG6.6 tombstone semantics; forgetting a historical version forgets only that version and its dependents. The optional revision is the opaque `reference.revision` from a native read. Hidden and unknown versions both return `MEMORY_NOT_FOUND`. Requires an initialized authority, and is not replayed. The separate `memory.forget` method still forgets session memory. |
| `memory.graph.get` | read | `{agentId?, root?, history?, depth?, scopes?, types?, tags?, linkTypes?, includeProposed?, limit?, cursor?}` → `{nodes, edges, truncated, nextCursor?}`. Root is `{kind,id}` (`record`, `lineage` or `entity`); depth is 1–3, default 1. `history: true` requires a record or lineage root and excludes neighbourhood filters and depth. Edges and evidence are filtered before paging. |
| `memory.graph.link.evidence` | read | `{agentId?, linkId, includeProposed?, limit?, cursor?}` → `{items, nextCursor?}`, items `{version_id, record_id, role}`. Page this for the full admitted link evidence; do not extrapolate from the preview. |
| `memory.link.put` | admin | Create with `{agentId?, sourceId, targetId, type, confidence?, validFrom?, validUntil?}`. Edit/review with `{agentId?, id, expectedRevision, confidence?, validFrom?, validUntil?, review?}` (`active` or `rejected`). Endpoints and type are not editable. Returns `{edge}`. |
| `memory.link.remove` | admin | `{agentId?, id, expectedRevision}` → `{id, revision, removed}`. |
| `memory.entity.resolve` | admin | `{agentId?, operation, assignments?, targetEntityId?, decisionId?}` → `{decisionId, changed, entityId?}`. Merge takes a target and assignments, split takes assignments, undo takes a decision ID. Each assignment is `{mentionId, expectedRevision}`. |
| `memory.enrichment.retry` | admin | `{agentId?, versionId}` → `{requeued}`. Explicit retry of invalid work for an admitted current version, not a way to override disabled enrichment. |

The existing `memory.get` reads admitted text from a native `reference` (optional `from` and `lines`); `history: true` reads a specific historical version when the authority supports it. It does **not** enumerate the chain: use `memory.graph.get` with `history: true` for enumeration and record detail. Use the returned version reference for historical text, or resolve a current head from the lineage and use its reference for current text. A graph edge previews at most 32 visible evidence version IDs; `provenance.evidence_count` and `evidence_truncated` refer only to admitted evidence. Detail extends the summary with confidence, pin/durable state, validity, origin, source kind and taint indicator; it does not embed the record text.

**Paging.** Treat `nextCursor` as opaque; omit it for a fresh read and stop when absent. Keep the method, caller, connection and selectors fixed; do not persist cursors across reconnect, restart, or visibility changes. Tokens expire after about one minute; recent, graph and evidence reads also depend on a bounded per-connection snapshot that can be evicted. Lineage-order paging uses a stateless token and can survive a head edit when the admitted lineage/filter membership is unchanged. Recent paging fences changes to its admitted view; graph/evidence continuations revalidate the admitted snapshot. Restart at the first page on staleness; `truncated` can indicate a traversal or snapshot cap even when there is no next page. Page limits are 1–200, and the encoded frame budget also applies. Agent `memory_graph` is a separate one-response tool: no cursor, with `truncated` and observed `omitted` counts for nodes, edges and evidence. Narrow the query instead of trying to continue an agent-tool cursor.

**Errors.** Editor errors use `INVALID_REQUEST` with `details.code` such as `MEMORY_CURSOR_STALE`, `MEMORY_NOT_FOUND` (also used for invisible mutation targets), `MEMORY_FORBIDDEN` or `MEMORY_RESOURCE_LIMIT` (e.g. an entry cannot fit an empty frame). Invalid editor parameters can have no details. Optimistic conflicts return `INVALID_REQUEST` with `resource`, `expected_event`, `current_event`, `expected_version` and `current_version` in details; use the event fields for graph version/revision identifiers and re-read before editing. An unavailable authority uses `UNAVAILABLE`. Text reads can return `status: "not_found"` in a successful reply. Do not retry writes blindly after reconnect.

**Invalidation.** Subscribe with `events.subscribe {events:["memory.changed"]}` on each connection that needs it. The daemon admits and filters the subscription against the caller's view and can end it on access revocation. `memory.changed` has payload `{}`, no IDs, counts or values; it may be coalesced. Discard cursors and re-read, including after reconnect. The event is not a mutation result or a history stream.

#### Sync status and pairing

| Method | Scope | Request and result |
|---|---|---|
| `memory.sync.status` | read | `{}` → `{enabled, keyHolder, canDerive, agent, owner, relays, held, staged, sealed, unpublished, incomplete, reason?, signerReachable?, signerLastReply?, signerNextResend?, unverified?, signer?}`. `keyHolder` is `none`, `local` or `remote`; wait counters and per-relay `{url, connected, authenticated, negentropy, degraded, incomplete, reason?}` are health data, not memory values. |
| `memory.sync.retry` | admin | `{relay?}` → `{relays}` (workers signalled, not accepted events). Advances transient work, not acknowledged events or permanent rejection. |
| `memory.sync.connect.start` | admin | `{signerUri?, label?, relays?}` → `{connectId, uri?, relays}`. Paste a `bunker://` signer URI or omit it for a generated `nostrconnect://` invitation. Only generated mode accepts a relay override. |
| `memory.sync.disconnect` | admin | `{}` → `{state}` (`disconnected` or `disconnected_logout_unconfirmed`). Stops replication locally; does not delete memories or log out the default daemon signer. |
| `memory.sync.pair.start` | admin | `{label?, relays?}` → `{pairingId, uri, expiresAt, relays}`. Requires a local agent key; render the returned `nostrpair://` invitation as a QR code. |
| `memory.sync.pair.accept` | admin | `{uri, label?}` → `{pairingId, relays}`. Accepts the invitation on the destination device. |
| `memory.sync.pair.confirm` | admin | `{pairingId, matches, passphrase}` → `{state}` (`transferring`, `failed` or `complete`). Confirm on both initiating connections after comparing codes. On mismatch send `matches: false` and an empty passphrase. An affirmative confirmation requires a nonempty passphrase. Never log or persist it. |
| `memory.sync.devices.list` | admin | `{}` → `{devices:[{id,label,pairedAt}]}`. Lists key copies made by the daemon, not signer sessions. |

Pairing parameter errors are `INVALID_REQUEST` with `details: {code:"invalid_params", field}` (no submitted values); invalid or absent generated ceremony relays can identify `relays`. An unavailable ceremony or an invalid operation state can return `UNAVAILABLE`. Place an event listener on the initiating connection before starting: events can arrive before the start reply. Correlate by `connectId` or `pairingId` against `memory.sync.pairing` payload `{id, kind, state, relays, code?, authUrl?, reason?, ignoredOffers?}`. Only that connection receives progress; do not poll or treat reconnect as resuming a ceremony. States are `waiting`, `authorize` (open `authUrl` for the operator), `compare` (six-digit string, preserve leading zeroes), `transferring`, `complete` and `failed`. The source uses the first valid offer and can report ignored later offers. Never log invitations or codes. Show a plain failure for `pairing_expired`, `pairing_denied` or `codes_do_not_match`; `transfer_outcome_unknown_check_target` means to check the destination before trying again. No automatic replay of ceremony requests after a connection loss.

Generated invitations prefer an explicit request override, then `graph_sync.pairing_relays`, then up to the first three replication relays. The first two lists require one to three distinct `wss://` URLs; replication fallback and pasted invitations may use loopback `ws://`. A pasted bunker or accepted key-copy URI supplies its own list. Ceremony selection does not retarget replication. For generated signer connections the RPC relays are retained unless the signer negotiates replacements with `switch_relays`; key-copy ceremony relays are temporary. See [operator guidance](../concepts/memory.md#add-or-remove-a-device).

The live relay filters do not use a timestamp cursor. Historical NEG ranges use bounds only for reconciliation. A full inclusive fallback page with no progress, a too-dense one-second NEG range, an unrepresentable zero-second slice, or exhaustion of the per-generation NEG budget reports incomplete rather than claiming history is complete. When the signer is unreachable, incoming events can remain sealed and work waiting on the signer is not a failed local commit. If derivation is unsupported, unverified heads are held without apply and the worker does not publish.
