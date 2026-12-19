# Phase 4.4 — hook reconciliation

Compared against OpenClaw `6462ce248`: `src/plugins/hook-types.ts` spells out 38 names and spreads five from `src/plugins/hook-model.types.ts`, for **43 actual entries**, rather than the plan's 39. Metiq declares 35, of which 33 share names (not necessarily behavior). Metiq-only declarations are `before_agent_start` and `subagent_spawning`. The following are the Phase 0.3 dispositions for the Phase 4.4 delta and any additional OpenClaw-only names. A declaration, a gateway event, and a native plugin emitter are different contracts.

| Native hook(s) | Disposition on this base |
| --- | --- |
| `message_sending` | Implemented; `cmd/metiqd/plugin_hooks_integration.go` invokes the existing pre-send mutation/rejection path. Earlier send-policy denies are not overridden. |
| `before_model_resolve`, `agent_turn_prepare`, `before_prompt_build`, `before_agent_reply`, `before_agent_finalize` | Deferred; Metiq declares the names, but no typed emission at these boundaries was found. `before_agent_start` is not equivalent. |
| `inbound_claim`, `tool_result_persist`, `before_message_write`, `subagent_delivery_target`, `heartbeat_prompt_contribution`, `cron_changed`, `before_dispatch`, `reply_dispatch` | Deferred; declared in Metiq with no typed emitter. |
| `before_install` | Deferred to 4.5; existing Metiq declaration only, no install-policy emitter or new mapping. |
| `resolve_exec_env` | Deferred; 4.1's sandbox environment enforcement is not a plugin emitter. A future contract has to reapply the sandbox's environment restrictions after any plugin contribution; no raw host environment may cross that boundary. |
| `before_channel_ingress`, `reply_payload_sending`, `run_stopped`, `subagent_progress`, `cron_reconciled`, `skill_changed` | Deferred; no equivalent typed plugin emitters on this checkout. `agent_end` and the runtime terminal signal are not `run_stopped`. |
| `before_agent_run`, `before_model_request`, `channel_pairing_requested` | Deferred; not in the original delta list. Existing pre-start/model and pairing paths do not emit these plugin events. |

## Claude compatibility

| Claude name | Typed Metiq event | Commit, cancellation and decision semantics |
| --- | --- | --- |
| `SessionEnd` | `HookSessionEnd` | Once per tracked session, after the session owner ends it. Caller cancellation can skip delivery; return values cannot undo the end. |
| `SubagentStart` | `HookSubagentSpawned` | After the run is registered, before child execution. Standalone delivery uses the spawning context; the daemon uses its post-commit registry callback independently of request cancellation. Rejections and mutations are ignored. This is not the pre-spawn policy hook. |
| `SubagentStop` | `HookSubagentEnded` | Only after a successful terminal transition; no duplicate or failed-write notification. Observes even child cancellation using a detached context and a bounded handler timeout. Return values cannot alter the result or durable record. The payload contains IDs and outcome, not raw runtime errors. The daemon adapts its post-commit registry notification; it does not emit from individual worker attempts. |
| `PreCompact`, `PostCompact` | Unsupported on this base | `before_compaction`/`after_compaction` are declarations, not emitted hooks on the assigned commit. Do not attach to a cleanup callback that does not own the compaction commit. |
| `PermissionRequest`, `PermissionDenied`, `Notification`, `PostToolUseFailure`, `StopFailure`, `InstructionsLoaded`, `ConfigChange`, `CwdChanged`, `FileChanged`, `WorktreeCreate`, `WorktreeRemove`, `TaskCreated`, `TaskCompleted`, `Elicitation`, `ElicitationResult` | Unsupported | No matching typed plugin emitters. A generic observer cannot be aliased to a failure-only event or used to grant permission. |

The existing `PreToolUse`, `PostToolUse`, `Stop` and `SessionStart` mappings remain. `UserPromptSubmit` now reports unsupported instead of silently declaring `agent_turn_prepare`, which is not emitted. Unsupported names fail manifest loading with the file and name in the error. The command runner retains its isolated sandbox and explicit environment; this mapping change does not activate automatic registration of Claude command handlers from installed plugins.

## Plugin approvals

`cmd/metiqd/control_rpc_plugin_surface.go` serves list, request, waitDecision and resolve with a durable ledger. `TestPluginApprovalRPCLifecycle` covers the control-RPC decision path. `internal/webui/src/js/gateway-client.js` subscribes to and handles `plugin.approval.requested` and `.resolved`, but the base has no corresponding backend event emitters. OpenClaw's `embedded-plugin-approval-broker.ts` notifies both events, and `server-broadcast-scopes.ts` gates them with `APPROVALS_SCOPE`. The tested Metiq control-RPC decision lifecycle is not WebSocket notification or authorization parity. No gateway event or authorization contracts changed here.
