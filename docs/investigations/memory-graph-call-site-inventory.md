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

## §9 question 2: who supplies the identifiers? (swarmstr-pus4r.32)

- **Resident:** `resolveMemoryMutationOwner` in `cmd/metiqd/memory_scope.go` uses authenticated operator context and the resident profile snapshot. On a sole-resident install it uses that resident's pubkey, even if an admin authenticated as someone else. With multiple residents it requires a verified NIP-98 pubkey match and otherwise returns a typed refusal, including for admin-only credentials. The gateway also uses the `PubKey` field for device IDs and proxy subjects; those are not Nostr pubkeys for this purpose. The operator's subject, the admin role, the daemon signer, the agent ID and the record's metadata never supply the owner. This is ownership resolution, not a replacement for method or session authorization. Legacy attribution without a trusted resident, including unmatched multi-resident rows, must still quarantine; never use the migration operator's identity.
- **Workspace:** `internal/workspace/resolve.go` supplies the current path and the configured slot: a shared slot for the global fallback and a separate slot for each explicit per-agent `workspace_dir`. The daemon's `WorkspaceIdentities` mints a UUID once on first use under the daemon state lock, in `~/.metiq/memory-workspaces.json` (not in the workspace). `resolveOwnedMemoryMutationPartition` attaches it to the trusted memory scope and passes it to MG1.1's `project` tuple encoder; it does not use the legacy path keyword, a spawned session directory or any caller-provided ID. Legacy v1 writers still use their existing formats; MG1.3 and its graph callers consume this seam for new graph writes. No graph or gateway capability is added here.
- **Aliases and limits:** Existing directories are resolved to absolute symlink-free paths; filesystem identity distinguishes actual aliases (including case aliases on case-insensitive filesystems) from case-distinct directories. A configured slot whose path changes to a different directory requires explicit rebind. A replacement at the same canonical pathname keeps its ID: this is identity for the configured workspace, not fingerprinting its contents or tracking inodes across restarts. Changing a slot's agent ID or switching between a shared and explicit slot is a new slot, not a path alias. IDs are local to the daemon state; back up the ledger with the memory authority. Independently initialized daemons do not infer shared IDs. Missing directories cannot be bound, and a workspace containing daemon state is rejected.
- **Offline rebind:** Stop the daemon and use its OS account and home. Find the existing slot ID in the ledger or the rebind-required error. Run `metiqd workspace-rebind --id ID --path /absolute/new/path --reason 'workspace moved'` (add `--agent AGENT_ID` for an explicit per-agent slot), then restart with the updated workspace configuration. The command takes the same state lock as the daemon, requires the existing UUID, and commits the changed path with an audit entry (slot, UUID, previous and new canonical paths, reason and UTC time). The authority is local OS access to daemon state, not gateway admin status. An alias of the already bound directory is a no-op.
- **MG1.4 handoff:** Give `BindLegacyWorkspace` the legacy keywords and the configured slot snapshot from `workspace.ConfiguredMemoryWorkspaces`. It matches case-insensitively against configured path spellings only, with no present-day symlink inference, producing `workspace_unmatched` or `workspace_ambiguous` for quarantine. A unique match carries the slot and any supplied UUID. Dry runs may classify unminted slots without changing state; an applying migration resolves (minting on first use) the matched slot before encoding the partition. Agent agreement and trusted resident binding remain separate requirements. This implements the fifth-round identity decision without running migration or changing the v1 authorization gaps.

## MG1.3 verification against this inventory

`7bb54a75` implements the graph record transaction and shared reader; `557701c1` closes the actorless SQLite routes, imports and repairs, and adds the SQL inventory test. The line numbers above are historical anchors, not current locations. Subset queries remain subsets: a count, schema check, reverse lookup, or FTS trigger does not scan a `MemoryRecord`. New linkage is consulted where it determines the subset's meaning.

| Historical inventory entry | Checked disposition | Commit |
|---|---|---|
| `sqlite.go` dual-write executor caller | ✓ Context-bound `AddWithContext` commits the canonical record, lineage and chunk together; actorless `Add` returns a typed refusal. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` missing-chunk executor caller | ✓ Backfill supplies `system:legacy-backfill`; verified binding selects a partition, otherwise a reason-coded quarantine lineage. | `557701c1` |
| `sqlite_unified.go` public write executor caller | ✓ Routes through `ApplyGraphMutation`; the one INSERT takes `*sql.Tx`, requires lineage and partition, and never uses `OR REPLACE`. | `7bb54a75`, `557701c1` |
| Shared SELECT and `scanMemoryRecordRows` | ✓ Matching positions for `lineage_id`, `partition_key`, and the lineage-derived head pin, including nullable legacy columns. | `7bb54a75` |
| `compaction_v2.go` snapshot | ✓ Shared projection/scanner. Uses the partition for duplicate grouping; reviewed separately from legacy pointer repair. | `7bb54a75` |
| `diagnostics.go` FTS | ✓ Shared projection/scanner; quarantine predicate and lineage pin ordering. | `7bb54a75`, `557701c1` |
| `diagnostics.go` recent/unscored | ✓ Shared projection/scanner and quarantine predicate. | `7bb54a75`, `557701c1` |
| `diagnostics.go` LIKE fallback | ✓ Shared projection/scanner and quarantine predicate. | `7bb54a75`, `557701c1` |
| `diagnostics.go` FTS audit/exclusions | ✓ Shared projection/scanner; quarantined data and old unbound v1 event hits are omitted even from audit/exclusion output. | `7bb54a75`, `557701c1` |
| `nostr_sync.go` durable export | ✓ Shared projection/scanner and lineage pin ordering; quarantined and unbound v1 data are excluded; outbound v1 payloads omit graph IDs. | `7bb54a75`, `557701c1` |
| `reflection.go` snapshot | ✓ Shared projection/scanner; candidates group by partition, and apply checks source/target bindings again in the write transaction. | `7bb54a75`, `557701c1` |
| `vector_retrieval.go` candidate hydration | ✓ Shared projection/scanner, head pin priority, and quarantine exclusion. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` inline LIKE | ✓ Removed duplicated field list; uses the shared projection and lifecycle predicates. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` inline exact Get | ✓ Removed duplicated field list; the same scanner reads transaction-local and ordinary exact reads. Public compatibility Get hides quarantine. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` table and indexes | ✓ Graph DDL adds and indexes both binding columns; the canonical INSERT names both explicitly. Existing schema stamp is unchanged. | `4c823b3a`, `557701c1` |
| `sqlite_unified.go` FTS declaration/triggers | ✓ Intentionally index lexical fields, not partition IDs. FTS joins hydrate graph fields and apply visibility; transactional INSERT/UPDATE/DELETE still fire the triggers. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` schema inspection/ALTERs | ✓ Provenance DDL and graph binding DDL remain separate additive checks; not full-row reads. | `4c823b3a`, `557701c1` |
| `sqlite_unified.go` anti-join and existence checks; `sqlite.go` existence checks | ✓ ID-only by design; writes are admitted separately before creating the missing lineage. An existing JSON mirror ID cannot overwrite authority or stop later rows from importing. | `557701c1` |
| `sqlite_unified.go` pre-write SELECT/equality assertion and `OR REPLACE` | ✓ Replaced by shared full-row compare in the transaction and one plain canonical INSERT; source projection conflicts are handled separately. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` Forget/expiry/dedupe/backlink clearing | ✓ Bound forget and dedupe use graph transactions; expiry uses the lineage pin; pre-graph backlink repair does not rewrite bound history. | `7bb54a75`, `557701c1` |
| `sqlite_unified.go` compaction record count | ✓ Cardinality only, not a record projection. | `557701c1` review |
| `compaction_v2.go` metadata and backlink repair | ✓ Legacy repair remains limited to pre-graph rows; bound dedupe retires a same-partition lineage with exact evidence. | `7bb54a75`, `557701c1` audit |
| `diagnostics.go` counts, type/scope groups, and diagnostic samples | ✓ Aggregate/ID-only queries stay selective; active and pin totals, duplicate checks and quarantine reports consult binding state. Historical repair diagnostics still count legacy records. | `557701c1` |
| `maintenance.go` object existence, counts, backlog, legacy-chunk checks, FTS trigger names | ✓ Read-only structural and count queries, not scanners; plan/apply reports quarantine reasons without exposing content. | `557701c1` |
| `promotion.go` subject mutation | ✓ Bound individual promotions revise the record; summaries use canonical create and source evidence. Topic batches split on partition before summarization; unbound sources are skipped. | `7bb54a75`, `557701c1` |
| `reflection.go` ID-only target lookup | ✓ Intentionally selects candidate IDs only, filters by exact partition, and uses the head pin for ordering. | `7bb54a75` review |
| `session_forget.go` ID UNION | ✓ Lookup returns IDs to the denial fence; evidence traversal and record/lineage/assertion removal happen in the erasure transaction. | `7bb54a75`, `557701c1` audit |
| `sqlite_forget.go` guards, forgotten IDs, embedding-cache query, physical purge | ✓ Guard projections are ID and source-session only; purge resolves graph evidence and retires affected heads before deleting rows. | `7bb54a75`, `557701c1` audit |
| `vector_retrieval.go` embedding stamp and subset vector read | ✓ Derived embedding metadata does not insert a version; candidate scan remains a vector tuple and uses the record visibility predicate. | `7bb54a75`, `557701c1` |
| `maintenance*_test.go`, `retrieval_diagnostics_test.go`, `sqlite_recovery_test.go` raw fixtures | ✓ Historical/malformed rows and injected failures remain explicit fixture SQL; bound happy paths use trusted fixtures. | `7bb54a75`, `557701c1` |
| Turn/post-turn/distillation, tool `memory_store`/`memory_pin` | ✓ Daemon context carries the actor and partition through asynchronous persistence; pin creation is canonical and does not infer authority from a topic. | `7bb54a75`, `557701c1` |
| Backend dispatch and hybrid backend repair | ✓ SQLite refusal cannot become an authoritative JSON write. Repair preserves existing authority and imports a missing legacy row explicitly; non-SQLite sinks are projections/compatibility paths, not graph authorities. | `557701c1` |
| JSON/OpenClaw import, legacy backfill, and file recovery | ✓ Explicit system actors and the legacy resolver: unique verified agent/session/workspace/resident evidence binds, otherwise quarantine. Current operator identity is not historical ownership evidence. Known canonical session-summary sources bind directly. | `557701c1` |
| Chunk-only Delete/Compact and vector projections | ✓ Projection-only operations; the typed forget tool uses the graph/denial path, not chunk-only delete. Vector document insertion requires context; embedding-only writes do not add a record. | `7bb54a75`, `557701c1` |
| `MemoryRecordStore` update; reflection promote/merge/supersede | ✓ SQLite create/revise/forget share the graph executor; reflection uses canonical revisions, not standalone backlink/body rewrites. | `7bb54a75`, `557701c1` |
| Legacy Nostr v1 inbound | ✓ Verified events are retained by event ID in `legacy_sync_unbound` quarantine with per-relay provenance. No live LWW winner is chosen; earlier unbound v1 rows are hidden pending migration, not restamped. | `557701c1` |
| Durable/session ingest and the tool's follow-up durable write | ✓ SQLite file recovery explicitly imports or quarantines; normal typed writes require context. The tool computes the projection path before commit rather than rewriting the stored revision. | `557701c1` |
| Legacy/JSON/vector adapters, state-store document and Markdown sinks, wiki/workspace prompt memory | ✓ Verified not independent SQLite record writers. Bound SQLite admission precedes turn projection; deferred projection and portable authority behavior remain with MG2 and the corresponding file/replication rows. | `7bb54a75`, `557701c1` audit |

`TestSQLiteRecordMutationInventory` checks production Go SQL literals against the reviewed mutation list: new record INSERT/REPLACE/UPDATE/DELETE literals (including a duplicated vetted statement) fail the gate. It is an inventory guard, not a general parser for runtime-generated SQL. The reviewed canonical writer's column list and the full-row read/scanner pair also have runtime coverage in the SQLite graph contract tests.
