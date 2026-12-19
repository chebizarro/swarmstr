# Metiq gateway v4 native client contract

The GTK C and Swift clients implement this protocol natively; they do not link
Go. `pkg/metiqclient` is the in-module Go reference, not a C ABI. The versioned
artifacts live in [schema/gateway-v4](schema/gateway-v4/). These rules are
normative for clients. An observed server gap is not permission to invent a
wire operation.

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
  considering pairing complete. Use the device token afterwards, over TLS
  for remote profiles; never put credentials in URLs or logs. If delivery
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
| `chat.history` | `{sessionKey,limit?,cursor?,knownState?}` | Full or delta history with cursor, activity and optional state projections |
| `chat.abort` | `{session_id}` | `{ok,aborted,aborted_count,...}`; **never omit the session selector** in a native client |
| `sessions.list` | Optional filters in schema | Object with `sessions` rows, including their `key` |
| `exec.approval.list` | `{}` | Array of pending approval summaries |
| `exec.approval.resolve` | `{id,decision,reason?}` | Resolve using an advertised decision; re-list on uncertainty |
| `device.pair.code` | `{scopes:[...]}` | Authorized code issuance, described above |

Treat the schema as the canonical v4 client subset, not an exact transcript of
every legacy decoder. For example, the server accepts positional requests
and parameter aliases for some methods, and ignores the run ID in session
abort. The exec approval registry also generates its own approval ID even when
a request supplied one; always use the returned ID. The daemon may accept
formats outside this client contract.
This also means schema checks are not an authorization oracle.

## Node wire inventory (not a node release gate)

A node needs its own paired identity and role. Do not infer that the presence
of an event name means the server produces it.

| Surface | Observed shape |
|---|---|
| Operator `node.invoke` | `{node_id,command,args?,timeout_ms?,run_id?}`; reply has `ok,run_id,node_id,command,status,created_at` |
| Actual invocation transport | Nostr DM `{type:"node.invoke",run_id,command,args}` for a Nostr-addressable target; no WebSocket `node.invoke.request` emitter is wired |
| `node.invoke.progress` | `{invoke_id,node_id,seq,chunk}`, nonnegative sequence, chunk at most 16,384 UTF-8 bytes; reply `{ok,ignored}`, and accepted progress may produce an event with `ts_ms` plus those fields |
| `node.invoke.result` | `{run_id,node_id,status?,result?,error?}` (supply node ID for active-node admission); response `{ok,run_id,node_id,status,result,error,updated_at}` |
| `node.pending.pull` | Actions have `id,node_id,command,args?,idempotency_key?,enqueued_at_ms,expires_at_ms?`; empty action list may encode as null |
| `node.pending.ack` | `{node_id,ids:[...]}` → `{node_id,acked_ids,remaining_count,revision?}`. This acknowledges queue IDs, not command completion; `acked_ids` reflects the supplied IDs, not proof that every ID existed |
| Cancellation | `node.invoke.cancel` is an event name only; no request handler or producer is wired |
| Artifact upload | No node artifact-upload method or upload receipt is wired. A generic `result` JSON value is not an upload contract |

Do not advertise native node commands based on these fixtures alone. The node
trace covers progress, result, queue receipt and unsupported cancel, not
end-to-end node execution. Nostr DM invocation is outside this WS trace
runner. An invocation receipt is not evidence of delivery to the node.
On explicit Quit a node reports cancelled captures with both `status` and
`error` set to `"cancelled"` and no result, then waits for the receipt
before closing the healthy node connection.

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
