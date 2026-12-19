# Metiq in Zed (Agent Client Protocol v1)

This endpoint is newline-delimited stdio JSON-RPC, not [Nostr ACP](acp-over-fips-v1.md).
It uses a loopback-only daemon gateway tunnel authenticated with the configured
operator token. The CLI reads the token from bootstrap, not argv, and uses stdout
only for ACP. Use a literal loopback address in `--ws-url` if overriding it.

## Manual Zed check

1. Start a local metiqd with a working main agent, a loopback
   `gateway_ws_listen_addr`, and a nonempty `gateway_ws_token`. Do not expose the
   bootstrap file or paste its token into editor settings.
2. Follow [Zed's Custom Agents setup](https://zed.dev/docs/ai/external-agents#custom-agents).
   Add this to Zed settings, replacing the paths, and open a new external-agent
   thread for Metiq. Do not forward MCP servers to this agent.
   ```json
   {
     "agent_servers": {
       "Metiq": {
         "type": "custom",
         "command": "/absolute/path/to/metiq",
         "args": ["acp", "serve", "--bootstrap", "/absolute/path/to/bootstrap.json"]
       }
     }
   }
   ```
3. Ask for a short text response and confirm it appears. Change the thinking level
   or select a configured model where applicable. Open `dev: open acp logs` to
   check that the text update precedes the terminal prompt response.
4. For a permission check, configure the daemon's native `seatbelt` or `bwrap`
   sandbox with a dedicated absolute workspace and configure effective exec policy
   to **ask** for `bash_exec` on the main agent. Ask it to call that tool with
   `printf 'editor-acp-check'`. Deny the tool and confirm it did not execute.
   Repeat and cancel the turn while the permission card is open. Check for
   `stopReason: cancelled` and no execution, even if a late reply arrives.
5. Close the editor. Verify its `metiq acp serve` process exits and no shell is
   left running. While the daemon is still running, check that listing the same
   cwd and resuming a detached session permits a new prompt without replay.
   Use a protocol client to check session lifecycle methods if the Zed build
   does not surface them.

## Boundaries

The daemon advertises list, resume and close; prompt and cancel are base ACP
methods. It sends text updates and one-time permission requests. It offers no
in-protocol authentication, history replay/load, agent-supplied MCP servers,
editor file callbacks, or editor terminal callbacks. The editor cwd identifies
a session, not a daemon mount. The daemon shell tool cannot run on the host:
it passes effective policy and uses the daemon's configured native sandbox.
Permission timeout/disconnect denies an outstanding request (no ask fallback).

Editor session bindings and bounded text history are daemon-memory only. Close detaches and
cancels; resume attaches to an existing session with the original cwd and never
replays work. There are at most 128 retained sessions, and at most ten new or
reattach operations per minute for the local operator.

## Outbound adapters

The local ACP manager can select explicitly configured `codex` or `claude`
backends. Their reference releases are OpenClaw acpx's pins at `6462ce248`:
`@agentclientprotocol/codex-acp@2.3.0` and
`@agentclientprotocol/claude-agent-acp@0.99.1`. These are adapter endpoints,
not the ordinary Codex or Claude CLI. There is no agy, rewind, model-catalog,
or vendor CLI fallback. No packages are downloaded or started automatically
without explicit operator configuration.

In the daemon runtime configuration, under `extra.editor_acp_backends`, set
`codex` and/or `claude` to an object with `version`, `executable` (absolute
path) and `sha256` (64-character hex digest of the executable). The executable
and any dependencies must be operator-installed and remain immutable to
untrusted host actors; do not use a shared or editable checkout. The
`extra.sandbox` profile must be an enforcing native driver with an absolute
`workspace_dir` and `workspace_access: "read_only"`. The executable and
session cwd must be inside that workspace. The daemon checks the pin before
every launch and registers only adapters that complete ACP v1 `initialize`,
`session/new`, and a fixed no-tools startup prompt inside the selected
sandbox. Configuring an entry opts in to that one startup prompt; a failing
probe leaves the adapter unregistered.

The available native profiles do not grant networking or host credentials.
Seatbelt also does not grant subprocess creation. If a vendor distribution
cannot work within the enforcing profile, it remains unsupported; do not
substitute a host launch or relax the profile. The checked-in subprocess
fixtures exercise Codex-style `session/resume` and Claude-style `session/load`
wire flows, not live vendor/model conformance. Live acceptance must use the
exact candidate executable and verify a real prompt, denial, cancellation,
and child reaping in the intended sandbox.

Outbound approval requests use the daemon's existing `system` approval owner
(list with `approval.list`, resolve with `approval.resolve` and
`kind: "system"`). Only a one-time grant can select an adapter's
`allow_once` option; missing, late or mismatched decisions deny. No file or
terminal callbacks are offered to the adapter. A cancelled turn terminates
and reaps its sandboxed process; the next turn reattaches only if the adapter
advertised resume or load and the saved session is still available. No
process identifier, pipes, or live transport generation is serialized.
