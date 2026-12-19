# Gateway protocol v4 chat streaming

Swarmstr mirrors the OpenClaw `ChatEventSchema` at revision `5ff1690`
(`packages/gateway-protocol/src/schema/logs-chat.ts:143-223`).

## Wire contract

Protocol v4 uses one push event name, `chat`, whose payload is a closed
state union:

- `status`: startup `phase`
- `delta`: incremental `deltaText`; `replace: true` means the text is a
  complete replacement rather than an append
- `final`: successful terminal event
- `aborted`: cancellation terminal event
- `error`: failed terminal event with an optional normalized `errorKind`

Every variant includes non-empty `runId` and `sessionKey` plus a non-negative,
run-local `seq`. Optional routing fields are `agentId` and `spawnedBy`.

The gateway still records internal `chat.chunk` and `turn.result` telemetry
where existing observability code needs it, but those names are not advertised
as client push events. Clients must subscribe to `chat`.

## Ordering and coalescing

`ChatStream` serializes emissions for a logical run and assigns monotonically
increasing payload sequence numbers starting at zero. The first terminal state
wins; later terminal attempts are ignored.

The WebSocket runtime may coalesce adjacent delta events. A coalesced append
concatenates text and carries the newest sequence. A replacement discards
earlier buffered append text; subsequent append deltas extend that replacement
snapshot while retaining `replace: true`. An empty replacement clears the
visible draft, with or without coalescing; an empty append without metadata
is a no-op. `message` and `usage` are optional snapshots. Within one coalescing
window the last supplied value of each field wins independently; omission
leaves a pending value unchanged, and usage is not summed. A metadata-only
delta does not change the draft text. It is delivered with the buffered text,
or on its own if there is none, at the flush boundary. Pending deltas flush
before the terminal event for their run.

## Admission and clients

The current protocol version is 4. Invalid ranges and non-overlapping ranges
receive deterministic connect errors containing the requested and supported
ranges. The embedded Web UI requests exactly `[4,4]`, verifies the negotiated
version, checks that `chat` is advertised, and explicitly calls
`events.subscribe` before enabling controls.

The UI deduplicates each `(sessionKey, runId)` by payload sequence, applies
replacement deltas, and handles all five terminal/non-terminal states without
consuming `chat.chunk` or `turn.*`.

On disconnect, the Web UI discards pending requests and the interrupted draft,
then reconnects with a delay that doubles from 1.5 seconds to a 15-second cap.
Only a successful v4 subscription acknowledgement resets the delay and starts
history reconciliation. Events received during setup and during the selected
session's history request are buffered and dispatched in order; replies to
cancelled requests are ignored. Reconciliation uses a same-session cursor and
known state when the gateway advertises `chatHistoryDelta`, or a full snapshot
otherwise. Resume does not resend a prompt or reconstruct offline streaming
chunks; subsequent deltas and `replace` snapshots come from live events.

The selected operator route reopens after subscription acknowledgement and
restores its own advertised subscriptions. On route exit, it unsubscribes
from route-only events and cancels local request waiters (v4 does not offer a
generic server-side cancellation for these reads). Connection-wide consumers
such as the question and approval prompts retain their subscriptions. A
missing plugin approval publisher does not block setup: the operator view
uses an explicit refreshable snapshot and does not poll.

## Runtime integration boundary

The gateway projects the existing `agent.Turn.RuntimeEventSink` onto a single
`ChatStream` per run. Assistant deltas append by default and can explicitly
replace the draft. The text callback remains supported for callback-only
runtimes.

Provider stream end and error events describe an attempt, not the chat run.
The outer run emits the terminal state using the final turn result, including
any commitment-guard corrections. Before a permitted fallback, the run clears
its previous draft with a replacement. A managed run does not automatically
replay after tool execution may have begun or when the turn is canceled.

## Manual check: long threaded channel reply

Use a Slack test account configured for a single test channel, with no
`message_sending` hook. Send a prompt **inside an existing thread** and request
a slowly streamed plain-text answer. A reply that runs long enough to cross
1,500 characters or pause for one second should show one incomplete draft in
that thread, not at channel root. Watch the draft update in place. On success,
verify that a final at or below 4,000 characters replaces the draft at the same
message ID, without the draft marker. Repeat with an answer above 4,000
characters: the preview should be retracted and the full, untruncated final
should be sent through the thread sender. Cancel an in-flight run after a draft
appears and verify that no successful final is sent. A platform without delete
support may leave a marked incomplete/interrupted preview.

## Additive v4 fields (reference `6462ce248`)

The outer run may report a successful intentional yield or annotate an abort
when the runtime knows that local generation may still be finishing. These
hints are omitted when the runtime has no such evidence. An abort's
`errorMessage` is diagnostic; the run is already terminal.

```json
{"state":"final","sessionKey":"s","runId":"r1","seq":3,"yielded":true}
{"state":"aborted","sessionKey":"s","runId":"r2","seq":2,"errorMessage":"context canceled","localModelMayStillBeFinishing":true}
{"state":"error","sessionKey":"s","runId":"r3","seq":2,"errorKind":"state_contention","errorMessage":"transcript revision conflict"}
{"state":"status","sessionKey":"s","runId":"r4","seq":2,"phase":"starting_model","retry":{"attempt":2,"maxAttempts":3,"reason":"rate_limit"}}
```

Error kinds are `refusal`, `timeout`, `rate_limit`, `context_length`,
`state_contention`, and `unknown`. Provider errors reuse the provider failover
classifier; a store revision conflict is state contention, not a provider
retry. `retry` describes the next actual attempt; `retryAt`, when known, is Unix
milliseconds. Immediate fallback does not schedule a retry timer.

When `chatHistoryDelta` is advertised, retain `deltaCursor` together with
`stateRevision` and send them as `cursor` and `knownState` for the same
session. Append a `kind:"delta"` reply; replace local history on
`kind:"full"` (including after a cursor invalidation). An omitted state
projection on a delta is unchanged; an explicit null clears it.

CLI clients continue to negotiate 1–4; the native client defaults to 4–4.
`approvalRuntimeToken` and `agentRuntimeIdentityToken` are recognized string
fields in connect auth but are ignored and diagnosed without logging values.
They are not credentials; other unknown auth fields still fail strict decode.

## First-run device pairing (Metiq D8)

An authorized WebSocket `operator.admin` can call `device.pair.code` with
`{"scopes":["operator.read","operator.write"]}`. The reply contains `code`,
`expiresAtMs`, and `scopes`. The code is a bearer credential: display it only to
the intended recipient and never log it. This is Metiq's issuance API, not the
pinned upstream short-code request/decision RPC.

For local first run, a signed device connecting over loopback with the existing
shared token may issue a code for **its own device identity only**, without a
preexisting control-ACL entry for that device. Loopback alone grants nothing.
Remote code issuers need existing control authorization and admin scope. An
issuer cannot delegate any scope it does not hold.

Redeem by reconnecting with the same v3 signed device challenge format, using
`auth.bootstrapToken` as the sole credential and signing a nonempty subset of
the issued scopes. Codes expire after ten minutes or at daemon restart; one
verified redemption atomically claims the code even if subsequent pairing
persistence fails. The server returns the issued credential as
`hello-ok.auth.deviceToken` only after persisting the new device. Subsequent
connections use `auth.deviceToken`; they do not re-deliver it. This does not
change the existing control ACL for ordinary RPCs.

In `pkg/metiqclient`, set `Credentials.BootstrapToken`, supply a
`DeviceSigner`, and provide `StoreDeviceToken` to write the credential to the
native vault before `Dial` returns. Use TLS for remote pairing; do not place
either credential in a URL.

If the vault write or credential delivery fails after the server commits, the
code is still spent. An authorized operator can recover by rotating that
device's token with `device.token.rotate` and handing it over securely, or by
removing the device with `device.pair.remove` and issuing a fresh pairing code.
Ordinary redemption never overwrites a previously paired identity.

### Exact-run steering and retired inputs

Set `extra.gateway.sessionControl.steeringEnabled: true` in the Metiq daemon config to enable
`sessions.steerTarget` and `sessions.steerActive`. The target is a physical
`sessionId` plus the current `runId`; a stale physical ID is rejected, and
an ended or ambiguous run is not steerable. Supply an `idempotencyKey` for
each input; conflicting reuse is rejected. Metiq's accepted receipt means
durable admission to that run's mailbox, not that a model consumed the text.
The mailbox only drains at model boundaries, and targeted input never falls
back to a subsequent turn. When a run settles or authority is lost, unconsumed
inputs become retired and are never re-enqueued automatically.

`chat.steerNow` identifies the submitted input by its client idempotency key
(the source `runId`). It can cancel a native tool batch only if every planned
call declares cancellation safe. It does not abort the parent turn. An idle
run consumes queued text at its next normal model boundary. `retryQueued: true`
queries/retries admission of the same source without duplicating it.

`chat.pendingInputs.own` uses `operator.sessions.read` and a signed-in
profile. It lists retired caller-owned inputs, recovers text with `inputId`,
or dismisses retired IDs through `inputIds`. Recovery is available after
write access is revoked; it does not reveal the session or any other caller's
inputs. `chat.pendingInputs.dismiss` additionally requires current session
write access and the exact physical session ID. Neither operation dismisses
active inputs. Pending text survives a daemon restart for its physical
session; the bounded mailbox reclaims inputs older than 24 hours on admission
and never evicts a current pending input to admit another.

### Terminal client

Run `metiq chat` to create a gateway session (requires `sessions.create`).
Use `metiq chat --attach SESSION` to follow a session without printing its
existing history, or `metiq chat --resume SESSION` to print recent history
and follow new events. `/resume [SESSION]` reconciles the current session or
switches to another when idle. The command uses the configured gateway
WebSocket URL and token, with the same overrides as other gateway commands.

Enter one prompt per line. Draft chunks, replacement markers, tool activity
and operator prompts go to stderr. Final assistant messages go to stdout.
With piped stdin or `--non-tty`, ordinary prompt lines wait for the previous
run; EOF waits for a terminal event or reconciled history. Ctrl-C requests a
session-scoped abort while a run is active; Ctrl-C again exits.

Answer a pending prompt using the displayed `/approve` or `/answer` command.
The CLI re-lists prompts on reconnect and never auto-approves. Secret
questions require another client. Terminal chat's asynchronous line scanner can
read ahead on stdin (including pasted lines) while chat processes events. A
separate masked read would race that scanner; supporting secrets safely needs
a single terminal-input owner that can switch modes and restore echo on
cancellation. Non-TTY input cannot provide that guarantee.
`/steer TEXT` reads the exact target before submitting an input;
`/steer-now PHYSICAL_SESSION_ID INPUT_ID`, `/pending [INPUT_ID]` and
`/dismiss PHYSICAL_SESSION_ID INPUT_ID...` use the separate input operations.
Gateway steering and signed-in profile requirements still apply; a shared
token by itself does not supply a profile.

Resume does not replay mutations, tool events, or offline draft chunks.
If the gateway replaces the delta window, the terminal follows older history
pages until it finds the last-seen transcript entry or exhausts the available
active path. Recovered entries are replayed in transcript order and deduplicated
by entry ID. If the last-seen entry cannot be found, the terminal warns that
catch-up is incomplete.
