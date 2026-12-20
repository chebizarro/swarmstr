# Phase 4.6: MCP transports and local callbacks

- `http`, `sse` and inferred URLs use Streamable HTTP, as before. Use `sse-legacy` for legacy HTTP+SSE, or `stdio` for a local process. There is no fallback between transports. Configured and dynamic headers are injected only on the configured scheme/host/port. This applies to redirects and to the message endpoint announced by legacy SSE. Daemon OAuth uses a separate credential key for `sse-legacy`.
- `metiq mcp call --url https://example.org/mcp --tool search --arguments '{"q":"demo"}'` opens a dedicated, attended session. You can also select `--transport sse-legacy`, or use `--command` with repeated `--arg` flags for a trusted local MCP executable. This local command does not import daemon credentials or advertise access to workspace roots. The daemon’s pooled MCP connections do not negotiate callbacks.
- A form callback shows the proposed schema and accepts a JSON object, `decline`, or `cancel`. Never enter secrets into a form. A URL callback displays the requested HTTPS URL. Only typing `open` launches it; there is no automatic open or replay of the tool call. The remote service owns out-of-band completion.
- Sampling is off unless `--sample-model` selects an OpenAI model and the local operator has set `OPENAI_API_KEY`. The operator approves the displayed input before it is sent and separately approves release of the sampled text. No tool calls, history, workspace files, or daemon context are injected. The single-call session has a bounded callback count, input size and output token budget. Cancellation or disconnect retires the callback session.

## Shared daemon sessions

A paired operator device with `operator.approvals` calls `operator.input.list` with `{}` to opt its WebSocket into attended input. Start the turn on that connection via `chat.send` or `agent`. Callback-capable tool calls use their own MCP connection with the configured transport and origin-scoped auth; callbacks cannot be correlated safely across unrelated calls on a pooled connection. Daemon sampling is not negotiated. Other turn entry points do not acquire callback authority from viewers, observers or the model.

- The gateway sends `operator.input.requested` only to the attached connection. For `mcp-elicitation`, show the session/turn, MCP server, tool, and message as untrusted text. A form acceptance supplies a matching JSON object in `content`; never solicit secrets in forms. For URL mode show the complete HTTPS URL and require an explicit user action to open it. Send no content and do not auto-open or replay the tool.
- Send `operator.input.resolve` with the request `id` and `action` (`accept`, `decline`, or `cancel`). Only a pending request bound to that connection can be answered. With no attended client the callback declines; unanswered delivered requests cancel at their advertised deadline (up to one minute), or when the tool/turn ends. The live MCP connection must still exist; no prompts survive daemon restart.
- After reconnect, call `operator.input.list` again. Use its `pending` snapshot to reconcile live requests and discard stale cards. Only the same authorized device can reclaim a request, and only after its prior connection has disconnected. Reconcile events by ID; `operator.input.resolved` contains the terminal action, never form content. Do not retransmit an answer on reconnect without fresh user action.

## Read-only stdio server

```sh
metiq mcp serve --stdio --workspace ./my-workspace --allow README.md --allow docs/guide.md
```

Only explicitly named text snapshots are exposed by the `read_file` tool and `workspace:` resources. No allowlist means no files. Paths remain workspace-relative and bounded to the local workspace. `--policy` accepts a local Metiq tool-policy JSON file; an `ask` or `deny` decision blocks the snapshot because stdio serving is unattended. Stdout is protocol only. There are no daemon RPC, process execution, writes, or conversation resources. Conversation exposure is **planned**, not an option in v1. Item 4.6 identifies provenance from 4.3 and operator scopes as prerequisites but specifies no conversation allowlist, resource identifiers, or authorization and redaction rules. The server continues to expose only explicitly allowlisted workspace snapshots.
