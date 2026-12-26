# Memory graph: call-site and legacy binding inventory (MG1.1)

Locations refer to the pre-MG1.1 tree `53f81b17de4379667dcdf0bf071cb35fa7e190d6`. The three helper inventories include all direct calls; shared SELECT entries are repeated below only where they account for raw SQL. MG1.1 does not migrate rows or change which path is authoritative.

## SQLite executor and scanner

| Path and line | `writeMemoryRecordWithExecutor` caller |
|---|---|
| `internal/memory/sqlite.go:516` | `insertMemoryDocWithExecutor` dual-write from legacy `MemoryDoc`. |
| `internal/memory/sqlite_unified.go:313` | Missing-chunk backfill inside the supplied transaction. |
| `internal/memory/sqlite_unified.go:364` | Public `WriteMemoryRecord` transaction. |

Definition: `internal/memory/sqlite_unified.go:379`. `memoryRecordSelectSQL` is defined at `internal/memory/diagnostics.go:518`; `scanMemoryRecordRows` at `internal/memory/sqlite_unified.go:951` (positional `Scan` at :961–965).

| Reader | `memoryRecordSelectSQL` | `scanMemoryRecordRows` |
|---|---|---|
| Compaction snapshot | `internal/memory/compaction_v2.go:24` | `internal/memory/compaction_v2.go:32` |
| Diagnostic FTS | `internal/memory/diagnostics.go:414` | `internal/memory/diagnostics.go:423` |
| Diagnostic recent/unscored | `internal/memory/diagnostics.go:427` | `internal/memory/diagnostics.go:436` |
| Diagnostic LIKE fallback | `internal/memory/diagnostics.go:449` | `internal/memory/diagnostics.go:458` |
| Diagnostic FTS audit | `internal/memory/diagnostics.go:466` | `internal/memory/diagnostics.go:475` |
| Durable Nostr export | `internal/memory/nostr_sync.go:171` | `internal/memory/nostr_sync.go:179` |
| Reflection snapshot | `internal/memory/reflection.go:303` | `internal/memory/reflection.go:313` |
| Vector candidate hydration | `internal/memory/vector_retrieval.go:228` | `internal/memory/vector_retrieval.go:240` |
| Unified LIKE | inline, `internal/memory/sqlite_unified.go:469–475` | `internal/memory/sqlite_unified.go:483` |
| Exact Get | inline, `internal/memory/sqlite_unified.go:503–509` | `internal/memory/sqlite_unified.go:514` |

## Raw SQL and inline column lists

All abbreviated filenames in this table are under `internal/memory/`. Full-row SQL must change in lockstep with the positional scanner; subset readers should be reviewed for graph visibility/lifecycle rather than mechanically appending scan columns.

| Location | SQL or column dependency |
|---|---|
| `sqlite_unified.go:74–107,109–115` | Table column list and seven indexes. |
| `sqlite_unified.go:117–143` | FTS5 external-content declaration and INSERT/DELETE/UPDATE triggers with explicit projected columns. |
| `sqlite_unified.go:240,245–249` | Schema column inspection and five column-add DDLs. |
| `sqlite_unified.go:275,307`; `sqlite.go:509` | Missing-chunk anti-join and backfill/dual-write existence checks. |
| `sqlite_unified.go:382,392–408` | Pre-write provenance SELECT with inline columns; dynamic `INSERT OR REPLACE` using the inline write column/argument lists and equality subquery using the same columns. |
| `sqlite_unified.go:469–475,503–509`; `diagnostics.go:518–529` | The two inline full-row SELECTs and the shared projection (callers above). |
| `sqlite_unified.go:582,647,669,697` | Typed Forget tombstone, compaction expiry, dedupe backlink and backlink clearing. |
| `sqlite_unified.go:822` | Compaction state record count. |
| `compaction_v2.go:24–29,119,217` | Snapshot, metadata rewrite and backlink repair. |
| `diagnostics.go:202–211,222` | Counts, filtered counts and type/scope groupings. |
| `diagnostics.go:231–238,280` | Count **and sample** statements for expiry, dangling links, hash duplicates, stale records, cycles, conflicts, Nostr warnings and missing embeddings. |
| `diagnostics.go:414–420,427–433,449–455,466–472` | FTS joins and filtered record SELECTs using the shared projection. |
| `maintenance.go:81,88,95,99,128,133` | Table/object presence checks, record count, missing embedding and legacy chunk counts; expected FTS trigger names. |
| `nostr_sync.go:171–175` | Durable export using shared projection. |
| `promotion.go:719` | In-place subject rewrite. |
| `reflection.go:303–310,527` | Shared projection plus an ID-only target lookup. |
| `session_forget.go:174` | ID-only UNION across chunks, records and sources. |
| `sqlite_forget.go:19–35,76,83–85,87` | Dynamic forget guards (`BEFORE INSERT/UPDATE`), forgotten ID capture, embedding-cache deletion from the hash subquery, physical record purge. |
| `vector_retrieval.go:190,228–232,351–357` | Inline embedding model/version UPDATE, shared projection, and subset record ID, embedding, model and version SELECT joined to records with metadata predicates. |
| `maintenance_concurrency_test.go:290,328`; `maintenance_test.go:22,95,107,146,149,161` | Test SQL: counts, destructive setup, trigger DDL/lookup, failure-injection trigger. |
| `retrieval_diagnostics_test.go:135–136`; `sqlite_recovery_test.go:191` | Inline INSERT fixture columns and source-kind count. |

## Writers outside the typed API

- **Legacy dual-write:** `internal/memory/sqlite.go:414–438,490–516,520–523` handles `Add` / `AddWithContext`; it writes chunks and calls the executor directly (unless the typed row already exists). Sources include the turn writer `cmd/metiqd/main_handlers.go:494–516` (including normal, post-turn and distillation paths), legacy tool storage `internal/agent/toolbuiltin/memory_rw.go:122`, pin `internal/agent/toolbuiltin/memory_pin.go:75`, OpenClaw document import `internal/migrate/memory_import.go:413`, and backend replay `internal/memory/hybrid_repair.go:401–403` / `internal/memory/qdrant.go:1376–1378`. `internal/memory/backend.go:600–617` dispatches documents through the legacy interface; hybrid legacy writes reach both stores via `internal/memory/qdrant.go:1111–1123,1407–1408`.
- **Backfill/import:** `internal/memory/sqlite_unified.go:275–321` writes each missing record via the executor, not the public typed API. `internal/memory/sqlite.go:1127–1172,1220–1282` bulk-loads legacy JSON/OpenClaw rows into chunks only. Chunk-only Delete and Compact are at `internal/memory/sqlite.go:810–886`; they are not typed erasure.
- **Promotion:** `internal/memory/promotion.go:678` inserts a synthesized `MemoryDoc` via the dual-write executor in its own transaction; :716–723 rewrites the chunk topic and typed subject with raw SQL and tracks promotion separately. Route both through canonical mutations; do not treat `promoted_to` topic strings as record IDs.
- **Raw maintenance/forget paths:** `internal/memory/compaction_v2.go:119,217` writes record metadata and backlinks without typed updates. `internal/memory/sqlite_unified.go:582,647,669,697` are SQL mutations *inside* public typed Forget/Compact but bypass canonical record insertion/versioning. `internal/memory/sqlite_forget.go:76–93` deletes records and dependent rows directly; preserve the transactional denial fence. `internal/memory/vector_retrieval.go:178–190` writes the embedding and record bookkeeping without a typed update.
- **Legacy/projection writers:** `internal/memory/legacy_unified.go:18–29,40–46` emulates typed writes/forget with legacy Add/Delete if no typed backend exists; `internal/memory/hybrid_unified.go:9–30,89–100` mirrors to JSON or treats it as a writable fallback. Sinks: `internal/memory/index.go:156–169,330–338`; `internal/memory/backend.go:171–173,202,259–261,360,399`; `internal/memory/qdrant.go:560–564,1023,1229,1268`; vector projection `internal/memory/sqlite_vec.go:297–323,538`. These are not independent authorities. The daemon also publishes an independent state-store document from `cmd/metiqd/main_handlers.go:503` via `internal/store/state/memory_repo.go:28–103`; durable file writes use `internal/memory/durable_files.go:41–130,388`. Workspace prompt memory and the wiki do not write `memory_records`.
- **Typed callers needing atomic semantics, not bypasses:** `internal/memory/sqlite_unified.go:521–553` self-calls typed write; `internal/memory/reflection.go:687,698,742,755` writes the successor/backlink or merged content in separate calls; `internal/memory/nostr_sync.go:291,319,464` writes winning, losing or superseded records through the API; `internal/memory/durable_files.go:252,293` sends durable/session file ingests through the typed dispatch helper. The tool's record write and follow-up durable source write are at `internal/agent/toolbuiltin/memory_unified.go:405,414`.

## Partition encoding and legacy migration input

`mg1:` followed by a compact Go JSON array encodes a tuple (scope first). The components after the scope are:

| Scope | Components |
|---|---|
| `user` | resident profile pubkey |
| `agent` | resident profile pubkey, configured agent ID |
| `project` | resident profile pubkey, stable workspace ID |
| `local`, `session` | exact trusted session ID, with distinct scope discriminator |
| `team` | exact configured team ID, only after caller membership succeeds |

Encode pubkeys as canonical hex; trim opaque identifiers without case folding or splitting them. Agent attribution and session admission remain independent gates, not consequences of key equality. `mg1:["quarantine"]` is reserved for migration; it is not constructible by normal scope resolution.

`internal/memory/scope.go:46–58,61–85,88–112` emits and matches `memory_scope:<scope>` and `memory_agent:<agentID>`, adds `memory_workspace:<dir>` for `project`, and checks exact session for `local`. `internal/memory/record.go:213,561–575` lowercases legacy record keywords. `internal/memory/record.go:431–478` converts documents to typed rows; its scope column defaults to `session` when a session ID is present and `local` otherwise, so that synthesized column is not a substitute for a scope keyword. Conversely, a typed writer may set a scope without storing any binding keywords. `internal/memory/scope.go:131–141` rejects conflicting agent tags but does not prove that a tag was written by a trusted principal.

For MG1.4: take the affirmative legacy scope binding from the reserved scope keyword; resolve the reserved agent keyword against **exactly one distinct configured agent ID** without regard to case, and cross-check known session attribution. For `project`, the workspace keyword must likewise match exactly one configured value without regard to case, **and** that value must resolve to a trusted stable workspace ID. `local`/`session` need the canonical trusted session resolved from source/session state; a missing or user-supplied source string alone proves nothing. `team` requires a trusted team binding; a legacy `memory_scope:team` plus agent membership in a current team does not identify which team owned the row. No raw partition key or scope keyword is a substitute for the authenticated caller check. Missing, conflicting, zero-match and multiple-match bindings go to quarantine. Do not pick `main`, an arbitrary team, or a case-folded path as a recovery fallback.

## §9 question 2: who supplies the identifiers?

- **Resident:** `cmd/metiqd/control_rpc_users.go:46–54` creates/loads `users.self` by authenticated `in.FromPubKey`; `internal/gateway/userprofiles/userprofiles.go:175–195` keys profiles by that identity. The existing content admission in `cmd/metiqd/control_rpc_memory_provider.go:20–39` checks the authenticated operator and permits an admin or a pubkey matching the sole resident profile. This is a read authorization rule, not stored ownership. On a multi-resident installation there is no daemon-wide resident selection, and `cmd/metiqd/memory_scope.go:40–108` carries no owner. The session coordinator can supply a durable owner **subject** from sharing or placement (`internal/gateway/sessioncoord/sharing.go:161–172`), but the actor is built from `principal.Subject`, not `principal.PubKey` (`cmd/metiqd/control_rpc_session_collab.go:26–46`). A subject is not proof of a resident's pubkey. Neither the daemon signer, the agent ID, the Nostr publisher nor the requesting admin is a substitute. For new authenticated owner-attributed mutations the principal's pubkey must match a resident profile; for legacy personal rows the current sole resident is the only candidate where the install can establish sole-resident attribution. Quarantine `user`, `agent` and `project` rows whose owner cannot be established, including multi-resident rows with no trusted resident binding. Never assign ownership to the admin running migration.
- **Workspace:** The authority for the current *path* is daemon config/environment for the resolved agent (`cmd/metiqd/memory_scope.go:35–37,75–85`; `internal/workspace/resolve.go:28–56`); local spawned sessions can substitute the stored `SpawnedWorkspace` path (`internal/store/state/session_store.go:35–39`). The resolver returns a string path without canonicalizing aliases or persisting a workspace ID; the workspace identity file helper is a human-readable agent name (`internal/agent/identity_files.go:10–13`). No alias-stable workspace identifier reaches memory today. Quarantine legacy `project` rows without an explicit trusted workspace-ID binding, even if the old path keyword uniquely matches a configured path. Resolving symlinks against today's filesystem is not proof of historical identity or a stable cross-device identifier. This does not prevent an otherwise bound `local`/`session` row from using its exact session ID.

User decision (2026-12-25, plan fifth round): a legacy `project` row whose path keyword matches exactly one configured workspace is bound to the workspace ID minted for that path (`swarmstr-pus4r.32`); only ambiguous or unmatched rows are quarantined. MG1.4 must implement the binding and the quarantine/report paths; MG3/MG6 must supply authenticated owner and stable workspace bindings before admitting applicable new writes or sync. Existing authorization gaps (`memory.search` and weaker tool predicates) are unchanged here.
