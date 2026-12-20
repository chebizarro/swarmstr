# Phase 4.4 — hook reconciliation

Compared against OpenClaw `6462ce248`: `src/plugins/hook-types.ts` spells out 38 names and spreads five from `src/plugins/hook-model.types.ts`, for **43 actual entries**, rather than the plan's 39. Metiq declares 35, of which 33 share names (not necessarily behavior). Metiq-only declarations are `before_agent_start` and `subagent_spawning`. The following are the Phase 0.3 dispositions for the Phase 4.4 delta and any additional OpenClaw-only names. A declaration, a gateway event, and a native plugin emitter are different contracts.

| Native hook(s) | Current disposition |
| --- | --- |
| `message_sending` | Implemented; `cmd/metiqd/plugin_hooks_integration.go` invokes the existing pre-send mutation/rejection path. Earlier send-policy denies are not overridden. |
| `agent_turn_prepare` | Implemented once per prepared daemon turn, before provider execution or fallback. See below. |
| `before_model_resolve`, `before_prompt_build`, `before_agent_reply`, `before_agent_finalize` | Deferred; Metiq declares the names, but no typed emission at these boundaries was found. `before_agent_start` is not equivalent. |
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
| `PreCompact` | `HookBeforeCompaction` | Before the session-memory flush. A veto skips discretionary compaction; forced admission logs and ignores the veto. A string `annotation` can be stored on the checkpoint, but cannot alter the summary, budget, or pruning boundary. |
| `PostCompact` | `HookAfterCompaction` | Observes the committed projection or transcript checkpoint, even if the caller is canceled after commit. No event on a failed write or a projection no-op. Return values cannot change committed state. |
| `UserPromptSubmit` | `HookAgentTurnPrepare` | Observes the submitted prompt and history; can add context or veto before provider execution, but cannot rewrite persisted input or change tools, history, model, or identity. |
| `PermissionRequest`, `PermissionDenied`, `Notification`, `PostToolUseFailure`, `StopFailure`, `InstructionsLoaded`, `ConfigChange`, `CwdChanged`, `FileChanged`, `WorktreeCreate`, `WorktreeRemove`, `TaskCreated`, `TaskCompleted`, `Elicitation`, `ElicitationResult` | Unsupported | No matching typed plugin emitters. A generic observer cannot be aliased to a failure-only event or used to grant permission. |

Metiq still declares **35 native names**; this change wires three previously declaration-only names, not three new declarations. There are now **10 Claude name mappings** to emitted events. Unsupported names still fail manifest loading with the file and name in the error.

**Turn preparation.** [Pinned OpenClaw](https://github.com/openclaw/openclaw/blob/6462ce248/src/plugins/host-hook-turn-types.ts) defines `prompt`, `messages`, and `queuedInjections`, with only `prependContext` and `appendContext` contributions. Metiq follows those field names and context-only mutations; it supplies an empty injection list (no queued-injection producer) and projects history to role/text. The rejection envelope is Metiq-defined and preserves [Claude's prompt-blocking behavior](https://code.claude.com/docs/en/hooks#userpromptsubmit) at the model boundary. It does not roll back already committed inbound records. Inbound admission counts contributed context against its budget and does not rerun the hook after compaction.

**Compaction.** [Pinned OpenClaw](https://github.com/openclaw/openclaw/blob/6462ce248/src/plugins/hook-types.ts) supplies compaction counts and defines the phases as observers; [Claude](https://code.claude.com/docs/en/hooks#precompact) supplies the manual/auto trigger and allows vetoes. Metiq uses the trigger and committed summary fields (no custom instructions are accepted by the existing compact entry points). Metiq's checkpoint annotation is not Claude command stdout fed back as summarizer instructions. In particular, a forced admission veto does not turn recoverable context pressure into a failed turn. The actual engines' plain `Compact` method is a no-op on this base; periodic calls to it and separate memory-index maintenance are not conversation transitions. The durable projection paths (/compact and context admission) and the sessions.compact checkpoint path own the notifications, not post-compact cleanup. The memory.compact RPC has a pre-flush hook but its plain engine no-op does not emit PostCompact or create an annotated checkpoint.

**Installed Claude command handlers: deferred.** Manifest name normalization does not authorize command execution. Auto-registration would need explicit activation, Claude command input/output and matcher translation, and continued use of the isolated runner and explicit environment. Installing a plugin still does not start its Claude hook commands.

## Plugin approvals

The durable ledger now publishes `plugin.approval.requested` on request commit and `plugin.approval.resolved` on decision or expiry commit. Invalid operations, failed writes and duplicate terminal operations do not publish. Hello advertises both events; subscribed authenticated operators need `operator.approvals` when scopes are enforced. The events bypass the generic runtime observation buffer. This matches the event/scope split in pinned OpenClaw without changing Metiq control-RPC method scopes; delivery is live notification, not replay. Clients that do not advertise or consume these events can still use the control-RPC lifecycle. The v4 schema and behavior trace cover both payloads.
