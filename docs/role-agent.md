# Metiq fleet role agents

Run one instance per identity:

```sh
metiqd role-agent --config /run/role/profile.json
```

This starts only the board intake and Metiq's model/tool runtime. The profile
is read once. It neither starts nor loads personal bootstrap, identity or
persona files, DM or room channels, private memory, transcript storage, plugins,
the admin API, or gateway UI. Unknown fields (including personal settings set
to false) fail validation; there is no flag or turn input to add those surfaces.

Example configuration (replace both public keys and the model with the values
for your staging board and model service):

```json
{
  "role": "worker",
  "board": {
    "relay": "ws://board:3337",
    "relay_pubkey": "1111111111111111111111111111111111111111111111111111111111111111",
    "issuers": ["2222222222222222222222222222222222222222222222222222222222222222"]
  },
  "skills_dir": "/run/role/skills",
  "state_dir": "/state",
  "workspace": "/workspace",
  "bunker_file": "/run/role/bunker",
  "model": "ollama/your-installed-model",
  "model_base_url": "http://your-ollama-host:11434/v1"
}
```

Set the following fields for each role; the remaining fields are shared:

| Example instance | `role` | `workspace` | Turn capabilities |
|---|---|---|---|
| worker-1 | `worker` | `/workspace` | `read_file`, `write_file`, `git_status`, `git_diff`, `test_run` |
| reviewer-1 | `reviewer` | `/workspace` (read-only mount) | `read_file` |
| foreman-1 | `foreman` | omit | Board escalation and answer, no claim |
| ops-1 | `ops` | omit | Board only by default; no host/deploy connector enabled |
| clerk-1 | `clerk` | omit | Board intake and reports |

All board signing and publishing is done by intake, not by a general-purpose
tool. The worker's Git tools inspect the checkout, not push or merge it. Tool
registration has an exact allowlist, and the existing `policy.ToolPolicy`
(default deny, named allow rules) is installed on the turn and execution
context. Models cannot change it. File access uses `os.Root` in the workspace.
Test runners execute repository code: only mount trusted checkouts and use a
restricted container without host credentials or host control sockets.
The Metiq tree does not expose a named, scoped Bahia/host deployment tool to
this profile; generic shell, generic Nostr send and unrestricted connectors
are not substitutes.

Install `roles/<role>/SKILL.md` and only the applicable
`services/<service>/SKILL.md` files under `skills_dir`. The board chooses service
profiles by task label (foreman uses `services/board`). `state_dir` holds intake
reconciliation markers, not user memory. Mount it writable and never share it
between instances.

Supply a fresh NIP-46 bunker invitation in the mode-0600 `bunker_file` on
tmpfs. No identity or NIP-46 client private key is persisted by role mode.
The client key is process-local; after an exit a Signet provisioner must reissue
an invitation before relaunch. Keep the identity's board list membership and
Signet signing scopes separate. Do not put the invitation in argv or JSON.

`model` selects Metiq's existing provider; `model_base_url` is an optional
adapter-specific override (not all native adapters honor it). Provider credentials
come from the existing provider environment configuration. See
`internal/agent/provider_registry.go` and `internal/agent/provider.go` for
provider prefixes, default endpoints and credential variables. Generic
`model: "http"` without a base override uses `METIQ_AGENT_HTTP_URL` and, for
non-local endpoints, `METIQ_AGENT_HTTP_API_KEY`. A custom OpenAI-compatible
base uses its own adapter and API, not that generic HTTP wire format.

For disposable loopback rehearsals only, omit `bunker_file`, use `model:
"http"` and a loopback stub URL, and pass `--local-rehearsal` with a throwaway
signer on stdin. Never use that option on staging. The relay integration test
runs when `BOARD_RELAY_BINARY` points to the board-enabled relay.
