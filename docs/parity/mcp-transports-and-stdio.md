# Phase 4.6: MCP transports and local callbacks

- `http`, `sse` and inferred URLs use Streamable HTTP, as before. Use `sse-legacy` for legacy HTTP+SSE, or `stdio` for a local process. There is no fallback between transports. Configured and dynamic headers are injected only on the configured scheme/host/port. This applies to redirects and to the message endpoint announced by legacy SSE. Daemon OAuth uses a separate credential key for `sse-legacy`.
- `metiq mcp call --url https://example.org/mcp --tool search --arguments '{"q":"demo"}'` opens a dedicated, attended session. You can also select `--transport sse-legacy`, or use `--command` with repeated `--arg` flags for a trusted local MCP executable. This local command does not import daemon credentials or advertise access to workspace roots. Shared daemon sessions do not negotiate callbacks.
- A form callback shows the proposed schema and accepts a JSON object, `decline`, or `cancel`. Never enter secrets into a form. A URL callback displays the requested HTTPS URL. Only typing `open` launches it; there is no automatic open or replay of the tool call. The remote service owns out-of-band completion.
- Sampling is off unless `--sample-model` selects an OpenAI model and the local operator has set `OPENAI_API_KEY`. The operator approves the displayed input before it is sent and separately approves release of the sampled text. No tool calls, history, workspace files, or daemon context are injected. The single-call session has a bounded callback count, input size and output token budget. Cancellation or disconnect retires the callback session.

## Read-only stdio server

```sh
metiq mcp serve --stdio --workspace ./my-workspace --allow README.md --allow docs/guide.md
```

Only explicitly named text snapshots are exposed by the `read_file` tool and `workspace:` resources. No allowlist means no files. Paths remain workspace-relative and bounded to the local workspace. `--policy` accepts a local Metiq tool-policy JSON file; an `ask` or `deny` decision blocks the snapshot because stdio serving is unattended. Stdout is protocol only. There are no daemon RPC, process execution, writes, or conversation resources. Conversation exposure is **planned**, not an option in v1.
