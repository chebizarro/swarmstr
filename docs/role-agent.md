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
  "git_author_name": "Fleet Worker",
  "git_author_email": "worker@example.org",
  "git_remote": "origin",
  "model": "ollama/your-installed-model",
  "model_base_url": "http://your-ollama-host:11434/v1"
}
```

Set the following fields for each role; the remaining fields are shared:

| Example instance | `role` | `workspace` | Turn capabilities |
|---|---|---|---|
| worker-1 | `worker` | `/workspace` | `read_file`, `write_file`, `git_status`, `git_diff`, `test_run`, `git_commit`, `git_push_task_branch`, `request_merge` |
| reviewer-1 | `reviewer` | `/workspace` (read-only mount) | `read_file` |
| foreman-1 | `foreman` | omit | Board escalation and answer, no claim |
| ops-1 | `ops` | omit | Board only by default; no host/deploy connector enabled |
| clerk-1 | `clerk` | omit | Board intake and reports |

All board signing and publishing is done by intake, not by a general-purpose
tool. A worker can commit and push only `task/<id>` for its current grant.
Start workers from the configured remote's default branch (record it in
`refs/remotes/<remote>/HEAD`) or their existing task branch. The remote defaults
to `origin` and must have one matching fetch/push endpoint. Configure
`git_author_name` and `git_author_email` for commits and supply credentials
through deployment Git configuration, not the profile or tool arguments.
Prepare a checkout on the default branch again before assigning a different
task. `request_merge` checks the live remote ref, then adds `branch` and
`commit` to the result comment with outcome `reported`. It does not merge,
close the task, or release the grant early. Tool
registration has an exact allowlist, and the existing `policy.ToolPolicy`
(default deny, named allow rules) is installed on the turn and execution
context. Models cannot change it. File access uses `os.Root` in the workspace.
Test runners execute repository code and are not a sandbox: only mount trusted
checkouts and use a restricted container without host credentials or host control
sockets. Expose only deployment Git credentials scoped to the task branches.
The Metiq tree does not expose a named, scoped Bahia/host deployment tool to
this profile; generic shell, generic Nostr send and unrestricted connectors
are not substitutes.

Install `roles/<role>/SKILL.md` and only the applicable
`services/<service>/SKILL.md` files under `skills_dir`. The board chooses service
profiles by task label (foreman uses `services/board`). `state_dir` holds intake
reconciliation markers, not user memory. Mount it writable and never share it
between instances.

For enrollment, supply a one-time invitation in the mode-0600 `bunker_file`
on tmpfs. An optional absolute `client_key_file` points to a pre-provisioned
mode-0600 file containing the hex NIP-46 client key. Otherwise Metiq creates
`state_dir/nip46-client.key` at first pairing. The adjacent
`<client-key-file>.session.json` (0600) contains the client fingerprint,
signer and identity public keys, and relays; it never contains the key or
invitation. Preserve both files across restarts. Once paired, Metiq does not
read the invitation again; the provisioner can remove it.

The client key can only ask the signer to sign within the signer's policy.
The identity key is never stored here. To revoke access, remove the client
at the signer. If the signer refuses the stored session, stop the agent,
remove the session metadata, and supply a new invitation before restarting.
Rotate the client key too if it was compromised. There is no raw identity
key fallback. Do not put the invitation in argv or JSON.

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
