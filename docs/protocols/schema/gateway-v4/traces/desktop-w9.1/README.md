# Desktop W9.1 — Phase 9 handler evidence

The `*-handlers.jsonl` files and `handlers.jsonl` use the W1.1 expect/reply/push format. They are not socket replays. Run each named test with `go test ./cmd/metiqd -run '^TestName$' -count=1` and the given environment variable set to the absolute output path.

| File | Test | Output variable | Evidence |
|---|---|---|---|
| `handlers.jsonl` | `TestDesktopPhase9HandlerCapture` | `METIQ_DESKTOP_PHASE9_CAPTURE` | Real PTY and terminal handlers, canvas lifecycle, disposable memory store, local forget receipt with a fixture Nostr deletion projection, and session files; reveal substitutes the OS opener. |
| `talk-handlers.jsonl` | `TestDesktopPhase9TalkCapture` | `METIQ_DESKTOP_PHASE9_TALK_CAPTURE` | The legacy relay contract with fake voice and speech providers. Audio payloads are test byte canaries, not recorded or synthesized audio. |
| `worktree-handlers.jsonl` | `TestDesktopPhase9WorktreeCapture` | `METIQ_DESKTOP_PHASE9_WORKTREE_CAPTURE` | Branches, create/list/remove/restore/gc against disposable Git fixtures. |
| `mcp-handlers.jsonl` | `TestDesktopPhase9MCPGatewayCapture` | `METIQ_DESKTOP_PHASE9_MCP_CAPTURE` | All seven handle-scoped methods backed by a local Go MCP SDK server; the fixture tool returns a `ui://` result link. |
| `board-handlers.jsonl` | `TestDesktopPhase9BoardCapture` | `METIQ_DESKTOP_PHASE9_BOARD_CAPTURE` | Real ticket-scoped board handlers and a fixture plugin dispatcher. |
| `preview-handlers.jsonl` | `TestSessionFileTransportFencesAndRelease` | `METIQ_DESKTOP_PHASE9_PREVIEW_CAPTURE` | Actual preview and release handler results. The test also redeems and validates the preview; the trace does not record the ticket or real URL. |

Terminal/talk fixtures show the pre-DD9 compatibility payloads; later rows add capabilities without rewriting them. PTY chunk boundaries, IDs and timestamps may vary.

## Four open facts

1. **Terminal upload:** WS `Runtime.Start` defaults to a 1,048,576-byte aggregate message limit; `handleWS` sets the read limit and hello-ok publishes `policy.maxPayload`. `terminal.upload` separately limits decoded input to 16 MiB. With canonical padded base64, let `H` be the byte length of the final serialized request envelope with an empty `contentBase64` string (including escaped filename, session and request IDs). At the default limit, the largest raw upload is `min(16 MiB, 3 × floor((1,048,576 − H) / 4))`, less than 768 KiB. Use the negotiated limit and exact envelope length, not a fixed 768 KiB threshold.
2. **Canvas:** `canvas.update` and `canvas.delete` RPCs are both `operator.write` (inferred scope in `methods/descriptors.go`); `canvas.get` and `canvas.list` are `operator.read`. The existing `canvas.update` push is a shared Canvas Host broadcast via `main.go`, not an admin/write-scoped RPC and not filtered by canvas ID or session ownership. `canvas.delete` is only a method today: there is no delete push; `canvas.deleted` belongs to W9.5.
3. **Worktrees:** `worktrees.list` is `operator.read`. `handleWorktreesList` delegates to `Service.List`, which returns all non-removed records in the configured daemon registry; `ownerKind` and `ownerId` are metadata, not caller filters.
4. **Second connection:** the loopback `TestLiveGatewayClientConformance` with `METIQ_DESKTOP_PHASE9_MULTI_CONN=1` admits a second operator socket with the same paired credential and signer, while the first is still open. Both sockets successfully call `sessions.list`. This is paired loopback evidence, not transport-specific qualification for FIPS or remote deployments.

## Web bridge boundaries

`board-bridge.jsonl` records the messages exchanged with a sandboxed iframe in Chromium, using the actual dispatcher and sender-window check from `internal/webui/src/js/surfaces.js`. The test host uses the captured handler replies as its RPC transport. The host supplies the frame ticket, never the frame. The four calls are `prompt.authorize`, `data.read`, `action`, and `event`.

`mcp-bridge.jsonl` records the [MCP Apps lifecycle](https://apps.extensions.modelcontextprotocol.io/api/documents/overview.html) with a separate test host in Chromium. The upstream [Python SDK Clock server](https://github.com/modelcontextprotocol/python-sdk/blob/528341bdd3b0a60b68823050865b18243e6c49ac/docs_src/apps/tutorial001.py) negotiated Apps, provided the `ui://` document, and returned the tool result the browser rendered. `ui/initialize` uses the request ID in its reply; `ui/notifications/initialized` precedes the host input/result notifications. `tools/call` and `resources/read` are host-mediated; `ui/update-model-context` is not a generic RPC tunnel. The Clock surface only proves the initialize/data sequence: it does not exercise interactive requests, approvals, or native-client isolation.

**W9.8 compatibility boundary:** the upstream Clock declares `_meta.ui.resourceUri` on the **tool descriptor**; it does not embed a resource link in the tool result. Metiq's current view registry discovers apps from a **result** resource link or embed. The separate `mcp-handlers.jsonl` fixture uses the latter on purpose. Do not infer that the upstream Clock currently mints a Metiq view end-to-end or that approval routing has been qualified.

To reproduce the browser captures, copy `observe-bridges.py` and download the pinned upstream `docs_src/apps/tutorial001.py` as `clock.py` beside it in a disposable directory outside the checkout. Copy `board-handlers.jsonl` into a disposable traces directory. With a local Chromium binary, invoke:

```bash
uv run --no-project \
  --with 'mcp @ git+https://github.com/modelcontextprotocol/python-sdk@528341bdd3b0a60b68823050865b18243e6c49ac' \
  --with 'playwright==1.61.0' python /absolute/observe-bridges.py \
  /absolute/repository /absolute/traces --chromium /absolute/chromium
```

Use an isolated `HOME` and `UV_CACHE_DIR`. The script writes the two `*-bridge.jsonl` files to the provided trace directory.

## Coverage limits

W9.5 planned methods and delete push have no success fixtures. Standing intents use a synthetic Nostr conversation and do not send Nostr traffic. `wake` verifies RPC acceptance with a synthetic voice trigger, not wake-word detection. Non-relay talk transports are out of desktop scope. The existing `talk.speak` manager stages a daemon-local temp file as well as returning inline bytes. Clients should not depend on `audioPath`; no-audio-on-disk qualification for read-aloud is a follow-up, not established by this fixture. Manifest entries are disabled (`planned` or `unqualified`), not claims of client readiness.
