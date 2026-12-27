# Phase 1.10 memory feature dispositions

Reference: OpenClaw `6462ce248`, the same pin as the [behavioral gap matrix](behavioral-gap-matrix.md). Metiq uses native session identities and stores; it does not implement the OpenClaw worker, archive day-selection CLI, quotation matching or promotion database contract.

| Upstream feature | Disposition | Metiq behavior and verification |
| --- | --- | --- |
| Active memory (`extensions/active-memory/index.ts`) | `accepted-deviation` | Metiq already builds scoped file, session and index recall before reply in [`buildDynamicMemoryRecallContext`](../../cmd/metiqd/memory_prompt.go). The daemon does not construct `ActiveRecallAssembler` or expose `/active-memory on\|off\|status`. |
| Forget pipeline (`memory-forget-index-sources.ts`, `memory-forget-kernel.ts`) | `implemented` — native session forget | An authenticated `operator.admin` supplies the agent, session key and exact session ID. [`ForgetSession`](../../internal/memory/session_forget.go) durably marks the target before erasing its managed sources, then checkpoints completed stages. A pending receipt is **not** successful erasure. See [`TestSessionForgetRestartAndReplay`, `TestSessionForgetLocalVector`](../../internal/memory/session_forget_test.go), [`TestNostrMemoryForgetEOSEAndAcknowledgements`](../../internal/store/state/nostr_memory_forget_test.go) and [`TestAdvertisedMethodsDispatchWithScopes`](../../cmd/metiqd/gateway_catalog_dispatch_test.go). |
| Session tombstones and backfill/ingestion (`memory-session-tombstones.ts`, `session-backfill*.ts`, `session-ingestion.ts`) | `implemented` — native session admission | Both the physical ID and its routing key are retired; start a new conversation key to resume. The journal is separate from the reconstructable indexes. The daemon reapplies tombstones before exposing restored indexes. Native transcript/snapshot writes, extracted memory, SQLite imports and reindex writes, managed notes and exact summary recovery observe admission. Summary recovery uses the session registry, not a directory scan attributed to the requesting session. Existing per-record ingest/checkpoint and maintenance behavior remains event-driven. See [`TestSessionForgetRestartAndReplay`](../../internal/memory/session_forget_test.go) and [SQLite recovery tests](../../internal/memory/sqlite_recovery_test.go). |
| Standing intents and short-term promotion (`standing-intents-model.ts`, `short-term-promotion-memory-write.ts`) | `implemented` — conversation-scoped standing intents; native promotion retained | An identified write-scoped operator can arm/cancel a reminder for their authenticated Nostr DM conversation. Only a matching inbound DM from that sender, in that conversation and agent, can claim it. The default is 90 days, 24-hour cooldown and three fires, with at most three reminders per turn. Claims durably commit before the reminder is included as untrusted context; this is not tool execution or a delivery guarantee after a process crash. Existing promotion is independent. See [`TestStandingIntentScopeAndAtomicClaim`](../../internal/memory/session_forget_test.go). |
| Context-engine compaction watchdog and compacted-turn replay (`compaction-safety-timeout.ts`, `compaction-replay.ts`, `compaction-recovery-lifecycle-error.ts`) | `accepted-deviation` | 1.7 uses [admission and revision-fenced checkpoints](../../cmd/metiqd/session_memory_compact_integration.go) and [bounded overflow recovery](../../internal/context/compaction_planner.go), not the upstream watchdog or provider-state replay contract. |

## Native memory graph extensions (W9.5 and MG)

These are Metiq-specific deviations, not claims of upstream method parity.
The [gateway parity record](gateway-method-parity.json) lists the methods
under `metiq_extensions` separately from the pinned OpenClaw inventory.
See the [gateway contract](../protocols/gateway-v4-client-contract.md#memory-graph-and-replication).

- The native editor uses SQLite by default, or a portable JSON authority over supported non-SQLite projections. Startup migration binds trusted partitions, quarantines unbound rows and cross-partition assertions, and respects existing lifecycle guards. See [authority and migration](../concepts/memory.md#4-storage-backends).
- W9.5 consumes the lineage-order list and atomic put baseline; the graph contract adds recent snapshots, history and detail, filtered evidence, typed link/entity edits and value-free `memory.changed`. Pin-only edits do not create a new version. `canvas.deleted` still sends only `{id}`, with admission like `canvas.get`.
- Automatic graph prompt recall and model enrichment default on; opt out independently with `graph_prompt_recall: false` or `graph_model_enabled: false`. Deterministic curation has no separate off switch. `memory_graph` is one bounded tool response, not a gateway cursor session.
- Sync is opt-in and single-owner. This is encrypted NIP-AE plus the native companion log, not upstream-compatible shared storage. The agent and owner tags and relay traffic remain observable. Prefer a managed signer; key copy is a separate NIP-AB ceremony. [Device setup and removal](../concepts/memory.md#add-or-remove-a-device) covers moving a local key into a signer and why disconnect cannot erase previously synced text or revoke an exported key copy. Cross-owner/team graph sync is not implemented.

## Operator contract

```text
metiq memory forget --confirm <agentId> <sessionKey> <sessionId>
metiq memory intent-arm <agentId> <sessionKey> <sessionId> <id> <trigger> <reminder>
metiq memory intent-cancel <agentId> <sessionKey> <sessionId> <id>
```

`memory.forget` returns `status: complete` or `status: pending` with a receipt ID, owner, target, timestamps and completed source stages. Retry the **same** target as the **same** owner if pending. No retry worker polls for completion. Repeated successful requests return the existing receipt. `memory.get` and `memory.status` stay read-only. The legacy record-local `memory_forget` tool is not a session-erasure API.

| Erasure surface | Coverage |
| --- | --- |
| JSON index / JSON vector backend | Removes matching documents and vectors; invalidates JSON lexical/session search caches and removes pending hybrid repair entries. |
| SQLite | Transactionally records session and record tombstones; deletes matching legacy chunks and unified records/sources, both FTS projections via their triggers, vectors, content-hash embedding cache entries, recall/reindex bookkeeping, and attributable reflection/diary/outbox state. Reindex cannot reinsert those projections. |
| Managed markdown | Removes exact session notes and attributable durable topic files and managed project snapshots; regenerates vault entrypoints. Session provenance is now retained in new durable markdown. |
| Native transcript and session projections | Hides forgotten entries and snapshots from local readers immediately; removes owned transcript artifacts and managed archives, clears local compaction/recall projections and resets daemon context. |
| Nostr state projections | EOSE inventory from each configured state relay for the daemon's own session-tagged memory, transcript, lookup and snapshot addresses. Publishes NIP-09 address deletions using the saved manifest and a stable event ID per address. A `CLOSED` inventory, negative `OK` or missing acknowledgment leaves the receipt pending. |
| Other copies | No secure disk wipe; independent backups, provider caches, externally exported files, other authors' original messages and relay copies beyond the configured state relays cannot be certified erased. Relay `OK` confirms acceptance of a deletion request, not physical erasure or propagation. Unattributed legacy prose and copies under unrelated sessions cannot be safely matched and are outside the native session contract. External/unsupported configured memory backends are rejected before admission rather than silently skipped. |

Keep the lifecycle journal with the index directory when restoring or migrating the daemon. Restoring old data **without** that journal is not a supported erase-preserving restore.
