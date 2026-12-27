# Thete

Thete (provisional name) is a headless, single-turn stdio harness for Metiq's
provider runtime. The driver supplies the system instructions, task input and
workspace; it owns task selection, history, retries and result persistence.
Thete does not sign or publish Nostr events and does not connect to a task
board. There are no personas, bootstrap files, channels, private memory,
plugins, gateway, admin API, web UI, cron or onboarding.

Run `thete --policy /absolute/path/to/policy.json`. The transport is JSON-RPC
2.0 with one JSON object per line (2 MiB maximum per request, no batches).
Keep stdin open through the terminal response; EOF cancels an active turn.
Use distinct request IDs. One turn can run at a time; a second gets
`-32001`. Cancel is asynchronous: wait for the original run's result before
reusing the process. Cancellation does not roll back file or Git operations
already completed.

## Methods

- `initialize`: no parameters. Returns `version`, `tools` (all workspace tools built
  into the binary, not the deployment allowlist) and `providers` (adapter
  families, not a credential-readiness check).
- `turn.run`: requires `input`, `workspace`, `model` and a request ID.
  Optional: `instructions`, `provider_base_url`, `allowed_tools`,
  `tool_settings.git`, `outcomes`, and `limits`. Empty or omitted `allowed_tools`
  allows no policy-controlled tools. `model` is any model ID Metiq can route,
  hosted or local: a hosted family by name (`gpt-*`, `claude-*`, `gemini-*`,
  `mistral-*` ...), a registered provider prefix (`ollama/...`, `groq/...`,
  `openrouter/...` ...), or any other ID together with `provider_base_url`,
  which is then called as an OpenAI-compatible endpoint (for example a
  llama-server or vLLM on the local network). The base URL must be HTTPS, or
  plain HTTP to this machine or a private-network IP address; it is refused for
  Anthropic, Gemini and Cohere models, whose endpoints are fixed. An unrecognised
  model ID at a private address needs no credential; at any other address there
  is none to send, so the turn fails. The echo stub, the generic HTTP agent endpoint
  and Copilot are refused because they are not plain model APIs. Provider
  credentials are read by Metiq from the environment; only a trusted driver
  should control the endpoint, and over plain HTTP a hosted family's credential
  would travel unencrypted, so give a local model its own ID. `limits.max_steps` bounds tool-loop rounds
  (default 8, maximum 100); each round can contain multiple calls. The loop can
  sample once after the last allowed round to obtain final text but does not
  execute a further round. `limits.timeout_ms` defaults to 120000 and is
  capped at 3600000. `limits.context_window_tokens` is the model's context
  window, which sizes how much tool output the loop keeps; it defaults to the
  window Metiq knows for the model ID (200000 for an unknown ID), so set it for
  a model served with a smaller window, such as a local one (minimum 2048).
  An optional `outcomes` list declares `{"name":"done","description":"Work is complete"}`
  entries with unique, non-blank names. A nonempty list enables the built-in
  `finish_turn(outcome, text)` tool regardless of `allowed_tools`. The model
  can choose only a declared name. A valid call ends the turn immediately,
  without another model sample or any later calls in the same batch.
- `turn.cancel`: no parameters. Returns `cancelled` indicating whether
  cancellation was requested for an active turn. A notification also works.

The run result contains `text`, `outcome` (`completed`, `failed`,
`cancelled`, `limit`), `declared_outcome` (the selected name, or an empty
string if none was selected), `model`, optional reported `usage`, and
`tool_calls` with `name`, `arguments`, `success`, and `duration_ms`.
When the model uses `finish_turn`, its `text` argument is the final text.
Argument values in receipts are withheld, not selectively included. `completed` means
the model finished, not that all tools succeeded. The driver must check
tool receipts and verify any required workspace effects independently.

Example exchange with a policy allowing `read_file`:

```text
-> {"jsonrpc":"2.0","id":1,"method":"initialize"}
<- {"jsonrpc":"2.0","id":1,"result":{"version":"0.1.0","tools":["read_file","write_file","git_status","git_diff","test_run","git_commit","git_push"],"providers":["openai","anthropic","gemini"]}}
-> {"jsonrpc":"2.0","id":2,"method":"turn.run","params":{"instructions":"Read note.txt; give its first line.","input":"Summarize the note.","workspace":"/work/checkout","model":"gpt-4o","allowed_tools":["read_file"],"limits":{"max_steps":2,"timeout_ms":20000}}}
<- {"jsonrpc":"2.0","id":2,"result":{"text":"Release notes","outcome":"completed","declared_outcome":"","model":"gpt-4o","usage":{"input_tokens":114,"output_tokens":11},"tool_calls":[{"name":"read_file","arguments":{"redacted":"[REDACTED]"},"success":true,"duration_ms":1}]}}
```

## Host policy and workspace

```json
{
  "tools": ["read_file", "write_file", "git_status", "git_diff", "test_run", "git_commit", "git_push"],
  "remotes": {"origin":"ssh://git@forge.example.invalid/team/project.git"},
  "tool_settings": {
    "git": {"branch":"task/*","author_name":"Thete","author_email":"thete@example.invalid"},
    "test_command": ["/opt/runner/bin/run-workspace-tests", "unit"]
  }
}
```

Omit the policy to deny every tool. The allowlist is intersected with the
turn's list. To enable a Git write tool, the turn's `tool_settings.git`
must match the host's branch policy and fixed author, and select a name from the host
`remotes` map (for example, `"remote":"origin"`). The turn cannot supply a
URL. The host may specify either an exact branch or a single trailing
`*` as a prefix pattern (e.g. `task/*`). The turn must supply a valid,
exact branch name, never a pattern. The checkout must already be on the
authorized branch and have exactly one effective fetch URL and one effective
push URL for that remote, both
identical to the policy entry. Entries may be absolute local paths or Git
transport URLs, including HTTPS, SSH and helper schemes such as `nostr://`
when the deployment has the corresponding helper.

Thete queries the selected remote's live symbolic HEAD before mutating Git.
It refuses an unresolved HEAD or the default branch. It never creates or
switches branches, amends, forces, mirrors, pushes tags, or changes Git
configuration. It pushes one explicit branch refspec and accepts no
model-provided push options. Client hooks are disabled; a forge controls its own
server-side hooks. Git inherits deployment authentication and helper settings
with terminal prompts disabled and the turn deadline enforced. Thete supplies
no credentials and excludes raw transport diagnostics (including URL userinfo)
from failures. Configure credentials outside the URL where possible.

`read_file(path)` and `write_file(path, content)` accept relative paths;
they reject traversal, Git metadata paths, symlinks and hard links.
`git_status()` and `git_diff()` accept no model arguments.
`git_commit(message)` stages all changes in the checkout before committing.
`git_push()` and `test_run()` accept no model arguments. `test_run()` returns
the test command's standard output and standard error to the model, whether
the command passes or fails. There is no shell or general-purpose network tool.

The driver must provide an exclusive workspace with trusted Git metadata and
host-approved remotes; do not share the checkout with concurrent writers.
The process is not an OS sandbox. Tests execute workspace code, so enable
`test_run` only with an operator-owned test runner and appropriate OS-level
isolation (including network and filesystem restrictions for untrusted
tests). Do not place private files in the workspace or grant the process access
to other tenants' data.
