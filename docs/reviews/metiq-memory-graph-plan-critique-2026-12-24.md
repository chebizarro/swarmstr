# Critique: Metiq Memory Graph plan (2026-12-24)

Reviewed: `docs/plans/metiq-memory-graph-2026-12-24.md` (the plan), against the planning export `prompt-exports/oracle-plan-2026-12-24-135930-deep-plan-memory-rel-0c6a.md` (lines 130–356), the cited code, `AGENTS.md`, and desktop plan rows DD9 (phase 10), W9.5, W10.1, W10.2, G10. Plan only; no code or plan text was changed.

## Verdict

The plan follows the export closely and honours all six user decisions in substance. Most of its code citations are accurate. It is **not ready to turn into Beads issues yet**. Three defects would make the replication and paging designs wrong as written:

- Nostr checkpoints depend on `since`, but events are signed once, so their `created_at` is fixed at signing time.
- SQLite has nowhere to store staged sync operations or logical counters.
- The `memory.list` cursor runs over a set of heads that changes under it.

Several major problems also need fixing in the plan text: error mapping, the AUTH identity, missing summary fields, the order of rows MG2.3 and MG3.1, how legacy partitions are derived, and advertising `memory.graph.get` before its bounds exist. None of these needs a new feature.

## Findings

### Blockers

**1. §3.7 "Daemon transport" and "Outbound delivery": sync never recovers delayed operations.**
- *Problem.* Events are signed once and resent unchanged (§3.7 "Sign once per operation"; "On restart, resend unacknowledged signed events"), so `created_at` is the time of first signing. Receivers filter with `since` set to the checkpoint minus an overlap (§3.7 guardrail table, "a `since` from the checkpoint on reconnect"). Relays apply `since` to live REQs too. Example: a device that was offline for a day publishes its backlog with yesterday's `created_at`. Every peer whose REQ carries a later `since` never receives those events, live or after reconnect, until someone runs an explicit repair.
- *Second source of the same failure.* The pool already rewrites `since` itself on reconnect, to `latest-2`, where `latest` is the newest delivered `created_at` (`internal/nostr/relaypool/pool.go:236-248`).
- *Why it matters.* Convergence (MG6.2) and "restart resends" (MG6.4) both fail silently.
- *Change.* Pick one rule and state it:
  - (a) Re-sign a fresh event, with a new `created_at`, each time an unacknowledged operation is resent after restart or after an outage. Rely on operation-ID dedupe. Redefine "same body" as the same **decrypted** envelope, because NIP-44 ciphertext differs on every encryption.
  - or (b) Never put `since` on the namespace REQ beyond a fixed, documented skew bound. Define "overlap" as that bound and state that a peer's backlog older than it needs repair.
- *Other text to update.* The skew bound replaces the undefined "minus an overlap". Fix the "Addressable-event semantics" row and the "incompatible body at the same address" rule to match. Add a two-profile test to MG6.4: an offline backlog published after the peer has checkpointed.

**2. §3.3 SQLite v2 schema and §3.7 "Apply and converge": the SQLite store cannot hold what convergence needs.**
- *Problem.* The portable store has a `sync_operations` collection (§3.3 "Portable JSON store"). SQLite has no matching table. It has only `memory_graph_sync_objects`, `_deliveries` and `_seen` (§3.3 table; the same gap is in the export at line 217).
- *Columns with no home in any SQLite table:*
  - the staged operation body;
  - its missing-dependency index ("indexed by the missing ID");
  - the per-object logical counter (§3.7 "greatest `(logical counter, operation UUID)`", "one above the largest observed");
  - predecessor operation IDs;
  - the losing branches kept "for review".
- *Why it matters.* MG6.2 cannot reach parity between the two stores. Its Done-when ("both stores apply operations idempotently") cannot be met.
- *Change.* Add `memory_graph_sync_operations` with these columns:
  - primary key `(namespace, operation_id)`;
  - `object_kind`, `object_id`, `logical_counter`, `predecessors_json`, `envelope_json`, `state` (`pending|applied|revoked|conflict`), `created_at`.
  - Add a `memory_graph_sync_pending(namespace, missing_object_id, operation_id)` index table.
  - Add `logical_counter` to `memory_graph_sync_objects`.
  - Name them in MG6.2's key files.

**3. §3.5 Paging and open question 6: the `memory.list` cursor misses or repeats records.**
- *Problem.* The list holds "authorized current versions", ordered by version ID, with an after-ID cursor, and "never materializes the full list". Version IDs are random UUIDs (`record.go:192`), and every edit gives the head a new ID (§3.1 Versions).
- *Effect.* A record edited during paging can appear twice (old ID on page 1, new ID on page 3) or not at all. Pin, tag and confidence changes also create versions, so this happens on ordinary edits.
- *No guard applies.* The snapshot-invalidation rule applies only to graph snapshots. The stale-cursor rule covers only "visibility loss or selector mismatch".
- *Open question 6 has the same flaw.* Its claim that `(updatedAt,id)` is stable "because versions are immutable" ignores that the head set changes.
- *Change.* Order `memory.list` by `lineage_id` and use an after-lineage cursor; resolve the head at read time. A lineage keeps its position across edits. Reword open question 6 to match.

### Major

**4. §3.5 Errors table and §8 row 1: the error contract ignores how errors are actually mapped.**
- *The existing mechanism.* Handler errors reach the client through `mapGatewayWSError` (`cmd/metiqd/control_rpc_transport.go:224-250`). It matches substrings: messages containing "forbidden" or "unauthorized" become `NOT_LINKED`; anything unmatched becomes `UNAVAILABLE`. For example, "private memory unavailable to this caller" (`control_rpc_memory_provider.go:77`) comes out as `UNAVAILABLE`.
- *A convention the plan ignores.* Compare-and-set conflicts already have a typed error, `methods.PreconditionConflictError`. It maps to `INVALID_REQUEST` with snake_case details `resource/expected_version/current_version` (`:229-237`). The plan invents `MEMORY_CONFLICT` instead.
- *Admin check is not guaranteed by scope alone.* The runtime scope check runs only when `principal.ScopesEnforced` is set (`internal/gateway/ws/runtime.go:1608`). So `MemoryLinkRequiresAdmin` needs a handler-level check. The export's "insufficient grant → FORBIDDEN" was dropped with no replacement row.
- *Change.*
  - Add `cmd/metiqd/control_rpc_transport.go` to the file impact and to MG3.2.
  - Return typed errors that the mapper translates.
  - Reuse `PreconditionConflictError` for stale head or revision, or justify a parallel shape.
  - Add a row: "caller lacks admin or private-memory admission → `INVALID_REQUEST`, `details.code` `MEMORY_FORBIDDEN`" (or an explicitly chosen code), enforced in the handler.

**5. §3.7 "Namespace, key and relays", "Daemon transport" and guardrail row "NIP-42 AUTH": one pool cannot authenticate as two keys.**
- *Problem.* The pool has a single pool-wide `AuthRequiredHandler` (`pool.go:24`), and connections are shared per URL (`pool.go:201`, `p.endpoint(url)`). A namespace key cannot AUTH on the daemon's pool or on a connection another key has authenticated.
- *Change.* State that each namespace owns a dedicated `relaypool.Pool` whose `AuthRequiredHandler` signs with the namespace key. The precedent is `internal/nostr/nip46/transport.go:32-33`. MG6.4 owns it; add "AUTH is signed by the namespace key" to its Done-when.

**6. §3.1 Versions vs §3.7 "Apply and converge": two head rules contradict.**
- §3.1: "Never fall back to an older version when the head is hidden, expired or forgotten."
- §3.7: the head is the greatest eligible sibling, and a revocation "permanently denies" one object.
- *Gap.* Nothing says what a receiver shows when the winning head operation is revoked. Under §3.7 the lineage falls back to the next sibling, which §3.1 forbids.
- *Change.* State that revoking the selected head makes the lineage unavailable, consistent with §3.1. A sibling becomes head only through a new operation. Add this case to MG6.5.

**7. §3.5 Shapes: `RecordSummary` cannot drive the editor the desktop plan promises.**
- *Problem.* `RecordSummary` is `id, lineageId, type, scope, subject, summary, tags, updatedAt, reference`. It has no confidence, pinned, durable, validity window, origin or source, or taint.
- *Conflicts.*
  - `memory.put` inherits omitted fields, so a client cannot show or deliberately keep values it never received.
  - Desktop W9.13 promises a "detail with provenance and the supersession chain".
  - DD9 promises "a detail view with provenance".
- *Change.* Add to `RecordSummary`, or to a `RecordDetail` returned by `memory.put` and by `memory.graph.get` nodes: `confidence`, `pinned`, `durable`, `validFrom`, `validUntil`, `origin` (class only), `sourceKind`, `tainted`. Keep private paths and session IDs out.

**8. §7 rows MG3.2 and MG3.3: graph methods are advertised before their bounds exist.**
- *Problem.* MG3.2 makes `memory.graph.get` callable and advertised. The caps, cursors and frame-size guard land later, in MG3.3. That breaks the plan's own rule ("No row advertises a capability it has not implemented") and allows unbounded responses in between.
- *Lost from the export.* MG3 in the export landed these together ("atomically with schema coverage", export line 348).
- *Change.* Either move advertisement of `memory.graph.get` into MG3.3's Done-when, or merge the paging work into MG3.2 and split MG3.2 by method instead: (list, put, get-history) and (graph, link, entity).

**9. §7 rows MG2.3 and MG3.1: rows in the wrong order.**
- *Problem.* MG2.3's Done-when requires every projection hit to be "hydrated and **authorized** before use" and "no … unauthorized item". The authorization gate only exists after MG3.1, which comes later and depends on MG2.2, not MG2.3. MG3.1 is also what moves `memory.search` (a projection read, `control_rpc_ops.go:180`) onto the gate.
- *Change.* Limit MG2.3 to "hydrated against the authority; no deleted or superseded item". Move the "authorized" clause into MG3.1, and make MG3.1 depend on MG2.3.

**10. §1 "Recall and visibility", §3.1 "Lineage and partition", MG1.1 and MG1.4: where legacy partitions come from is misstated, so migration is under-specified.**
- *What the code does.* Automatic recall's `MatchScope` requires a `memory_scope:<scope>` keyword and a `memory_agent:<agentID>` keyword for **every** scope (`internal/memory/scope.go:11-13,96-101`). So agent ownership **is** enforced in prompt recall, contrary to §1 ("`session`, `agent` and `team` are labels").
- *Where the binding lives.* Today's partition binding is these keywords plus `memory_workspace:<dir>`. `NormalizeMemoryRecord` lowercases all keywords (`record.go:213,565`). So stored agent IDs and workspace paths are lowercased, and case-distinct paths collide.
- *Change.*
  - Correct §1.
  - Name these keywords as the legacy binding source in §3.3 Migration and MG1.1.
  - State that a lowercased workspace or agent that does not match exactly one configured value is ambiguous and goes to quarantine.
  - Add a fixture for this to MG1.4.

**11. §3.7 "Apply and converge" and MG6.2: the pending bound contradicts itself and has no recovery trigger.**
- *Problem.* "Stop admission … do not silently discard". MG6.2 says "stops admission without discarding". An event received while admission is stopped *is* discarded unless it is persisted, and the live REQ never re-delivers it.
- *Change.* State that while the bound is exhausted, the per-relay checkpoint is frozen. When the pending count falls below a low-water mark (an event, not a timer), the worker closes the REQ and re-issues it from the frozen checkpoint. Put this in MG6.4's Done-when.

**12. §3.3 Atomic update and MG1.3: the export's proof that an update never leaves a half-linked pair was moved to the wrong row.**
- *Export.* MG1's exit proof was "SQL `RAISE(ABORT)` leaves no half-linked change" (export line 346), meaning the update path.
- *Plan.* The fault proof sits in MG1.2, against the graph executor, before the atomic update (MG1.3) exists. MG1.3 has no fault proof.
- *Change.* Add to MG1.3: "a `RAISE(ABORT)` trigger on the successor insert leaves the predecessor, the head, the FTS index and the evidence unchanged."

**13. §3.5 Agent tools and CLI, MG3.5: the SQLite authority lock is never defined.**
- *Problem.* "Standalone local commands … take the same authority lock and refuse to mutate while a daemon holds it." Only the JSON store's lock is defined (§3.3). SQLite has no such lock today; the CLI opens the database directly (`cmd/metiq/memory_cmd.go`).
- *Change.*
  - Define one OS advisory lock on a sibling file for both authorities: `flock` on Unix, `LockFileEx` on Windows (Windows is in scope through the desktop plan). The daemon holds it shared or exclusive; a standalone mutation needs it exclusive.
  - State that crash recovery relies on the OS releasing the lock, not on whether the file exists.
  - MG2.1 owns the lock; MG3.5 tests it.

**14. §3.3 Constraints, and §8 change 1 (reasoning): the no-foreign-keys rationale is weaker than stated, and there is an unstated pool bug.**
- *Bug.* The DSN uses mattn-style parameters `_busy_timeout`, `_journal_mode`, `_synchronous` (`internal/memory/sqlite.go:205-207`). `modernc.org/sqlite` reads only `_pragma=` (module `sqlite.go:922`). So `busy_timeout` and `synchronous` apply only to the one connection that runs the `Exec` at `:216`. WAL mode is stored in the file, so it does persist.
- *Effects.*
  - Foreign keys *could* be enabled pool-wide with `_pragma=foreign_keys(1)`. The valid reason to avoid them is out-of-order remote and legacy evidence.
  - Compare-and-set transactions on other pooled connections run with `busy_timeout=0`.
- *Change.* Keep "no foreign keys", but give only the out-of-order reason. Add to MG1.2: move the pragmas to `_pragma=` DSN parameters, and open mutation transactions as `BEGIN IMMEDIATE` (`_txlock=immediate`).

**15. §3.5 `memory.changed`, MG3.4: changes to session and profile permissions have no producer.**
- *Problem.* The design says delivery also covers "session and profile authorization changes". Those changes produce no memory commit receipt. Nothing connects `session.sharing`, `sessions.changed` or profile changes to the memory invalidation path.
- *Change.* Add to MG3.4: those transitions trigger a re-evaluation for each connection, and a one-time `memory.changed`. Name the source hooks: session coordinator sharing events and user-profile changes.

### Minor

16. **Factual corrections** (each one feeds an implementer's mental model):
    - §1 l.76: `memoryRecordSelectSQL` is defined in `diagnostics.go:518`, not `sqlite_unified.go`.
      - Missed callers: `internal/memory/vector_retrieval.go:228-240` and `diagnostics.go:466`.
      - `GetMemoryRecord` (`sqlite_unified.go:503-510`) and `queryMemoryRecordsLike` (`:466-480`) list their columns inline.
      - Raw `memory_records` SQL also appears in `promotion.go:719`, `session_forget.go:174` and `maintenance.go:81-99`.
      - Add `vector_retrieval.go`, `session_forget.go` and `promotion.go` to MG1.3's key files.
    - §1 l.80: the update also reads *outside* `b.mu` (`sqlite_unified.go:522` → `GetMemoryRecord`; each `WriteMemoryRecord` takes its own lock at `:346`). Non-text patches (tags, subject, pin, confidence and **scope**, `applyRecordPatch` `:995-1030`) overwrite the same ID in place.
    - §1 l.73: see finding 14. The DSN pragmas are ignored, so the pragmas are applied on one connection only.
    - §1 l.135: `MaxPayloadSize` is a `RuntimeOptions` default (`opts.MaxPayloadSize = 1 << 20`, `runtime.go:229-230`) and can be configured; it is not a constant. §3.5 "1 MiB (or a lower negotiated cap)" should read "the runtime's configured `MaxPayloadSize`".
    - §1 l.137: the cited range `schema_sessions_catalog.go:109-138` shows only limit validation; I could not confirm a `{v, offset}` cursor there. Existing `nextCursor` fields are `omitempty` (`:40,64`), so the end of a list is an *absent* field. §3.5's "`nextCursor: null` marks the end" departs from that convention; state the choice explicitly.
    - §1 l.125: `memory.get` returns a successful `status:"not_found"` reply, not an error (`control_rpc_memory_provider.go:84-104`). `memory.search` has no `authenticatedGatewayOperator` check at all (`control_rpc_ops.go:171-180`). Moving search behind the gate therefore also cuts off non-WebSocket control-RPC callers; say so in §5 "Privacy tightening".
    - §1 l.100: enqueuing to the existing outbox enforces a pending-depth cap by marking the **oldest** pending rows failed (`nostr_outbox.go:140-180`). §3.7 should say this function must not be reused for v2 deliveries or revocations. Also, `SetMemoryPayloadEncryptor` has no daemon caller despite its comment (`sqlite.go:102-120`).
    - §1 l.107: also record that `runSubscription` already dedupes by event ID and rewrites `since` on reconnect (`pool.go:212-248`). The new seam must expose that rewrite or turn it off for namespace subscriptions (see finding 1).
    - §1 l.116: `DetectContradictions` is a `CurationManager` method over its in-memory `topics` (`curation.go:596-603`), not a pure function. Its severity is the constant `0.5` (`:645`). "Three shared long words" actually counts matching word pairs, so repeated words count more than once. `NewCurationManager` has no production caller. §3.6 should say "extract the heuristic into a pure function over claim views" and note that curation links always have confidence 0.5.
    - §1 l.87: the backend is a single choice. `qdrant`, `local-vector` and `json-fts` installs have no SQLite (`cmd/metiqd/main.go:1411-1495`). A failed SQLite open today falls back to `json-fts` (`:1496-1503`). §3.3 should add a table mapping each configured `backend` value to its authority, and state that a failed configured SQLite now yields `unavailable` (a behaviour change).
    - §1 l.123: `IsMemoryInjectionEligible` takes `IndexedMemory`, not `MemoryRecord` (`record.go:376`). Taint is just two flags (`ExternalTool`, `Network`).
    - §1 l.143: `sqlite_unified.go:270-320` is `BackfillUnifiedFromChunks`. The guard against replay overwriting typed records is at `sqlite.go:503-515`.
17. **§3.1 Versions: pin, confidence and tag changes create new versions.** Each toggle mints a new record ID: a new Markdown file, a new sync operation, a projection rebuild, and every held `memory.get` reference breaks. MG3.1 claims "old `memory.get` revision references still resolve". State whether `memory.get` on a non-head version ID returns `not_found` (current behaviour, `control_rpc_memory_provider.go:91`) or the lineage head, and align MG3.1.
18. **§3.1 "A partition move is a new lineage": the edit paths that can change scope are unspecified.** `memory_update` accepts `patch.scope` today (`sqlite_unified.go:1010-1013`), and `memory.put` edits accept `scope`. Say whether a scope change on edit is rejected (`MEMORY_CONFLICT` / `INVALID_REQUEST`) or creates a new lineage that supersedes the old one across lineages.
19. **§3.5 method registration list: two existing mechanisms are omitted.**
    - New mutating methods need a replay policy (`methods.ControlMethodReplayPolicy`, `method_registry.go:591`).
    - They need a decision on `ControlPlaneWrite`. The daemon sets `ControlWriteLimitPerMin: 3` (`main.go:7218`), which would throttle a graph editor.
    - "Advertised only when the authority is initialized" can only be decided at startup. `SupportedMethods` and `AllPushEvents` are static (`method_registry.go:632`, `event_bus.go:181`); the precedent is `methods.WithMeetingTranscriptMethods` (`main.go:7196`). State that a later `migrations.memory.apply` needs a restart before the methods are advertised.
20. **§3.6 Graph recall step 3: `base` is undefined for nodes reached by expansion.** These nodes have no BM25 rank, and `rankMemoryRecords` takes a `ranks` slice (`ranking.go:85`). The normalization of `seedStrength` for lexical seeds is also unspecified. Define both (for example, BM25 component 0 for non-seeds; min-max normalization within the seed set) so that the "two-hop answer" fixture can be met deterministically.
21. **§3.6 Model enrichment worker: no backlog policy.** At 24 calls per hour and up to 2 per version, throughput is at most 12 versions per hour. Turning it on for an existing store gives a backlog of weeks. State the order (newest heads first), that work for a non-head version is dropped when it is dequeued, and the maximum depth of the work queue.
22. **§3.3 Forget and compaction: no per-mode effect table.** Specify, for `soft_delete`, `local_only` (which today leaves the typed row visible, `sqlite.go:860-886`) and session erasure, the effect on: the version, the lineage head, links whose evidence is that version, mentions, Markdown, projections, and sync (revoke yes or no).
23. **§3.7 "Use only explicitly configured `wss` relays": a change from the export that §8 does not list.** The export said "Prefer". This rule excludes `ws://` fixture relays used in tests. List the change in §8 and allow loopback `ws://` in tests. Also specify what happens on NIP-11 results such as `auth_required`, `restricted_writes` and `payment_required`.
24. **§3.7: no retention rule for `memory_graph_sync_seen`.** It grows without limit. State that dedupe by operation ID in sync objects (or operations) is authoritative, and that seen rows can be pruned after their checkpoint.
25. **§7 Execution index: design content with no owning row.**
    - Consistency validation in `doctor.memory.status` (§3.3 Constraints): no row.
    - "Gate reflection candidate listing and apply by visible evidence" (§3.5): no row. Add it to MG3.1 or MG4.2.
    - Pre-upgrade backup (§5 "Rollback is a restore"): no row. Add to MG1.4: take a WAL-consistent backup before stamping v2, reusing the existing `backup_enabled` path (`main.go:1434`).
    - Exposing `GraphStatus` in `memory.status` / `doctor.memory.status`: not owned. Add it to MG2.2 or MG3.2.
26. **§7 row sizes.** MG3.2 (six methods plus schemas, fixtures and a trace) and MG1.3 (atomic update, every scanner caller, every inventoried writer) are each larger than their sizes; MG1.3 is marked M. Split MG3.2 as in finding 8 and resize MG1.3 to L.
27. **§7: the G10 test names are not owned by the rows that write them.** MG-C runs all four, but MG3.2 and MG3.3 describe their behaviour without naming them. Name `MemoryGraphHidesEdgeToInvisibleRecord`, `MemoryLinkRequiresAdmin` and `MemoryLinkEditSupersedesNotRewrites` in MG3.2, and `MemoryGraphPagesLargeNeighbourhood` in MG3.3, so each test is written in exactly one row.

### Conflicts with the user decisions and the desktop plan

28. **Desktop rows W10.1 and W9.5: a dependency knot.**
    - Desktop W10.1 depends on W9.5 (desktop plan l.974, l.1006).
    - The plan proposes that W9.5 wait for MG1.3 (§7 "Relation to the desktop plan").
    - So W10.1, whose Done-when needs only the plan and the epic, cannot close until MG1.3 lands.
    - Desktop W9.5 also requires that `memory.put` "writes through the existing store path", which is the defect, and names the tests `TestMemoryPutSupersedes` and `TestMemoryListHonoursPrivateScope`. No MG row carries those tests.
    - *Change.* Amend the desktop plan in MG7.1 or MG-C: drop W10.1 → W9.5, make W9.5 depend on MG1.3, and drop "existing store path" from W9.5. If MG3.2 delivers list and put, add the two W9.5 tests to MG3.2.
29. **Decision 5 ("wire it end to end", replicating records, lineage, entities, links): limited to projects.** Only `project` partitions replicate (§3.7 Eligibility). The plan rightly raises this as open question 1; it must be answered before MG6.1, not later.
30. **Decision 2 (full entity model extracted by a model): off by default.** `graph_model_enabled=false` means a default install has no entities (open question 2). This is acceptable only if the user confirms it; leave it as an open question, not a settled default.
31. **Decision 4 ("same semantics"): which installs get which authority is unstated.** See finding 16, the backend-to-authority mapping. Qdrant and local-vector installs get the JSON authority with no performance promise. State this in §3.3 and §3.8 so the decision is visibly honoured.

### Fidelity to the export (question 2)

- Everything implementation-bearing in the export carried over. Checked: every constant and threshold (0.65/0.79, 0.85, 8 candidates, 200 per batch, 24/hour and 1–120, 10 s, 8,192/1,024 tokens, 4 KiB, 12 mentions/8 links, 100/20 curation, 16/16/8 seeds, 16/128/256, 0.6^hops, 0.75/0.25, 1.5 s, limit 50/1–200, 4×60 s×2,000, 32/1,000/1,000/20,000, depth 1/3, 10 min, 10,000 pending, 100 per drain), every table and column, the JSON envelope, the method shapes, the risks and the file list.
- **Weakened:**
  - the export's MG1 fault proof (finding 12);
  - its atomic MG3 landing (finding 8);
  - "insufficient grant → FORBIDDEN" (finding 4);
  - "Prefer `wss`" became "only `wss`", not listed in §8 (finding 23);
  - the export asked to replace Open Questions, but the plan keeps a new open-questions list, not listed in §8. That is harmless, but list it.
- **Inherited defects:** the missing SQLite `sync_operations` table (finding 2) and the `since`/created_at issue (finding 1) come from the export.
- **§8 justifications:**
  - Errors: justified, but incomplete (finding 4).
  - Relay gap: justified and accurate.
  - `sync` extended: justified (`memory_cmd.go:44-45`).
  - `schema_common.go` location: justified.
  - 25 rows: mostly justified; the claim that every exit proof is kept is not quite true (finding 12).
  - Epic no longer depends on W9.5: justified by the update defect, but needs the desktop amendment (finding 28).
  - MG6.3 depending only on the epic: justified.
  - MG7.1: justified.

### `AGENTS.md` guardrails

- No polling, sleeps or timeout-based completion found. The retry-backoff and rate timers are acceptable as stated.
- OK, CLOSED and AUTH are handled, subject to finding 5 (AUTH identity).
- The weak points are finding 1 (completeness of EOSE/`since` backfill) and finding 11 (needs an event-driven re-REQ).

## Checked and found correct

- `record.go`:
  - `MemoryRecord` is at 88-115, the interface's six methods at 183-190, `MemoryQuery.Mode` at 131, and `StableMemoryRecordID` at 528-531.
  - `Supersedes` is lowercased via `normalizeStringSlice` (272, 561-575); record IDs are only trimmed.
- `sqlite.go`:
  - driver `modernc.org/sqlite` (32);
  - lock-order comment `maintenanceMu → PromotionManager.mu → b.mu` (74-99);
  - `insertMemoryDocWithExecutor` at 438;
  - `local_only` → `Delete`, which removes chunks only.
- `sqlite_unified.go`:
  - DDL and indexes at 74-115; no foreign keys or join tables;
  - `writeMemoryRecordWithExecutor` at 379 (uses `INSERT OR REPLACE` and an immutable-provenance check);
  - the non-atomic, history-losing update at 521-553;
  - query default 8, maximum 50 (894-906);
  - `unifiedMetadataWhere` predicates, and audit mode dropping lifecycle checks (915-948).
- `handleMemoryProvider` (`control_rpc_memory_provider.go:28-125`): admin-or-sole-resident rule, `ValidFrom`/`ValidUntil`, agent agreement through `RecordAgent` and the session store (enforced for admins too), and `WithSessionWriteAccess` for non-admins.
- `memory.search` bypasses that gate (`control_rpc_ops.go:171-180`).
- Five gateway error codes (`errors.go:3-9`); `METHOD_SCOPE_REQUIRED` at `runtime.go:1609`.
- Relay pool:
  - `SubscribeRelay` closes EOSE once, its `ClosedReason` is a string, and AUTH-handled closes are suppressed (`pool.go:485-525`);
  - reconnect and re-REQ are hidden from the caller (`:250-317`);
  - the multi-relay EOSE is aggregate (`:339-420`);
  - `PublishRelay` at 528.
- `IsDurableMemorySyncEligible` (`nostr_sync.go:85-102`) has no scope, taint or session-kind exclusion. `BuildMemoryNostrEvent` is at 133.
- The outbox has enqueue, due-list, attempt and backoff, and no drain.
- The 15 agent tool names. `memory_write` passes `supersedes` without setting the backlink (`memory_unified.go:402`).
- CLI subcommands, including the existing `sync`, and the two-flag baseline gate (`memory_cmd.go:26-47,626-655`).
- Promotion thresholds 3/2/0.75 (`promotion.go:80-82`); `promoteSummarizedGroup` at 649 writes `promoted_to` in one transaction.
- `rankMemoryRecords` at `ranking.go:85`, with weights 0.48/0.13/….
- Recall limits 10/5/400 (`memory_prompt.go:26-28`).
- `AllPushEvents` (`event_bus.go:181`); memory method scopes in `descriptors.go:171-198`.
- `NIP44SelfCodec` (`envelope_codec.go:113`); `secrets.Store.Resolve` (`secrets.go:166`).
- `writeFileAtomic` (`durable_files.go:388`) syncs the file and its directory.
- `HybridIndex` turns a typed-write failure into a JSON-mirror write (`hybrid_unified.go:20-32`).
- Desktop G10 test names and W10.1/W10.2 wording match the plan's inherited requirements.
