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
is a no-op. Pending deltas flush before the terminal event for their run.

## Admission and clients

The current protocol version is 4. Invalid ranges and non-overlapping ranges
receive deterministic connect errors containing the requested and supported
ranges. The embedded Web UI requests exactly `[4,4]`, verifies the negotiated
version, checks that `chat` is advertised, and explicitly calls
`events.subscribe` before enabling controls.

The UI deduplicates each `(sessionKey, runId)` by payload sequence, applies
replacement deltas, and handles all five terminal/non-terminal states without
consuming `chat.chunk` or `turn.*`.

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
