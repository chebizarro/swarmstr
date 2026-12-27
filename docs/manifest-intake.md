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

## Direct board relay (opt-in)

For a node taking work directly from a board relay, remove `arbiter_pubkey`
and the legacy task/collection trust lists. For example:

```json
{
  "fleet_tasks": {
    "enabled": true,
    "board": {
      "relay": "wss://board.example",
      "relay_pubkey": "<relay grant-signer hex pubkey>",
      "issuers": ["<board owner hex pubkey>"]
    },
    "relays": ["wss://authorized-copy.example"],
    "intake": {
      "enabled": true,
      "roles": ["worker"],
      "skills_dir": "/path/to/cascadia-agent-skills",
      "max_concurrent": 1
    }
  }
}
```

Board mode and the arbiter are mutually exclusive. Restart after configuring.
Board mode uses the configured Metiq signer; it adds no signing credential.
`issuers` identifies the trusted role-list owners. `roles` defaults to
`["worker"]`; the signer also has to hold the task role on a signed list (or
be the owner under the board rules). `claim_unassigned: false` disables claims.
`skills_dir` defaults to `skills/` under the Metiq daemon state directory.
The intake loads `roles/<role>/SKILL.md` and, for a `service:<id>` label,
`services/<id>/SKILL.md` before claiming. Missing skills prevent dispatch.

A turn starts only after an accepted claim and a fresh verified grant for
the configured signer. The harness posts the turn's public report as a
task comment with role, task revision, grant, skill revision, model, and
outcome tags. Escalations tag `role:foreman` on the comment. A report containing
a full merge commit the turn verified closes the task with `commit:<sha>`
evidence, subject to board admission. The intake does not independently
verify the commit against a forge. The legacy arbiter tool path is not
started in board mode.

`relays` is optional in board mode. Configure only authorized copies. If
the board is unreachable, result comments and closes may go to a copy with
the same signed event ID; explicit relay refusals do not fall back. Claims
never go to copies. Copies serve reads but do not establish completeness or
authorize execution. As with legacy intake, an interrupted reserved turn is
not automatically replayed.

Run the live relay scenario with
`BOARD_RELAY_BINARY=/absolute/path/to/relay go test ./internal/tasks -run TestBoardIntakeRelayRace`.
