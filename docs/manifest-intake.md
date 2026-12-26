# Manifest task intake

Enable intake on the Metiq node that signs as the worker. For example, in its
config (replace the placeholder key and relay):

```json
{
  "fleet_tasks": {
    "enabled": true,
    "relays": ["wss://fleet-relay.example"],
    "trusted_pubkeys": ["<arbiter hex pubkey>"],
    "trusted_collection_pubkeys": ["<arbiter hex pubkey>"],
    "arbiter_pubkey": "<arbiter hex pubkey>",
    "intake": { "enabled": true, "claim_unassigned": true, "max_concurrent": 1 }
  }
}
```

Restart metiqd after configuring it. Intake defaults to off. Once enabled,
`claim_unassigned` defaults to true and `max_concurrent` defaults to one.
The node reconciles the board after its initial EOSE and wakes on board
changes or when a turn finishes. An open task is ready only when all its
dependencies are known and closed. A task assigned to another worker is
not eligible.

With an arbiter configured, its signed kind-30900 state is authoritative.
The `fleet_tasks` tool uses ContextVM for claim, checkpoint, block,
`attempt_complete`, and close. Peer snapshot writes (including create and
handoff) are not available in this mode. A checkpoint or block uses
`task/update`, as in the Manifest CLI. A confirmed auto-claim starts the
turn; an unconfirmed claim does not. With `commit:<merge-sha>` evidence, close
completes the worker's own active execution attempt first, if one exists.
Otherwise it closes directly.

Intake records a local marker before it starts a turn. It does not
automatically replay a turn interrupted by a crash, because it cannot know
whether that turn already made changes. Reconcile interrupted work on the board
and in the target repository before resuming it manually.

The staging dual-write arbiter can reject back-to-back mutations with a
`V2 shadow mismatch` when it advances the projection timestamp but the
legacy callback uses wall-clock time. On this specific refusal, Metiq waits
1.5 seconds, fetches the latest signed revision, and retries that mutation
once. Other errors are not retried.
