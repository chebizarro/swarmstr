# Metiq Memory Graph (lineage, entities and typed links): Plan

Date: 2026-12-24. Status: plan only; nothing here is implemented. This document is the deliverable of row W10.1 of `docs/plans/metiq-desktop-app-2026-12-24.md`. It covers the daemon, the stores, the agent tools, the CLI, Nostr replication and the gateway contract. The graph editor UI stays in the desktop plan (W10.2).

## Goal

Extend the daemon's typed memory layer (`internal/memory`) from flat records with a single `supersedes` relation into a graph:

- a stable lineage identity for a memory across its versions,
- typed entities extracted and resolved by a model,
- typed, directed, provenance-bearing links between memories.

Deliver it in the SQLite store and in a portable store for installs without SQLite, in durable Markdown and over Nostr, with agent tools, graph recall and a gateway surface that the desktop memory graph editor can build on.

### Terms used in this plan

| Term | Meaning |
|---|---|
| Version | One stored `MemoryRecord`. A record ID names exactly one version and never changes meaning. |
| Lineage | The memory over time: an ordered set of versions sharing a `lineage_id`. |
| Head | The one version a lineage currently selects. |
| Partition | The trusted ownership boundary of a lineage (scope plus the owner, workspace, agent or session it belongs to). Links and entities never cross partitions. |
| Link | A typed, directed assertion between two lineages. It has a stable `link_id` and immutable revisions. |
| Evidence | The exact versions that supported a link or an entity mention. |
| Entity | A typed thing (person, project, tool and so on) that records mention. |
| Mention | One labelled span in one version that refers to an entity. |
| Assignment | The current decision about which entity a mention refers to, or that it is unresolved. |
| Authority | The one store that owns graph truth on an install: SQLite, or the portable JSON store. |
| Projection | Any other copy (JSON index, vector stores, Qdrant, Markdown, Nostr). Projections supply candidates or transport; they never decide graph truth. |
| Memory space | One (agent, owner) pair on Nostr. The agent signs; agent and owner can both read. |

## User decisions (2026-12-24)

| Fork | Decision |
|---|---|
| What a link points at | **Follow the memory.** Links attach to a stable lineage identity and apply to the newest version. The graph shows current knowledge; version history is a drill-down. |
| What counts as a node | **Full entity model.** Typed entities (people, projects, tools, places, and similar) extracted by a model, with records attached to them. |
| Where links come from | Explicit links from agents and operators, plus three automatic sources: **existing lineage** (supersession, reflection sources, promotion summaries), **curation contradictions** stored as reviewable links, and **model-proposed links** with model provenance and lower confidence. |
| Where links must live | **Every backend**, refined after seam mapping: SQLite is the full graph store. An install without SQLite gets a portable JSON graph file behind the same interface, with the same semantics and no performance promises. The JSON index, the local vector store and Qdrant stay record and vector stores whose items join the graph by ID. Durable Markdown round-trips graph data. |
| Nostr sync | **Wire it end to end.** Durable record sync is unwired today; this plan builds the missing transport (relay adapter, live subscription, reconciliation, encryption, eligibility rules) and then replicates records, lineage, entities and links. |
| Graph in recall | **Full graph retrieval.** Entity-centric retrieval with multi-hop expansion and reranking becomes a first-class recall mode. |

### Decisions of the second round (2026-12-24)

Made after the design critique and the Nostr protocol audit.

| Question | Decision |
|---|---|
| Does personal memory replicate? | **Yes.** `user`, `agent` and `project` memory of one owner syncs between that owner's devices. |
| Defaults | Model enrichment and the automatic graph recall lane are **on by default**. |
| Key provisioning | **A pairing flow is required.** It uses the NIP-AB ceremony (QR code plus a six-digit comparison code). The fourth round narrows NIP-AB to the encrypted key copy; a signer connection uses NIP-46's own flow. |
| What pairing transfers | **A NIP-46 signing connection by default**, with an encrypted copy of the agent key as an option for a device that must work fully offline. The third round below settles that the connection carries no key. |
| Team identity | **A configuration surface for team membership** is added. |
| Sequencing with desktop row W9.5 | W9.5 waits for the atomic-update row (MG1.3) and delivers `memory.list` and `memory.put`; this plan's record-methods row (MG3.2) then extends them. |
| List order | The desktop gets a **"recent" view** of `memory.list`, built on a snapshot. |
| What counts as a version | **Pin changes in place.** It is an attribute of the lineage, not a version. |
| Record format on the wire | **NIP-AE engrams** (Buzz, kind 30174) for each memory's head, **plus a metiq companion log** for history, entities, links and revocations, written up in `cascadia-nips`. |
| Who signs and who can read | **The agent signs; the owner can read**, as NIP-AE specifies. |
| Sharing among several people | **Deferred** to a later phase with its own design. |

### Decisions of the third round (2026-12-24)

Made after the revised plan was read.

| Question | Decision |
|---|---|
| Sequencing with desktop row W9.5 | Confirmed: W9.5 delivers `memory.list` and `memory.put` and waits for the atomic-update fix (MG1.3). |
| May default pairing hand the new device the read key? | **No.** NIP-46 is used, and extended where it falls short, so that a paired device holds no key. The agent must also have a **managed key option**: its key may live in a signer outside any daemon, and sync must work in that arrangement. |
| Is NIP-70 required of a memory relay? | **Yes**, it stays mandatory. |
| Does unpinning revoke a memory that synced only because it was pinned? | **Yes.** |
| Who lands the registry work, and may kind 78 be registered? | The user lands it in `cascadia-nips`; kind 78 may be registered for this use. |

### Decisions of the fourth round (2026-12-24)

| Question | Decision |
|---|---|
| Does the harness ship or run a signer? | **No.** The daemon and the clients are NIP-46 clients only. A managed key lives in a signer the user already runs. |
| NIP-AE as written, or addresses that need no key operation? | **NIP-AE as written.** The signer gains one method, address derivation. The batch methods of the previous revision are dropped. |
| Who implements `nip44_derive` in a signer? | **Nobody yet; the user will follow up.** This plan builds only the plumbing: the specification in the registry, the client call, the key-holder interface and a fixture signer for tests. It has no row for any signer. |
| What does a device do when its signer lacks the method? | **It is read-only**: it receives, holds heads it cannot verify as `unverified` without applying them (fifth round), and publishes nothing. |

### Decisions of the fifth round (2026-12-25)

| Question | Decision |
|---|---|
| Should metiq author the NIP-AE `core` record (open question 1)? | **Yes**, derived from the agent's configured profile. MG6.1 codes it and MG6.2 publishes and maintains it. |
| Should the codecs pin a draft revision (open question 3)? | **No.** NIP-AE and NIP-AB are tracked at the latest upstream draft; a draft change is handled as ordinary maintenance. |
| What does the pairing source do when a second responder answers? | **Align with NIP-AB**: accept the first valid `offer` and ignore later ones; the six-digit code comparison still detects a man in the middle. Ignored offers are counted in pairing status. |
| May a device that cannot derive apply a head whose address it cannot check? | **No, align with NIP-AE** head-selection rule 4: it stores the head as `unverified` and does not apply it; health names the missing method; held heads are verified and applied once `nip44_derive` answers. |
| What does a write that reaches the store without a trusted binding do (MG1.3)? | **No new unbound rows.** Every producer passes a trusted write context (actor and partition) built by the daemon from its own state: the running agent's ID, the session store's session ID, the minted workspace ID and the owner from the resident binding. Reflection, promotion and compaction inherit the partition of their sources and never widen it. Where no owner can be established, `user`, `agent` and `project` writes are refused with a typed error; `session` and `local` writes, which need no owner, proceed. A mutation without an authenticated operator records a typed internal actor (`agent:<id>` or `system:<component>`), never an operator. |
| Where does migration keep a legacy assertion (such as a supersession pointer) whose endpoints bind to different partitions, including quarantine (MG1.4)? | **In a non-graph quarantine assertion record, and the upgrade continues.** The record keeps the endpoints, direction, evidence and reason `cross_partition`; `doctor.memory.status` counts them by reason; they never enter the graph, recall or sync. The cross-partition consistency check applies to graph links only. If a quarantined endpoint is later bound into the same partition, the assertion can be promoted to a link by explicit maintenance. |
| How does a registered third-party backend seed the portable authority when the `Backend` interface cannot prove complete enumeration or export guards (MG2.2)? | **Only from a complete export.** An optional snapshot-and-guard export interface is added and implemented by the built-in backends. A backend that cannot provide a complete snapshot and its lifecycle guards keeps its existing v1 behaviour, `GraphStatus` reports `unavailable` with the reason, and no graph capability is advertised. The lexical JSON index alone is never treated as proof of completeness. A backend that fails to open while session tombstones exist reports `unavailable` and accepts no writes instead of exiting. |
| How is a graph-bound record's agent attribution kept and checked when the legacy `memory_agent:` keyword is lowercased (MG3.1)? | **New writes store the exact, daemon-owned agent ID** in a typed field, trimmed and never case-folded. A record carrying only the lowercased keyword resolves if it matches exactly one configured agent case-insensitively; if it matches several, the gate returns `not_found` and `doctor.memory.status` reports it for quarantine, as MG1.4 does for legacy rows. |
| What trusted state binds a durable Markdown root on import, especially on a fresh install (MG4.1)? | **The daemon's own state, never the file.** Each configured durable root maps to exactly one partition from configuration, the workspace identity ledger and the resident binding: the user root to the owner's `user` partition, an agent memory directory to that agent's `agent` partition, a workspace root to the `project` partition of its workspace ID. A file entry claiming another partition is rejected and reported. Local origins are kept; a remote or sync origin in a file is downgraded to `durable_import` and reported. Approvals are accepted only within the root's own closure. Sync eligibility is never read from files; §3.7's rules recompute it. On a fresh install a missing ledger means workspace roots bind to IDs minted on first use, as for legacy rows; an owner-scoped root on a multi-resident install without a configured resident is refused. |
| How does a receiver get trusted eligibility inputs for a head, and which pin applies when the head and a lineage-pin operation arrive out of order (MG6.2)? | **They travel in the `metiq` extension.** The head carries the eligibility inputs at publish time: the lineage's pin bit, operator approval, durable class and origin class. The receiver re-evaluates §3.7's rules against them together with its local state, where a local forget, denial or tombstone always wins. A later lineage-pin operation in the companion log overrides the carried pin by the log's ordering rule; a pin operation that arrives before its head is staged as a missing dependency until the head arrives. NIP-CAS-0012 gains these extension fields (additive; no new constants). |
| How is a `project` partition bound across devices without publishing a local workspace ID (MG6.2)? | **A separate portable workspace ID.** Each workspace slot in the identity ledger gets a random portable ID, distinct from its local ID; only the portable ID is published in the partition binding. A receiver that knows the portable ID binds to that slot; one that does not stages the records as unbound, reports them in sync status, and binds them only when the operator maps the portable ID to a configured workspace (pairing in MG6.9 may carry known mappings). `user` and `agent` bindings need no workspace: the memory space names the owner, and the agent partition is the local agent whose key holder is the space's agent key. |
| How does a terminal link removal suppress re-creation on another device when local producer and assertion keys are not on the wire (MG6.4)? | **A portable suppression identity travels with the link.** Link bodies carry `producer` and an opaque `assertion_key` that the producer computes from wire object UUIDs and portable values only, never local IDs. A terminal removal suppresses automatic re-creation by `(producer, assertion_key)` on every device; a link without one is suppressed by its UUID only. NIP-CAS-0012 gains the two fields. |
| What happens at the 10,000 staged-operation limit when the next event would satisfy staged dependencies (MG6.4)? | **It is admitted.** An event that resolves at least one staged dependency is accepted at the limit, because applying it drains the queue; any other event is declined and nothing is recorded for it, and the space stays reported incomplete until staging drops below the limit. |
| How does `memory.graph.get` keep the one-entry-per-frame guarantee when a link's authorized evidence is unbounded (MG3.3)? | **Bound the evidence in the entry.** A graph entry carries at most 32 authorized evidence version IDs in stable order, with `evidence_count` and `evidence_truncated`; summaries and labels are clipped as before. If a bounded entry still cannot fit an otherwise empty page, the call returns `MEMORY_RESOURCE_LIMIT`. Full evidence enumeration for a link is a follow-up. |
| How does backward paging avoid losing events that share the boundary second, and how are NIP-77 ranges split without `since` (MG6.5)? | **Inclusive `until` with dedupe, and bounded ranges may use `since`.** Without NIP-77, page with `until` equal to the oldest `created_at` received (inclusive), dedupe by event ID, and stop on a short page or a page with no new IDs; a full page inside one second with no new IDs marks that relay `incomplete` for the space in sync status instead of losing history silently. With NIP-77, a historical reconciliation range is bounded by `since` and `until`; the no-`since` rule applies to the live subscription and to resume cursors after reconnect. A one-second range that still exceeds the relay's limit is marked `incomplete`. |
| How does `metiq memory sync retry` reach the daemon, and what may it retry (MG6.5)? | **Through an admin-scoped `memory.sync.retry` gateway method**, which the CLI calls in remote mode. It requeues transient failures only (disconnects, rate limits, retryable `OK false` and `CLOSED` reasons per the §3.7 table, signer timeouts), optionally for one relay; it never overrides a permanent rejection. |
| How do the two-calls-per-version cap and the one retry after a transient failure combine, and how is an invalid enrichment response retried (MG5.1)? | **The cap counts successful calls.** A version gets one successful extraction and one successful disambiguation; each call may be retried once after a transient failure or cancellation, so at most four attempts, and every attempt counts against the daemon's hourly provider limit. An invalid response (unknown IDs, bad spans, hidden evidence, schema violation) changes nothing, marks the work `invalid` with its reason in `doctor.memory.status`, and is retried only by an explicit admin `memory.enrichment.retry` gateway method (and `metiq memory enrich retry`), or when a new head supersedes the version. |
| How does `memory_graph` page for agent turns, which may run without a gateway connection (MG3.5)? | **One bounded response, no cursor.** The agent tool returns at most the gateway's default page (nodes, links and evidence under the same caps) with `truncated: true` and per-collection omitted counts when more exists; the agent narrows by root, depth, kinds or filters and calls again. Agent tools never mint or accept cursors, so no new cursor lifetime is added. Gateway clients and the remote-mode CLI keep the connection-local cursors. |
| What resumes signer work after an unreachable NIP-46 signer, given ephemeral kind 24133 requests leave no presence signal (MG6.8)? | **At most one outstanding signer request, resent with exponential backoff; any authenticated reply drains.** The device keeps one in-flight request (the oldest waiting item) and resends it on: a daemon relay reconnect (re-REQ of the response subscription first), new work that needs the signer, an explicit `memory.sync.retry`, and otherwise on capped exponential backoff (30 s doubling to 15 min, jittered), which is reconnect backoff, not completion. Nothing completes or fails on a timer: received events stay `sealed` and local changes stay `signer` work until an authenticated reply arrives, which then drains the queue one item per request. Health reports the signer as unreachable with the time of the last reply and the next resend. |
| Which relays carry the ceremony in a daemon-generated `nostrconnect://` or `nostrpair://` URI (MG6.9)? | **Request, then configuration, then replication relays.** `memory.sync.connect.start` (generated mode) and `memory.sync.pair.start` take an optional `relays` array of one to three `wss://` URLs. Without it the daemon uses `graph_sync.pairing_relays` (new, optional, one to three URLs, §3.8); without that, the first three of the memory replication relays (the `graph_sync.relays` override, else the agent's NIP-65 write relays). The chosen relays are returned in the reply and in `memory.sync.pairing`, never change replication relays. For a NIP-AB key copy they are used only for the ceremony. For a generated `nostrconnect://` connection they remain the signer's NIP-46 RPC relays unless the signer replaces them through `switch_relays` (a `null` answer keeps them), and they are stored with the connection under `graph_sync.key_holder`. A pasted `bunker://` URI keeps its own relays; an accepting device uses the relays in the invitation. No relay available is `invalid_params` naming `relays`. |
| §6 says EOSE-before-AUTH leads to a reissued REQ, but AUTH-first forbids any REQ before AUTH (MG-C)? | **Two fixtures, both AUTH-first.** An unsolicited EOSE before the initial AUTH is ignored, because no REQ is outstanding, and the first REQ follows AUTH's positive OK. Re-authentication on an established subscription (a new challenge or `CLOSED auth-required:`) discards EOSE from the unauthenticated window, re-authenticates, reissues the REQ, and completes backfill only on the reissued REQ's EOSE. |
| A lineage revoked and shared again has both revoked and active wire UUIDs; which does legacy link-suppression matching use (swarmstr-yg7jv)? | **Any mapping matches; removal wins.** A suppression applies if its key matches the key computed from any combination of each endpoint's wire mappings, active or revoked. Suppression records removal intent for the local endpoints, and new UUIDs from re-sharing do not revive a removed link. The match is a set-membership test, so it is deterministic and can be indexed. |
| How does an operator forget one record from the desktop, given `memory.forget` is session-scoped (W9.13)? | **A new admin method, `memory.record.forget`; `memory.forget` is unchanged.** Request `{agentId?, id, expectedRevision?}`, where `id` is a record (version) ID. Forgetting the current version forgets the lineage, with a tombstone; forgetting a historical version forgets only that version and its dependents (MG6.6). It uses the canonical `ApplyGraphMutation` forget with operator provenance under the shared access gate, and a hidden or unknown ID returns the same `not_found`. Reply `{id, lineageId, lineageForgotten}`. The addition to the frozen MG-C contract is additive: schema, trace and client contract are extended, and W9.13 calls it after a confirmation naming the record. |
| What happens at migration to a legacy `project` row whose path keyword matches exactly one configured workspace? | **Bind it** to the workspace ID minted for that path when the ID is first minted (`swarmstr-pus4r.32`); ambiguous or unmatched rows are quarantined and reported. Legacy rows on a multi-resident install without a trusted resident binding are still quarantined. |

## Requirements inherited from the desktop plan (DD9, W9.5, W10.1, G10)

- `memory.list` and `memory.put` already planned there (W9.5): a stable, filtered, cursor-paged list under the `memory.get` access checks, and an admin write that records operator provenance and supersedes rather than rewrites.
- Typed, directed links between records as stored data, from a small closed set of types, each with provenance. Supersession becomes one link type without loss.
- A decision on whether subjects and concept tags become nodes. Answered in §3.1: they stay lexical metadata; entities come only from mentions.
- Links created by agents, curation and maintenance as well as by operators.
- A bounded, paged graph read: a neighbourhood of a record, or a filtered subgraph, as nodes and edges.
- Link create and remove methods for an admin, with the same supersede-not-rewrite discipline as `memory.put`.
- A value-free invalidation event for memory changes.
- Visibility: an edge is returned only when both of its endpoints are visible to the caller.
- Additive wire changes, and migration in every backend.
- Desktop tests named in G10: `MemoryGraphHidesEdgeToInvisibleRecord`, `MemoryGraphPagesLargeNeighbourhood`, `MemoryLinkRequiresAdmin`, `MemoryLinkEditSupersedesNotRewrites`. This plan provides the daemon behaviour those tests exercise and a contract gate (row MG-C in §7) the desktop plan depends on.

## 1. Background

Paths are relative to the repository root. All findings were read from source on 2026-12-24; items marked *(verified)* were re-checked directly after the probes.

### Record model and identity

- `MemoryRecord` (`internal/memory/record.go:88-115`) carries `ID`, `Type`, `Scope`, `Subject`, `Text`, `Summary`, `Keywords`, `Tags`, `Confidence`, `Salience`, `Source`, `OriginClass`, `SessionKind`, `Taint`, `RecalledContent`, timestamps, `ValidFrom`, `ValidUntil`, `Pinned`, `Supersedes []string`, `SupersededBy string`, `DeletedAt`, embedding identifiers and `Metadata`.
- An ID names one stored version, not a memory over time. Missing IDs get UUIDs; `hash` is a non-unique SHA-256 of trimmed text; deterministic callers use `StableMemoryRecordID` (`record.go:192-198,528-531`). There is no lineage identity.
- `Supersedes` is normalized with `normalizeStringSlice`, which **lowercases** every entry (`record.go:272,561-575`) *(verified)*. An ID containing uppercase characters would stop matching its target.
- `MemoryRecordStore` (`record.go:183-190`) has six methods: `WriteMemoryRecord`, `QueryMemoryRecords`, `GetMemoryRecord`, `UpdateMemoryRecord`, `ForgetMemoryRecord`, `CompactMemoryRecords`. SQLite and `HybridIndex` implement it.
- `MemoryQuery` already has a `Mode` string (`record.go:126-141`) *(verified)*.
- `Subject` is a normalized string: lowercased, separators to hyphens, capped at 80 bytes, falling back to the first tag, first keyword or `general` (`record.go:199-208,578-600`). Nothing treats it as an entity.
- Concept tags are eight default lexical buckets emitted as `concept:*` keywords by token matching (`internal/memory/concept_tags.go:14-74`). Storage does not enforce a vocabulary, and recall does not traverse them.
- `state.MemoryDoc` and `IndexedMemory` are legacy shapes. Both carry `SupersededBy` and not `Supersedes` (`internal/store/state/models_docs.go:67-105`, `record.go:431-518`).

### SQLite, the authoritative store

- Default path `~/.metiq/memory.sqlite`. Driver is pure-Go `modernc.org/sqlite` (`internal/memory/sqlite.go:32`) *(verified)*. The DSN passes `_busy_timeout`, `_journal_mode` and `_synchronous`, which this driver ignores (it reads `_pragma=` and `_txlock`). The same pragmas are then run once with `Exec`, so `busy_timeout=5000` and `synchronous=NORMAL` apply to one pooled connection only; WAL persists because it is stored in the file. **`foreign_keys` is never enabled** (`sqlite.go:205-217`) *(verified)*.
- Writes serialize on the backend's `b.mu`. Destructive maintenance takes `maintenanceMu` first. Lock order is `maintenanceMu` → `PromotionManager.mu` → `SQLiteBackend.mu` (`sqlite.go:74-135,413-433`).
- `memory_records` DDL is at `internal/memory/sqlite_unified.go:74-115`: `id TEXT PRIMARY KEY`, typed columns, JSON text for `keywords`, `tags`, `metadata` and `supersedes`, scalar indexed `superseded_by`, `hash`. Indexes on type, scope, subject, updated_at, deleted_at, superseded_by and hash. No foreign keys, no join tables *(verified)*.
- Typed writes go through `writeMemoryRecordWithExecutor` (`sqlite_unified.go:379`); legacy document ingestion reaches it through `insertMemoryDocWithExecutor` (`sqlite.go:438`) *(verified)*. Readers share `memoryRecordSelectSQL` (defined at `internal/memory/diagnostics.go:518`) and `scanMemoryRecordRows` (`sqlite_unified.go:951`). Callers include `compaction_v2.go:24`, `nostr_sync.go:171`, `reflection.go:303`, `diagnostics.go:414,427,449,466` and `internal/memory/vector_retrieval.go:228` *(verified)*. `queryMemoryRecordsLike` (`sqlite_unified.go:466-480`) and `GetMemoryRecord` (`:503-510`) list their columns inline, and raw `memory_records` SQL also appears in `promotion.go:719`, `internal/memory/session_forget.go:174` and `maintenance.go:81-99`.
- Sibling tables: `memory_fts` (external-content FTS5 with triggers, `sqlite_unified.go:117-143`); sources, sync state, eval cases and runs, outbox, embeddings, Nostr provenance, reindex, maintenance state and health scores (`:145-228`); `schema_version`, chunks and their FTS, embedding cache and recall tracking (`sqlite.go:263-368`); forget markers and guards (`internal/memory/sqlite_forget.go:10-35`).
- Schema changes are applied by idempotent DDL plus missing-column `ALTER` checks in `ensureUnifiedSchema`, then `schema_version` is stamped 1 (`sqlite.go:230-253,381-405`, `sqlite_unified.go:230-258`). `migrations.memory.plan/apply` plans and applies schema, FTS drift and a chunks-to-records backfill; it holds the maintenance lock, reports counts, and has no streaming progress (`internal/memory/maintenance.go:25-74,146-259`).
- **Query has no cursor or offset.** Default limit 8, maximum 50 (`sqlite_unified.go:491-518,894-948`).
- **Update is not atomic and loses history** *(verified, `sqlite_unified.go:521-553`)*. When the text materially changes, the patch is applied to the loaded record, a copy becomes the replacement with a new UUID and `Supersedes += old`, and the old ID is written back **with the patched text** and `SupersededBy`, in a separate transaction from the replacement. The superseded version therefore no longer holds its original text, and a failure between the two writes leaves a half-linked pair. The initial read happens outside `b.mu` (`:522`) and each write takes the lock separately, so two concurrent updates can both succeed. A patch that does not change the text (tags, subject, pin, confidence, type and **scope**; `applyRecordPatch`, `:995-1030`) overwrites the same ID in place.
- Forget: the default sets `DeletedAt` and a forget mode in one transaction; `local_only` hard-deletes only `chunks`, not the typed row (`sqlite_unified.go:556-598`, `sqlite.go:860-886`). Session forget records deny markers and purges typed rows, chunks and projections, and triggers block replay (`sqlite_forget.go:10-121`).
- Compaction clears pointers to missing or tombstoned targets and repairs `superseded_by` cycles by redirecting to a keeper; it never rewrites `supersedes` (`internal/memory/compaction_v2.go:136-226`).
- Tests open `t.TempDir()/memory.sqlite` (`internal/memory/unified_memory_test.go:12-19`) and inject faults with SQL `RAISE(ABORT)` triggers (`internal/memory/maintenance_test.go:141-167`).

### Other backends and projections

- `metiqd` always opens the JSON index, defaults to SQLite, and wraps a successful backend in `HybridIndex`. The backend is a single choice: an install configured for `qdrant`, `local-vector` or `json-fts` has no SQLite. If the configured backend fails to open, the daemon logs it and continues on the JSON index alone (`cmd/metiqd/main.go:1492-1498`). Config is `Extra["memory"]["backend"]` and `path`; Qdrant adds `url`, `ollama_url`, `collection` (`cmd/metiqd/main.go:735-747,1407-1433,1484-1509`, `internal/memory/backend.go:1-13`).
- **JSON index** (`memory`, `json-fts`): `~/.metiq/memory-index.json` holds `{generation, docs:[IndexedMemory]}`, one document per ID. The fixed document shape cannot carry entity or link data (`internal/memory/index.go:21-76,484-611`).
- **Local vector** (`local-vector`, `lancedb`; a JSON cosine store, not LanceDB): `~/.metiq/json-vector-memory.json` holds `{generation, docs, maintenance}` with `id, text, vector, metadata` per document. The metadata map could hold extra values but the adapter neither reads nor writes graph fields (`internal/memory/lancedb/lancedb.go:28-76,300-425`).
- **Qdrant**: one collection, one point per record with a UUID derived from the original ID; reads return the point UUID, not the original ID. Payload carries text, provenance and `superseded_by`. The code creates no payload indexes (`internal/memory/qdrant.go:25-86,431-555,891-1017`).
- **Legacy typed emulation** for non-typed backends converts through `ToDoc` and loses scope, summary, salience, distinct tags and keywords, pinning, `Supersedes`, embedding identifiers, metadata and most source detail. There is no generic Update, and Forget ignores its mode (`internal/memory/legacy_unified.go:9-160`).
- **HybridIndex**: a typed write goes to SQLite then the JSON mirror, and falls back to JSON on error; a typed query falls back on an empty or failed result; an exact Get does not fall back. The repair journal replays legacy misses from JSON toward the backend; it does not reconcile typed writes (`internal/memory/hybrid_unified.go:9-110`, `internal/memory/hybrid_repair.go:51-60,329-420`).
- **Durable Markdown**: `<root>/<user|decisions|feedback|reference|tool-lessons|project>/<subject>-<short-id>.md` with YAML frontmatter including `id`, `type`, `scope`, `subject`, `supersedes`, `tags`, provenance and taint fields. Unknown keys survive a read but are **dropped on rewrite**. Reingestion skips known deleted or superseded IDs and otherwise upserts without comparing timestamps (`internal/memory/durable_files.go:18-130,133-257`). `writeFileAtomic` is at `durable_files.go:388`.
- **Workspace file memory** feeds prompts from `MEMORY.md` and topic files and has no record IDs (`internal/memory/file_memory.go:17-48,196-377`).
- **Wiki** is a separate compiled Markdown vault: notes with YAML, `source_ids` provenance, and `.swarmstr-wiki/compiled.json` holding pages and deduplicated claims (`id`, `text`, page, source IDs, status, confidence). Pages are per file, not canonical entities (`internal/memory/wiki/wiki.go:352-450`, `internal/memory/wiki/pipeline.go:273-451`). Docs describe it as a compiled knowledge surface, not the canonical store (`docs/plan/FEATURE_PARITY_PLAN.md:693-708`).
- No backend reports capabilities beyond health, fallback status and vector probes (`internal/memory/backend.go:66-92,414-433`).

### Nostr sync

- **Durable SQLite records do not replicate today** *(verified: no caller outside `internal/memory`)*. `internal/memory/nostr_sync.go` implements export (`BuildMemoryNostrEvent` `:133`, `DurableMemoryNostrEvents` `:161`), validation (`:196`), ingest (`:219`) and replay (`:328`), but there is no production relay adapter and no daemon caller. A SQLite outbox has enqueue, due-list, attempt and backoff bookkeeping and no drain (`internal/memory/nostr_outbox.go:98-335`). Its enqueue enforces a pending cap of 10,000 by marking the **oldest** pending rows failed (`nostr_outbox.go:24,140-180`).
- Separately, `metiqd` publishes turn-derived `MemoryDoc` events through the state store (`cmd/metiqd/main.go:4885-4894`, `internal/store/state/memory_repo.go:14,65-103`).
- Both use NIP-78 kind 30078 (`internal/nostr/events/kinds.go:70`), addressable by `(kind, author, d)`. Durable records use `d=<namespace>:<wire-id>` with tags `t=swarmstr-memory`, `namespace`, `record`, `type`, `scope`, and **plaintext** JSON content `{version, namespace, record}` (`nostr_sync.go:133-158`). `MemoryDoc` events default to NIP-44 self-encryption; their tags stay clear. The self-envelope codec is `NIP44SelfCodec` (`internal/nostr/secure/envelope_codec.go:113`).
- The receiver derives a different local ID from namespace, author and wire ID (author omitted for shared projects). References such as `Supersedes` are **not translated**, so a sender-local link does not resolve on a second device (`nostr_sync.go:138-155,369-402,549-556`).
- Conflict handling for shared projects picks the strictly newer `created_at`; ties keep the incumbent, so the outcome depends on arrival order, and losers are kept with `SupersededBy` (`nostr_sync.go:270-325`). Durable records reject tombstones; nothing propagates deletion. Session forget can issue NIP-09 deletions for `MemoryDoc` projections (`internal/store/state/nostr_memory_forget.go:81-115`).
- Eligibility (`IsDurableMemorySyncEligible`, `nostr_sync.go:85-102`) admits pinned, file-backed, durable or approved records and excludes episodes, summaries and transient records. It applies **no private-scope, taint or session-kind exclusion** *(verified)*.
- Replay passes filters to an interface and sends no REQ itself; EOSE only increments a counter. `MemoryDoc` fetches stop at EOSE and never go live.
- **Relay pool seams** (`internal/nostr/relaypool/pool.go`) *(verified)*: `PublishRelay` (`:528`) returns a per-relay `PublishResult`. `SubscribeRelay` (`:485-525`) returns a `Subscription` with `Events`, `EndOfStoredEvents` and `ClosedReason` channels. `EndOfStoredEvents` closes once for the life of the subscription; `runSubscription` (`:185-318`) reconnects and re-issues the REQ internally without telling the caller, so a caller cannot see the EOSE of a later REQ or know that a disconnect happened. `ClosedReason` carries only a string and omits AUTH-handled closes. The multi-relay path closes one aggregate EOSE channel for all relays (`:339-420`), which is not proof that any single relay finished its backfill. `runSubscription` already dedupes by event ID and, on reconnect, rewrites `since` to just before the newest delivered `created_at` (`:212-248`). The pool handles OK frames, NIP-42 AUTH and reconnect backoff. It has one pool-wide `AuthRequiredHandler` (`:19-25`) and shares connections per relay URL, so one pool authenticates as one key; `internal/nostr/nip46/transport.go:30-35` is the precedent for a dedicated pool per key.
- Repository guardrails (`AGENTS.md`) apply to any work here: no polling, no timeout-based completion, EOSE-aware backfill to realtime, OK accepted flag and message handled, CLOSED reasons handled, NIP-42 AUTH, event-ID dedupe, addressable-event semantics, validation of inbound events, subscription cleanup, exponential backoff, and event-driven tests with no sleeps.

### Nostr building blocks and conventions to reuse

In the repository:

- **NIP-77 negentropy.** `internal/nostr/nip77/sync.go` has a client: `Sync` reconciles a filter with one relay and returns the IDs only one side has. It dials its own connection and takes no signer, so it cannot run against a relay that requires AUTH as it stands. Its frame limit defaults to 60,000 bytes and its batch to 50; a `NEG-ERR` is returned to the caller, not split. `SyncRelayState` (`internal/nostr/runtime/relay_nip77.go`) checks NIP-11 for NIP-77 first and has no production caller.
- **NIP-11.** `internal/nostr/runtime/relay_info.go` caches relay information documents for 10 minutes.
- **AUTH before the first frame.** `DialProtectedRelay` (`internal/nostr/relaypool/wire.go:41`) waits for a positive AUTH before the first REQ or EVENT. The app-data tools use it. `internal/nostr/changed-nip-matrix.md:11,17` records the older NIP-78 path as blocked because it read before authenticating.
- **NIP-46 remote signing.** `internal/nostr/nip46/` has a client and a server. The server answers `sign_event`, `nip44_encrypt` and `nip44_decrypt` under per-session permissions (`server.go:219-243,303-325`). NIP-46 has no method that exports a conversation key, none that computes a keyed hash, and none that takes more than one item per request. The server has no production caller: nothing in the daemon serves NIP-46 today, and this plan keeps it that way. The client can also accept a `nostrconnect://` connection (`client.go:151`), which the daemon's signer configuration does not use. The daemon's own signer is a local key or a `bunker://` URL (`internal/config/signer.go:150-182`).
- **Smaller pieces.** NIP-70 protected events (`internal/nostr/nip70/protected.go:9-67`), NIP-62 (`internal/nostr/nip62/vanish.go`), the NIP-37 private relay list (`internal/nostr/nip37/drafts.go`), and NIP-09 deletions. `internal/nostr/nip-support-classification.md` lists NIP-EE as excluded.
- **Identity.** A daemon has one signer identity. Agents are configuration IDs with no keys of their own. The owner of a partition is the resident's pubkey. No team configuration exists; `team` is only a scope label.
- **Gateway device pairing.** `device.pair.code` (`cmd/metiqd/control_rpc_device_bootstrap.go:20-169`) grants a client access to the gateway. It moves no key.
- **A signer application exists in nostrc** (`/Users/bizarro/Documents/Projects/nostrc/apps/gnostr-signer`). It was not examined for this plan.
- **Kind constants.** `internal/nostr/events/kinds.go:70` hardcodes 30078, although `go.mod` already requires `git.sharegap.net/cascadia/cascadia-go`.

In the fleet registry (`/Users/bizarro/Documents/Projects/cascadia-nips`):

- Memory is registered on NIP-78 kind 30078 with `type=memory`, a `schema=<system>.<entity>.vN` tag and `d=<type>:<namespace>:<id>`. Code must use the generated constants (`cascadia.NIP78_APP_DATA`, `TagType`, `TagSchema`), not literals.
- A new kind needs a NIP amendment, a registry entry and regenerated constants; existing kinds are to be exhausted first. Kind 78 is not registered yet.
- NIP-CAS-0011 (OCK, kind 30900) defines confidential state under a group key with a NIP-44 key envelope per reader. It is the candidate for sharing memory among several people, which this plan defers.

In the wider ecosystem (read 2026-12-24):

- **NIP-01.** `since` and `until` filter on the signed `created_at`, for stored and live events alike. An event published late keeps its old timestamp.
- **NIP-78.** Two kinds: addressable 30078, and regular 78 for many events of one type grouped by a tag. Relays should require NIP-42 AUTH and serve these kinds only to their authenticated author.
- **Buzz** (`block/buzz`) is Block's workspace for people and agents, built on Nostr. Two of its draft NIPs apply here:
  - **NIP-AE, "Agent Engrams".** Addressable kind 30174, signed only by the agent, with exactly one `d` tag and one `p` tag naming the owner. Content is NIP-44 v2 between agent and owner. The `d` tag is an HMAC of the record's slug under that pair's conversation key, so addresses reveal nothing. Bodies are `{"slug", "value"}`; `"value": null` is a tombstone; readers must ignore unknown body fields. The head is the event with the greatest `created_at`, ties broken by the lowest event ID. Relays are the agent's NIP-65 write relays. Typed links and entities are left to companion specifications, and several devices acting as one agent are not addressed.
  - **NIP-AB, "Device Pairing".** A QR code carries `nostrpair://<pubkey>?secret=<hex>&relay=<url>&v=1` with an ephemeral key and no key material. The two devices exchange ephemeral kind-24134 events under NIP-44 v2, compare a six-digit code, and then transfer a payload of type `nsec`, `bunker`, `connect` or `custom`. The session limit is 120 seconds and each step 30. It is proposed upstream (nostr-protocol/nips#2328) and not merged.
- An unrelated upstream proposal (nostr-protocol/nips#2220) also uses the name NIP-AE.

### Writers and inference pipelines

- **Agent tools** (`internal/agent/toolbuiltin/memory_unified.go:17-498`, `memory_pin.go`, `memory_rw.go`, registered at `cmd/metiqd/main.go:758-777,841-866`): `memory_query`, `memory_explain_query`, `memory_search`, `memory_stats`, `memory_health`, `memory_reflect`, `memory_apply_reflection`, `memory_write`, `memory_store`, `memory_get`, `memory_update`, `memory_forget`, `memory_delete`, `memory_pin`, `memory_pinned`. `memory_write` accepts `supersedes` and does not set the backlink (`memory_unified.go:402-405,458-463`). Tool availability is subject to tool profiles and permission policy.
- **Model extraction** runs synchronously per eligible turn document inside `AddDoc`, not per session (`internal/memory/extract.go:32-97`, `internal/memory/backend.go:600-617`). It is enabled by `METIQ_MEMORY_MODEL_EXTRACTION=true` or a non-empty `METIQ_AGENT_PROVIDER`, using a separate environment-configured runtime (`internal/memory/provider_model_extractor.go:15,118-178`) *(verified)*. The strict output is `{candidates:[{key,text,type,topic,keywords,confidence,source_refs,reason}]}`; validation requires at least 8 bytes, confidence 0.55 to 1 and a surviving transcript reference; budgets are 32k context, 2,048 output tokens, 24 results (`internal/memory/model_extraction.go:53-54,102-306`). There is no extraction-specific rate limiter, and its deadlines derive from `Background`, not daemon shutdown.
- **Reflection** stores pending candidates in `memory_reflection_candidates`, groups by normalized type, scope and exact subject, and applies through `memory_apply_reflection`. Promote copies source IDs into `metadata.reflection_source_ids`; supersede writes `Supersedes` then separately the backlink, a second non-atomic supersession path; **merge replaces rather than unions** the source-ID list (`internal/memory/reflection.go:102-129,284-383,615-765`).
- **Promotion and dreaming**: promotion needs at least 3 recalls, 2 unique queries and an average score of 0.75. Summarization (`promoteSummarizedGroup`, `promotion.go:649`) inserts a `consolidated` record and writes its ID into each source's `recall_tracking.promoted_to`. Scheduled dreaming is opt-in, defaults to six hours and **supplies no model** (`internal/memory/promotion.go:77-90,611-734`, `internal/memory/dreaming.go:136-227`, `cmd/metiqd/dreaming_job.go:62-154`). The dream diary stores candidate and committed source IDs (`internal/memory/dream_diary.go:659-737`).
- **Curation**: claims hold source IDs, scalar `supersedes` and `superseded_by`, and a `contradicts` claim-ID array. `DetectContradictions` (`curation.go:596`) is a `CurationManager` method over its in-memory topics, not a pure function. It returns unsuperseded same-topic pairs with a negation marker and an overlap count of at least three long words, always with severity `0.5` (`:640-646`); it mutates nothing. `NewCurationManager` has no production caller. Reviews are saved as JSON under `<baseDir>/reviews/`; **no daemon consumer was found** (`internal/memory/curation.go:55-99,446-519,594-655,722-751`).
- **Other writers**: turn distillation emits system-origin episodes (`cmd/metiqd/distill_turn_state.go:113-158`); `persistMemories` (`cmd/metiqd/main_handlers.go:494`); Markdown ingestion reads frontmatter; OpenClaw import maps IDs and topics (`internal/migrate/memory_import.go:386-485`).
- **Evaluation**: cases measure recall@5 and @10, empty, stale, superseded and duplicate rates, tokens, latency and reflection and promotion acceptance. Baselines are dated JSON under `~/.metiq/memory-evals/baselines`; `metiq memory eval` fails on regression and saving a baseline needs two flags (`internal/memory/eval.go:11-138`, `internal/memory/eval_baseline.go:12-120`, `cmd/metiq/memory_cmd.go:615-666`). There is no entity or link metric. CI has no memory-specific job.

### Recall and visibility

- **There is no shared visibility gate**, and no recall path traverses relations. Three paths enforce three different predicate sets:
  - *Automatic recall* (`cmd/metiqd/memory_prompt.go:284-369,712-781`): `MatchScope` plus `IsMemoryInjectionEligible` (origin owner or agent, interactive session, no taint, not recalled content) (`internal/memory/scope.go:88-126`, `record.go:350-390`). `MatchScope` requires a `memory_scope:<scope>` keyword and a `memory_agent:<agentID>` keyword for every scope, a `memory_workspace:<dir>` keyword for `project`, and a matching session for `local` (`scope.go:11-13,88-112`). **These keywords are today's partition binding.** Keywords are lowercased on normalization (`record.go:561-575`), so stored agent IDs and workspace paths are lowercased and case-distinct paths collide. `user` scope has no user-ID check; `session` and `team` add nothing beyond the scope and agent keywords. `IsMemoryInjectionEligible` takes an `IndexedMemory`, and taint is two flags, external tool and network (`record.go:376-383`).
  - *Agent tools*: `unifiedMetadataWhere` checks requested scope labels and session; outside audit mode it requires not deleted, not superseded and not expired, and it does **not** check `ValidFrom`, workspace, agent ownership or provenance (`sqlite_unified.go:915-933`). The legacy fallback lacks even the session predicate.
  - *Gateway*: `memory.get` (`handleMemoryProvider`, `cmd/metiqd/control_rpc_memory_provider.go:41-125`) requires admin or the sole resident (`canReadPrivateMemory`, `:28-39`), lifecycle predicates including `ValidFrom`, agent agreement through `RecordAgent` (`internal/memory/scope.go:131`) and trusted session attribution, and, for non-admins, session access through `WithSessionWriteAccess` (`internal/gateway/sessioncoord/sharing.go:717`) *(verified)*. A miss or a hidden record is a successful reply with `status: "not_found"`, not an error (`:84-104`). **`memory.search` calls `memoryIndex.Search` directly and bypasses those checks** *(verified, `cmd/metiqd/control_rpc_ops.go:171-180`)*; it has no `authenticatedGatewayOperator` check either, so control callers outside the WebSocket gateway reach it too.
- Ranking in the unified query weights BM25 0.48, salience 0.13, recency 0.10, confidence 0.09, pinned 0.07, durable and type 0.05 each, scope 0.03 (`internal/memory/diagnostics.go:105-162`, `internal/memory/ranking.go:40-49`); the ranker is `rankMemoryRecords` (`ranking.go:85`). MMR exists and is off by default.
- Limits: 10 hits per lane, five cross-session excerpts of 400 runes, recall capped at 8% of the window; unified tools cap at 50 results and 200 lexical candidates; optional active recall defaults to 1.5 s (`memory_prompt.go:24-31,343-369`, `internal/memory/active_recall.go:16-24`).
- Feedback-loop guard: assistant output produced with injected memory is marked `RecalledContent`, and both extractors skip it (`cmd/metiqd/main.go:5366-5372`, `extract.go:30-40`).

### Gateway, events, CLI and Web UI

- Methods today: `memory.search`, `memory.get`, `memory.status` (read), `memory.intents.arm/cancel` (write), `memory.forget`, `memory.compact` (admin), `doctor.memory.status`, the `doctor.memory.*` dream-diary and reset methods, and `migrations.memory.plan/apply` (`internal/gateway/methods/schema_methods.go:11,29-52`, `internal/gateway/methods/descriptors.go:171-198,490-505`, `cmd/metiqd/control_rpc_memory_maintenance.go:43-275`). `MemorySearchRequest`, `MemorySearchResponse` and `DecodeMemorySearchParams` live in `internal/gateway/methods/schema_common.go:102-154`. There is no `memory.list`, `memory.put`, graph or link method.
- **No memory event exists on the WebSocket bus.** The closest patterns are `sessions.changed`, filtered by visibility, and the ungated `board.changed`, `canvas.update` and `config.updated` (`internal/gateway/ws/event_bus.go:38-54,117-129,190-234`). `AllPushEvents` (`event_bus.go:181`) is the list advertised in `hello-ok` (`cmd/metiqd/main.go:7208`).
- **Error vocabulary.** The gateway has five top-level error codes: `NOT_LINKED`, `NOT_PAIRED`, `AGENT_TIMEOUT`, `INVALID_REQUEST`, `UNAVAILABLE` (`internal/gateway/protocol/errors.go:3-9`) *(verified)*. Finer distinctions travel in `error.details`, for example `code: METHOD_SCOPE_REQUIRED` for a missing scope (`internal/gateway/ws/runtime.go:1609`). That scope check runs only when `principal.ScopesEnforced` is set (`runtime.go:1608`). Handler errors reach the client through `mapGatewayWSError` (`cmd/metiqd/control_rpc_transport.go:224-250`) *(verified)*, which matches message substrings: `not found`, `invalid` or `required` become `INVALID_REQUEST`; `forbidden` or `unauthorized` become `NOT_LINKED`; anything else becomes `UNAVAILABLE`. Compare-and-set conflicts have a typed error, `methods.PreconditionConflictError` (`internal/gateway/methods/conflict.go:5-11`), mapped to `INVALID_REQUEST` with details `resource`, `expected_version`, `current_version`, `expected_event` and `current_event`.
- Frame limit: the runtime option `MaxPayloadSize` defaults to `1 << 20` (`internal/gateway/ws/runtime.go:229-230`).
- Adding a method: constant, request type and decoder, descriptor and scope, registry list, handler dispatch, `SupportedMethods`, `hello-ok` advertisement, and contract coverage in `docs/protocols/schema/gateway-v4/gateway.schema.json` and `internal/gateway/protocol/contract/` (`internal/gateway/methods/method_registry.go:423-482,632-655`). A mutating method also needs a replay policy (`methods.ControlMethodReplayPolicy`, `method_registry.go:591`) and a decision on the `ControlPlaneWrite` flag: flagged methods share a limit of 3 writes per minute per connection (`internal/gateway/ws/runtime.go:1618`, `cmd/metiqd/main.go:7218`). The method and event lists are fixed at startup; `methods.WithMeetingTranscriptMethods` (`main.go:7196`) is the precedent for a conditional method set.
- Existing paging convention: an opaque base64url cursor returned as `nextCursor` and **omitted** at the end of a list (`internal/gateway/methods/schema_sessions_catalog.go:40,64`, `cmd/metiqd/control_rpc_session_catalog.go:212-217`), with defaults 50 or 100 and maxima 200 or 500 (`schema_sessions_catalog.go:109-138`).
- The CLI (`cmd/metiq/memory_cmd.go:22-47`) uses local stores, not RPC: `search`, `stats`, `list`, `import`, `compact`, `repair`, `health`, `eval`, `backends`, `sync`. `metiq memory sync` already exists (`memory_cmd.go:789`): it prints legacy outbox statistics and, with `--force-republish`, resets failed outbox rows. The Web UI calls search and status only.

### Prior art in the repository

- There is no standalone design document for the unified memory layer. The original briefs are closed beads `swarmstr-181c` and `swarmstr-n8ao` (typed SQLite FTS5 MVP, then explainable retrieval, reviewable reflection, optional vectors, durable sync and telemetry). Related closed work: `swarmstr-6efs` (session erasure, tombstones, standing intents), `swarmstr-qrx.9.1` and `.9.5` (episodic references, stale and contradicted-memory review), `swarmstr-frp2.4`, `.5` and `swarmstr-fe6c` (wiki compilation and claim health), `swarmstr-rnix` and `swarmstr-qc53` (reviewed curation, persistent dreaming), `swarmstr-n8ao.5` (sync). No entity or link epic exists, and nothing in the docs rejects a graph.
- Compatibility promises: `memory_search`, `memory_store` and `memory_delete` stay; SQLite still dual-writes legacy documents, and a replay does not replace a typed record changed since ingestion (`sqlite.go:436-515,1129-1137`).
- Stale docs: `docs/MEMORY_SCHEMA.md:3-69` describes `MemoryDoc` and has an out-of-date encryption note; `docs/concepts/memory.md:266-290` still says JSON is the default.

### Reference systems

- **Hermes**: memory is free-text chunks in `MEMORY.md` and `USER.md`. Its Starmap draws those chunks and skills as nodes; memory-to-skill edges are computed by token overlap and there are no memory-to-memory edges. Edits resolve a text fingerprint under a lock and reject stale targets.
- **OpenClaw**: Markdown is the source of truth with a SQLite index. Its `memory-wiki` has entity, concept, synthesis, source and report pages; directed page relationships in YAML with kind, weight, confidence, evidence kind and privacy tier; page IDs, canonical IDs and aliases; claims with statuses including contested and superseded, and evidence. Its "relationship graph" is a Markdown report, not an interactive view. Lint flags broken links and stale claims.

### External research (read 2026-12-24; confirm before relying on figures)

- **Three distinct objects**: a memory's stable identity, a particular revision, and an assertion relating two things. Supersession is known from the write path; contradiction is an inference that may be wrong.
- **Graphiti / Zep**: episodes, entities and fact edges with episode provenance; bi-temporal fields (`valid_at`/`invalid_at` for when a fact held, `created_at`/`expired_at` for when the system recorded or retired it); an LLM invalidates contradicted edges without deleting history, favouring incoming information; entity candidates from embedding plus full-text search, then LLM adjudication; retrieval by BM25, cosine and seeded breadth-first expansion with reranking.
- **Entity resolution**: generate candidates from scoped normalized names and aliases, then lexical and vector similarity; adjudicate with an abstain option. Known failures are over-merging people with the same name, entity sprawl from missed aliases, and hallucinated relations that spread through retrieval. Preserve original mentions, store aliases as many-to-many assertions, record merge and split decisions separately from canonical IDs, and undo by reversing assignments.
- **Predicates**: closed sets validate and traverse consistently; open sets fragment. Per-label reliability of LLM extraction for `supports`, `contradicts`, `refines`, `caused-by` and `part-of` on agent memories is unconfirmed. Derive lineage deterministically and treat inferred contradiction and causality as reviewable.
- **SQLite graph storage**: adjacency rows with stable edge IDs and indexes starting `(src, type)` and `(dst, type)`; recursive CTEs with depth and row limits are the usual traversal (§3.6 uses bounded adjacency reads instead so both stores share semantics); cap hops, per-node fan-out and total nodes and edges, and return a truncation flag. Benchmark skewed hubs, not just edge count. Qdrant payload can index endpoint IDs but does not replace joins; keep Qdrant and JSON as rebuildable projections.
- **Graph in retrieval**: HippoRAG reported up to 20 points on multi-hop QA; Mem0's graph raised a LoCoMo judge score from 66.88 to 68.44 while search p95 rose from 0.200 s to 0.657 s. Start with entity, lexical and vector seeds plus one filtered hop.
- **Trust**: memory poisoning through ordinary interaction is demonstrated (MINJA, 2025). Treat labels, facts and summaries as untrusted data; keep source, confidence and review status separate; quarantine suspect writes; propagate taint to derivatives; never let retrieved text grant tool authority.
- **Replication**: the common pattern gives records, entities and edges independent addressable events (`kind:pubkey:d`), references logical items with `a` tags and immutable evidence with `e` tags (§3.7 uses one addressable event per memory head and regular events for the rest, and keeps every reference inside the ciphertext); address replacement loses history and does not reconcile different signing keys; NIP-09 is a request, not erasure; use application tombstones and define concurrent add and remove and dangling endpoints explicitly; replicate merge decisions separately.

## 2. Current state: what blocks the change

| Boundary | Existing flow to reuse | What blocks this change |
|---|---|---|
| Typed record writes | `MemoryRecordStore` is the typed API. SQLite legacy ingestion also reaches `writeMemoryRecordWithExecutor` through `insertMemoryDocWithExecutor`. Reuse normalization, the transaction executor, FTS triggers, write counters and forget admission. | `UpdateMemoryRecord` writes patched text to the old ID, then inserts the replacement separately, after a read outside the lock. Patches that leave the text alone overwrite the same ID in place. Reflection has a second, non-atomic supersession path. `Supersedes` normalization lowercases identifiers. |
| Backend selection | `main.go` opens the base `Index`, selects a backend, and normally constructs `HybridIndex`. Keep `Backend` and `Store` compatibility and reuse the lexical and vector ranking paths. | `HybridIndex` can turn a typed write failure into a successful JSON projection write; legacy typed emulation loses fields. Qdrant returns its point UUID instead of the original ID. None is safe as a second graph authority. |
| File surfaces | `WriteDurableMemoryFile` and `ParseDurableMemoryFile` own typed frontmatter; `writeFileAtomic` and the entrypoint preflight are reusable. Workspace prompt files and the compiled wiki are separate surfaces. | Frontmatter rewrite drops unknown keys. Reingestion can overwrite a current version without checking freshness, and no file carries graph retirement or erasure state. |
| Automatic writers | `AddDoc` persists a turn document and invokes the existing model extractor. Reflection records source IDs; summarized promotion records `recall_tracking.promoted_to`; curation detects claim contradictions but produces no graph mutations. | There is no common graph mutation boundary and no daemon-owned enrichment worker. Candidate claims, topic names and concept tags are not canonical entities. |
| Retrieval and authorization | `handleMemoryProvider` validates the gateway operator, resident or admin access, agent attribution, lifecycle and session access. `memory_prompt.go` independently applies scope and injection checks. Reuse `RecordAgent`, the session coordinator and existing rankers. | `memory.search` bypasses `memory.get` admission. Tool queries have weaker predicates, and the legacy fallback is weaker still. None of these paths can safely traverse, or even count, hidden graph relationships. |
| Replication | `nostr_sync.go` implements a plaintext v1 codec and SQLite ingest and replay; `nostr_outbox.go` implements retry bookkeeping. `relaypool.Pool` already owns socket, OK, AUTH and reconnect behaviour. A NIP-77 client, a NIP-46 client and server, the NIP-11 cache and NIP-70 tagging exist. `state.MemoryRepository` is a separate turn-document projection. | No daemon durable-sync subscriber or drain exists. v1 exposes metadata, cannot preserve cross-device references or deletions, and resolves conflicts by arrival order on ties. `SubscribeRelay` signals EOSE once and hides reconnects; the multi-relay EOSE channel is aggregate. Reconnects re-issue the REQ with a rewritten `since`, which hides events published late. The NIP-77 client cannot use an authenticated connection. No flow moves a key or a signing connection to a second device. |
| Gateway | Constants → descriptor and scope → registry → dispatch → advertisement → curated v4 schema and fixtures. `AllPushEvents` is the event-discovery seam. | No list, put, graph, link or memory invalidation contract exists. A registry entry alone does not make a method callable or safe. |

**Approach: a targeted refactor of the typed mutation and read boundaries.** Retrieval, the wiki, `MemoryDoc` and the relay pool are not rewritten.

Alternatives rejected:

- *A graph sidecar storing only edges.* It would still depend on lossy records for authorization and could not commit a version change, its links and its erasure atomically.
- *A separate graph database.* It adds a second transactional authority and solves neither problem.

## 3. Design

### 3.1 Identity, versions and links

**IDs.** IDs are opaque and case-sensitive. Trim surrounding whitespace on input; never tokenize, lowercase or infer identity from text. New local objects get UUIDs. Deterministic migration IDs and derived-assertion IDs use `StableMemoryRecordID` with a separate domain prefix per object kind. A record ID identifies one version; a lineage ID identifies the memory. Neither identifies a device, operator, resident, agent or entity.

**Lineage and partition.**

- Add `MemoryRecord.LineageID` (`lineage_id`) and a trusted `PartitionKey` (`partition_key`). A lineage owns exactly one partition and one selected head.
- A partition key encodes the scope and the applicable owner, workspace, agent or session as an unambiguous tuple. It is built from daemon-resolved identifiers, never from tool parameters or arbitrary metadata.
- For `team`, membership comes from a new configuration surface, `Extra["memory"]["teams"]`: a list of `{team_id, agents, operators}` naming the agent IDs and operator pubkeys that belong. The partition is the team ID. A caller not listed is denied, and an install with no teams configured denies all team access.
- For legacy rows the binding source is the `memory_scope:`, `memory_agent:` and `memory_workspace:` keywords (§1). They were stored lowercased, so a legacy agent or workspace value is accepted only when it matches exactly one configured value without regard to case.
- Legacy rows whose binding is missing or ambiguous go to a quarantine partition for explicit admin repair. Never infer permission from text or `subject`.

**Versions.**

- A successor takes the same lineage and partition and gets a new record ID. The predecessor keeps its text, source, tags and timestamps. Lifecycle pointers (`Supersedes`, `SupersededBy`) are a compatibility projection, not revision content.
- A change to text, summary, tags, subject, type or confidence makes a new version. Identical normalized content and attributes are a no-op.
- **Pin is an attribute of the lineage, not of a version.** It changes in place with the actor and time recorded, creates no version and keeps no history. `MemoryRecord.Pinned` is filled from the lineage when a head is read.
- A partition move is a new lineage, not an edit. An edit whose patch would change the scope, or anything else that determines the partition, is rejected as an invalid request (`memory_update` accepts `scope` today; this is a behaviour change). To move a memory, create it in the target partition and forget the original.
- Never fall back to an older version when the head is hidden, expired or forgotten. The same holds in replication: when the selected head is revoked, the lineage is unavailable until a new operation selects a head (§3.7).
- Confidence and tag changes are versions, so each one mints a record ID, a Markdown file, a projection update and, where eligible, a sync operation. A reference held to the previous version stops resolving as current (see §3.5).

**Concurrency.** A local edit compares the expected head ID inside the mutation. A stale edit is a conflict. A missing target and an invisible target are indistinguishable to the caller.

**Supersession targets.**

- A new write may name several supersession targets. Targets in different lineages are not silently merged: one explicit edit target identifies the lineage to advance, and other targets produce cross-lineage `supersedes` links.
- An unqualified legacy `supersedes` list (for example from `memory_write`) advances a lineage only when it names exactly one visible current target in the writer's partition. Otherwise the write creates a new lineage and records links to the authorized targets.
- Deterministic dedupe may retire an independent lineage and point it at the keeper for history. It does not move that lineage's other links to the keeper.
- `supersedes` is stored **newer → replaced**, with exact version evidence. Within a lineage it is served in history as a version edge, not as a lineage self-loop. Across lineages it retains both exact revisions; a current graph edge still requires two visible current endpoints.
- The existing `Supersedes` and `SupersededBy` fields remain as compatible projections. The scalar backlink names the selected successor, not every branch.

**Closed link vocabulary.**

| Kind | Endpoints and direction | Writers |
|---|---|---|
| `supersedes` | Lineage → lineage, including same-lineage history; exact newer and older versions required | Mutation engine, migration, maintenance |
| `derived_from` | Derived lineage → source lineage; exact source version required | Reflection and summarized promotion |
| `related_to`, `supports`, `refines`, `part_of`, `caused_by` | Lineage → lineage; for `part_of`, member → whole; for `caused_by`, effect → cause | Operator, agent, model proposal |
| `contradicts` | Lineage → lineage; stored from the lexicographically smaller ID to the larger, displayed as symmetric | Operator, agent, curation, model proposal |
| `mentions` | Lineage → entity, anchored to an exact source version | A read projection of a mention, not a writable link |

Rules for all links:

- Ordinary links follow current lineage heads. Evidence stays anchored to the versions that supported the assertion.
- A model or curation link becomes ineligible for recall when its evidence is no longer current. The current graph may show that stale-evidence state only when the underlying evidence is readable by the caller.
- Self-links (other than same-lineage supersession history) and cross-partition links are rejected.
- `subject` and `concept:*` remain lexical metadata and filters. No entity is generated from them.
- There is no wiki projection and no mapping between wiki pages and entities.

**Link shape.** A link has:

- a stable `link_id`;
- immutable revisions, each with `revision_id` and optional `previous_revision_id`;
- typed endpoints and a kind;
- `confidence` in `[0,1]`;
- `created_at`, and optional `valid_from` / `valid_until` (half-open interval);
- provenance;
- a state: `proposed`, `active`, `rejected` or `removed`.

Provenance is a closed source class (`operator`, `agent`, `lineage`, `reflection`, `promotion`, `curation`, `model`, `legacy`), the authenticated actor or producer ID, an optional model, provider and version, a source assertion key, and the exact evidence version IDs.

Taint is the union of evidence taint and source taint. Reviewing a link cannot clear it.

Logical uniqueness for a live assertion is `(partition, kind, src, dst, producer, assertion_key)`, so independent producers keep independent evidence for the same pair.

Confidence defaults: an explicit link uses `1` if omitted; a structural link uses `1`; curation uses the detector's severity; a model suggestion must be at least `0.65` and is capped at `0.79`.

**Link edits.**

- `put` advances a link revision using the expected revision. Approving a proposal is such a revision.
- `put` cannot change endpoints, kind or original provenance. To change those, remove the link and create another.
- Removal appends a terminal revision and suppresses automatic re-creation for the same producer and assertion key.
- An exact repeat of a terminal operation with the revision it returned is a no-op. A stale expected revision is a conflict. A deliberate new explicit assertion uses a new ID.
- `supersedes`, `derived_from` and `mentions` cannot be edited as ordinary links.
- `rejected` and `removed` links are not returned in the current graph.

### 3.2 Entities, evidence and reversible resolution

Add `MemoryEntity`, `EntityAlias`, `MemoryMention` and `MentionAssignment` in `internal/memory/graph.go`.

**Entities.** Kinds: `person`, `organization`, `project`, `tool`, `place`, `concept`, `other`. An entity has an immutable ID, a kind, a partition and creation provenance.

**Display label.** The canonical display is an evidence-backed alias: the oldest currently visible alias, ties broken by alias ID. An alias's age is the creation time of the record version that holds its evidence mention, and its ID is the pair `(mention_id, normalized_label)`; both derive from evidence, so reassignment and undo preserve alias age and both authorities order aliases identically. If none is visible, show only the oldest visible mention's literal label. Never expose a hidden alias, and never expose an entity only because its ID exists.

**Mentions.** A mention has an ID, a record version ID, the exact original label, a UTF-8 byte range `[start,end)`, a kind, and extraction confidence and provenance. Mention IDs deduplicate by version, span and kind. Old versions keep their mentions for authorized history; only head mentions contribute to the current graph.

**Aliases.** Aliases are many-to-many assertions keyed by entity, normalized label and evidence mention. Matching uses Unicode normalization, case folding and whitespace collapse; display never does.

**Assignments.** A mention's current assignment is either `assigned(entityID)` or `unresolved`.

**Resolution.**

1. Generate up to eight candidates in the same partition and of the same kind: exact normalized alias first, then lexical similarity, then vector candidates if available. Break ties by entity ID.
2. The model chooses an offered ID, `new`, or `abstain`.
3. Assign to an existing ID only at confidence ≥ `0.85` and with cited evidence.
4. Create on `new` at ≥ `0.85` only if there is no exact-name candidate; otherwise abstain.
5. An exact name alone never means two people are the same.
6. Unknown IDs, invalid spans and hidden evidence cannot authorize an assignment.

**Merge, split and undo.** These are explicit admin operations over **enumerated mention assignments**. They are not rewrites and not permanent entity redirects.

- Merge moves selected mentions to an existing entity. Split creates a new entity of the same kind and moves selected mentions to it.
- A batch holds at most 200 assignments. Every expected assignment revision must match or nothing changes.
- Each operation records a decision ID, the actor, the time, and the before and after assignments.
- Undo appends inverse assignments, and only if the affected revisions still match the decision's outputs.
- Alias membership is derived from assignments and evidence, so reassignment cannot strand an old alias on the wrong entity.
- An entity with no visible current support is invisible.
- No automatic merge of same-name entities, and no mapping of entities to user profiles.

### 3.3 Authority, store interface and migration

**Interface.** Keep the six `MemoryRecordStore` method signatures. Add an internal `GraphStore`, implemented by SQLite and by the portable store, with synchronous, context-aware operations:

| Operation | Contract |
|---|---|
| `ReadGraph(ctx, query, access)` → page or error | Current neighbourhood, filtered subgraph, or lineage history; one consistent read view per call. |
| `ListRecords(ctx, filter, access)` → page or error | Authorized current versions in a stable order. Exact record reads still use the existing internal store method plus the access gate. |
| `ApplyGraphMutation(ctx, mutation, actor)` → receipt or error | A closed set of mutation variants: create, revise or forget a record; create, revise or remove a link; add mentions and assignments; resolve entity assignments; apply imported operations. Admission, compare-and-set, lifecycle changes and the enqueue of durable local work happen in one transaction. |
| `GraphStatus(ctx)` → status or error | The actual authority (one of `sqlite`, `json`, `unavailable`), schema version, projection lag, migration state, and sync and enrichment health. No private object values appear in health. |

The interface is declared whole in MG1.2, which implements the link, mention, assignment, decision and work variants and their storage reads. The record variants of `ApplyGraphMutation` land in MG1.3, the authorized `ReadGraph` and `ListRecords` in MG3.1 and MG3.3, and the full `GraphStatus` in MG2.2; until then those operations return a typed unavailable error and nothing advertises them.

`GraphStatus` is surfaced through `memory.status` (authority and readiness only) and `doctor.memory.status` (full detail, including the consistency checks below).

**Which install gets which authority.**

| Configured `backend` | Authority | Notes |
|---|---|---|
| `sqlite` (the default) | SQLite | The JSON index remains a projection. |
| `memory`, `json-fts` | Portable JSON | The JSON index supplies lexical candidates. |
| `local-vector`, `lancedb` | Portable JSON | The vector file supplies candidates. |
| `qdrant` | Portable JSON | Qdrant supplies candidates. |
| Any registered third-party backend | Portable JSON | Joins by record ID. |
| `sqlite` configured but failing to open | `unavailable` | Today the daemon continues on the JSON index. That fallback remains for legacy search only; graph methods, typed writes and tools report unavailable. This is a behaviour change. |

- Requests never supply `actor` or `access`; the daemon or a trusted internal writer constructs them.
- A commit receipt lists changed object IDs and before and after visibility descriptors for internal consumers. Readers are not given a global generation.
- Inside a write, reuse the storage transaction executor. Never call the network or a model from inside a transaction.
- Normalize and validate before opening the transaction; reload mutable preconditions inside it.
- Only a committed change clears relevant caches and wakes downstream workers.

**SQLite v2 schema.** Conventions: `TEXT` for IDs and enums; `INTEGER` for counters and for UTC Unix milliseconds in the new graph tables; `REAL` for confidence; UTF-8 JSON `TEXT` for bounded structured fields. Every listed column is non-null unless marked `?`. JSON arrays default to `[]`. Booleans are `INTEGER` constrained to 0 or 1. Existing record timestamp columns keep their existing seconds representation.

| Table | Columns and keys |
|---|---|
| `memory_records` (additions) | `lineage_id TEXT NOT NULL DEFAULT ''`, `partition_key TEXT NOT NULL DEFAULT ''`; indexes `(lineage_id,id)` and `(partition_key,id)`. Empty values are allowed only during migration; unbound legacy rows receive a quarantine partition. |
| `memory_lineages` | `id PK, partition_key, head_record_id?, pinned DEFAULT 0, pinned_at?, pinned_by?, created_at, retired_at?`; index `(partition_key,id)`. A retired head is not current. |
| `memory_graph_links` | `link_id PK, partition_key, kind, src_lineage_id, dst_lineage_id, producer, assertion_key, head_revision_id`; unique `(partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key)`; adjacency indexes `(src_lineage_id,kind,link_id)` and `(dst_lineage_id,kind,link_id)`. |
| `memory_graph_link_revisions` | `revision_id PK, link_id, previous_revision_id?, state, confidence, created_at, valid_from?, valid_until?, provenance_json, taint`; index `(link_id,created_at,revision_id)`. |
| `memory_graph_evidence` | `object_kind, revision_id, record_id, role`; composite primary key over all four; reverse index `(record_id,object_kind,revision_id)`. Roles: `source`, `target`, `support`. |
| `memory_graph_entities` | `id PK, partition_key, kind, created_at, provenance_json`; index `(partition_key,kind,id)`. |
| `memory_graph_mentions` | `id PK, record_id, kind, label, normalized_label, byte_start, byte_end, confidence, provenance_json, head_assignment_id?`; unique `(record_id,byte_start,byte_end,kind)`. |
| `memory_graph_assignments` | `revision_id PK, mention_id, previous_revision_id?, entity_id?, decision_id?, created_at, provenance_json`; indexes `(mention_id,revision_id)` and `(entity_id,mention_id,revision_id)`. A null entity means unresolved. |
| `memory_graph_aliases` | `entity_id, mention_id, normalized_label, display_label`; primary key `(entity_id,mention_id,normalized_label)`; index `(normalized_label,entity_id,mention_id)`. Rebuildable from current assignments. |
| `memory_graph_decisions` | `id PK, partition_key, operation, inverse_of?, created_at, provenance_json, changes_json`; operations `merge`, `split`, `undo`. |
| `memory_graph_work` | `kind, work_key, payload_json, attempts DEFAULT 0, due_at, last_error?`; primary key `(kind,work_key)`; index `(kind,due_at,work_key)`. Kinds: `projection`, `markdown`, `enrichment`, `curation`, `signer` (key operations waiting for a remote key holder). A key identifies a desired authoritative revision, not a pointer to a mutable payload. |
| `memory_graph_denials` | `kind, id, created_at`; primary key `(kind,id)`; kinds `record`, `lineage`, `assertion`, `replica_object`. Stores no memory content. |
| `memory_graph_sync_objects` | Primary key `(space,kind,object_id)`; `local_id?, address?, revoked DEFAULT 0`; unique `(space,kind,local_id)` where bound. `space` is the agent and owner pubkeys. Maps local objects to wire object UUIDs. `address` caches a derived `d` value, so the key holder is asked once per address. |
| `memory_graph_sync_operations` | Primary key `(space,operation_id)`; `event_id, object_kind, object_id, predecessors_json, envelope_json, state, created_at`; index `(space,object_kind,object_id,created_at,event_id)`. States: `pending`, `applied`, `revoked`, `conflict`. Holds staged bodies, applied history and losing branches kept for review. |
| `memory_graph_sync_pending` | Primary key `(space,missing_object_id,operation_id)`. The missing-dependency index for staged operations. |
| `memory_graph_sync_events` | Primary key `(space,event_id)`; `event_kind, created_at, disposition, event_json?`; index `(space,event_kind,created_at,event_id)`. Every event held for the space, signed locally or received: this is the local set that reconciliation compares with a relay, and the source for re-publishing. Dispositions: `sealed` (fetched and verified, not yet decrypted), `applied`, `pending`, `replaced` (an older head), `invalid` (ID kept, body dropped, never fetched again). |
| `memory_graph_sync_outcomes` | Primary key `(space,event_id,relay_url)`; `accepted, reason?, attempts DEFAULT 0, due_at?`. The last OK outcome per relay and the next attempt time of a failure. Not a delivery queue. |
| `memory_graph_sync_devices` | Primary key `device_id`; `space, label, paired_at`. A record of the key copies this daemon has made. Signer sessions are not listed here; the signer owns them. |

Unresolved dependency state for an imported operation is persisted with the operation in the same transaction, and pending operations are indexed by the missing object.

Follow-up `swarmstr-pus4r.33`: graph work and signer work carry typed object references. SQLite v2 adds reverse indexes over the reference kind and ID; the idempotent upgrade from open or memory migration apply derives references for existing work once. Portable envelope v3 persists the same references and builds its reverse lookup at open. Older envelopes remain readable and are upgraded on the next committed write. Both stores distinguish record IDs (which identify individual versions) from lineage, link and link revision IDs. Whole-store exports and curation subject scans operate on surviving state and are not tied to any single record. Explicit forget-cleanup work survives until the projections acknowledge it.

Constraints:

- Enforce enums, finite confidence, range ordering and uniqueness in both stores. In SQLite use `CHECK` constraints for stored scalars.
- Do **not** depend on SQL foreign keys in v2. Remote and legacy evidence can arrive out of order, and a foreign key would reject it. Use transactional checks for local writes, and a separate, invisible pending-import state for unresolved remote dependencies.
- Fix the connection settings as part of this work: pass `busy_timeout` and `synchronous` as `_pragma=` DSN parameters so that every pooled connection gets them, and open mutation transactions with `_txlock=immediate` so that a compare-and-set cannot fail on a lock upgrade.
- Index reverse dependencies for erasure, and validate consistency in `doctor.memory.status`.
- Do not use `INSERT OR REPLACE` on authoritative revisions. An identical replay is a no-op; a different body under the same revision ID is a conflict.

**Atomic update.** `UpdateMemoryRecord` reads under `b.mu` inside the write transaction, copies the old record, normalizes the proposed successor, and changes the head and the compatibility pointers in the same transaction as the FTS effects, counters, evidence and work rows. This applies to every patch that changes a versioned attribute, not only to text. The JSON implementation applies the same transitions to a private copy.

**Authority lock.** Both authorities use one OS advisory lock on a sibling file (`<store path>.lock`): `flock` on Unix and `LockFileEx` on Windows. The daemon holds it for as long as the authority is open. A standalone command that mutates must acquire it exclusively and fails fast if it cannot; read-only standalone commands do not need it. Crash recovery relies on the operating system releasing the lock when the process dies, never on whether the file exists.

**Locks and cancellation.**

- Keep the order `maintenanceMu` → `PromotionManager.mu` → `b.mu`. Inner executor helpers never reacquire these locks.
- Do not hold store locks across file, model, relay or gateway session-coordinator calls.
- Cancellation before commit aborts. Once committed, cancellation does not undo state or its persistent follow-up work.

**Migration.**

- Run the same idempotent upgrade from SQLite open and from `migrations.memory.apply`. A dry run creates no tables and alters no rows.
- Backfill missing chunks first. Before the existing pointer repair runs, snapshot both directions of legacy supersession.
- Group into one lineage only chains that are acyclic, unbranched, in one partition, and whose forward and backward pointers agree. The lineage ID is deterministic, derived from the oldest (root) ID.
- Give every other version its own lineage. Keep every identifiable legacy assertion with its direction and evidence. Report dangling, cyclic, ambiguous and unbound cases.
- Do not fabricate predecessors or historical text. The text overwritten by the old update defect is gone.
- Preserve legacy hide decisions on ambiguous rows until reviewed.
- Backfill reflection source evidence and real `promoted_to` record references. Never treat a topic string as a record ID.
- Take a WAL-consistent backup before the first v2 stamp, through the existing `backup_enabled` path (`cmd/metiqd/main.go:1434-1436`). If backups are disabled, the migration report says so.
- Use deterministic IDs and one startup migration transaction for the graph backfill and the version stamp. Propagate errors; never advertise partial capability. Graph methods are advertised at startup only (§3.5), so a store migrated later with `migrations.memory.apply` needs a daemon restart before clients see them.
- The existing FTS repair remains a separate maintenance operation.
- Stamp v2 only after the required schema and data checks succeed.

**Portable JSON store.**

- Used only on installs explicitly configured without SQLite. Opens `Extra["memory"]["graph_path"]`, default `~/.metiq/memory-graph.json`.
- Envelope: `schema_version: 2`, `generation: uint64`, and collections `records`, `lineages`, `links`, `link_revisions`, `evidence`, `entities`, `mentions`, `assignments`, `decisions`, `denials`, `forgotten_sessions` (mirroring SQLite's session guard, which refuses writes from a forgotten session even for an unseen record ID), `work`, `sync_objects`, `sync_operations`, `sync_pending`, `sync_events`, `sync_outcomes`, `sync_devices`, and `candidates`, with the same logical fields as SQLite. Reflection commits candidate status and graph changes in one snapshot on either authority. Version 1 snapshots load with an empty candidate collection and are saved as version 2 on the next commit. Unknown fields are rejected in both versions. Aliases and indexes are derived at open.
- Before advertising the graph, import a complete snapshot of local legacy records and lifecycle guards once. Where projections disagree, prefer the local JSON document and record a conflict. Do not infer missing typed fields.
- The authority lock above covers the daemon and standalone writers.
- Writes are serialized: copy, validate, write, fsync, rename, publish. A failure before the rename leaves the old snapshot.
- Refuse corrupt or future schemas; never reinitialize over them.
- Needs no SQLite. Each write rewrites the file, so cost grows linearly with size. There is no performance parity promise.

**Projection joins.**

- With graph authority enabled, typed reads and writes cannot fall back to legacy emulation.
- The base JSON index, the local vector store and Qdrant return candidate version IDs. Hydrate and authorize them against the authority before producing results, debug output, counts or text.
- Persist `record_id` in the Qdrant payload and return it instead of the point UUID. Rebuild old points from authoritative records; do not guess IDs that cannot be reversed. Local vectors already carry original IDs.
- Rebuild projections with retryable work keyed by the desired revision. Supersession removes or retires older search entries. Hard erasure removes vectors and cached content.
- A missing or failed projection degrades candidate generation, not graph integrity.
- Loss of a configured SQLite authority never activates a second writable JSON authority.
- Existing projection fallback remains only for unrelated legacy functionality that does not expose private content through the shared memory surfaces.

**Forget and compaction.**

- Soft delete hides the selected version. If it is the head, the lineage becomes unavailable; no older version is exposed.
- Forget modes applied to published data revoke its replicated representation. `local_only` additionally blocks replay on this install and does not request remote deletion.

| Effect on | Default forget (soft delete) | `local_only` | Session erasure |
|---|---|---|---|
| The version | Hidden; row kept with `DeletedAt` | Hidden, and its content purged locally (today only its chunks are deleted and the typed row stays visible; that gap closes) | Content purged; denial marker kept |
| The lineage | Unavailable if the version was the head | Unavailable if the version was the head | Unavailable; descendants by evidence are followed |
| Links whose evidence is that version | Out of the current graph and out of history; rows kept | Payload purged | Payload purged |
| Mentions and aliases from that version | Out of the current graph; entity labels recomputed | Purged | Purged |
| Markdown copies | Topic file marked `deleted_at` | Topic file removed | Topic files removed |
| Projections | Search entries retired | Vectors and cached content removed | Vectors and cached content removed |
| Replication | Revocation sent for each published object | No revocation; local replay blocked | Revocation sent for each published object |

- Session erasure expands through trusted evidence dependencies, including reflected and promoted descendants. Purge affected record content, mentions, aliases, evidence, link and decision payloads, queues, Markdown copies and projections. Keep only denial markers and the opaque replication revocations that are required.
- If a link derives from both forgotten and surviving evidence, remove it; do not keep its old payload.
- Entity labels are recomputed from survivors.
- Persist the forget intent before external cleanup. Do not report erasure as complete until mandatory projections are clean.
- Compaction may retire, dedupe and repair derived indexes. It never clears an authoritative denial, rewrites history or resurrects a predecessor.
- MG2.4 covers local lifecycle and preserves the legacy session relay cleanup. Published graph-object revocation is verified by MG6.6; no graph objects are published before phase 6. MG2.4 adds no revocation queue.
- Hard erasure retains opaque IDs for session attribution, dependency reachability and work admission (`memory_graph_erasure_edges` in SQLite, `erasure_edges` in JSON). This lets a later session erase a derivative even when an earlier `local_only` forget already removed its source and link payload. Session receipts use the authority’s scoped erasure set, not the global denial list. `forget-record:` work contains only local cleanup metadata and is removed after the Markdown and search projections are clean.

### 3.4 Durable Markdown

Existing typed topic files and `MEMORY.md` behaviour stay.

**Topic files.** Add frontmatter keys `lineage_id`, `record_format: 2`, `partition_key`, `valid_from`, `valid_until`, `superseded_by` and `deleted_at`. Export typed version fields not already in frontmatter under `record_fields`. History is represented by version-specific topic files; new files use filenames containing the full, safely encoded version ID. Existing files keep their names.

`pinned` in frontmatter is written from the lineage. A pin change rewrites that key in the head's file in place and creates no file.

**Graph manifest.** One manifest per durable root at `.metiq-graph.md`, with `graph_format: 1` and the lineage, entity, mention, assignment, link revision, evidence, decision and opaque denial collections in the portable shape. No queues, credentials or replication diagnostics go into files. The manifest is kept out of automatic prompt input and out of the entrypoint.

**Export rules.**

- Export only the durable closure allowed in that root: every referenced record and piece of evidence must be exported there, or the assertion is omitted and the omission reported locally.
- Never copy a private endpoint to a less restricted root.
- Preserve unknown keys by editing YAML mapping nodes. Replace only owned keys, reject duplicate mapping keys, and never reindent unknown values or interpret them as trusted provenance.
- The store commit comes first; file projection follows. Reuse `writeFileAtomic`, root serialization, session-source write guards and the entrypoint preflight.
- Write topic files first and the manifest last.
- On an interrupted export the store remains authoritative and durable work retries.

**Import rules.**

- Import only manifest entries whose referenced versions are all present and matching.
- Import order: denials first, then records and dependencies, then assertions, in one authority mutation per manifest.
- Missing dependencies stay invisible and are retried on explicit ingestion or a root change. No removal is inferred from a missing file.
- Import never overwrites an immutable version and never clears retirement. A changed file for the current version creates a new version only with an explicit expected-head selector; otherwise it is reported as a conflict.
- Existing format-1 files may seed new memories but cannot overwrite a known revision.
- A file cannot grant partition, origin, approval or sync eligibility beyond its trusted root binding.

### 3.5 Shared access, gateway, events, tools and CLI

#### Access gate

Build `MemoryAccess` from authenticated runtime context at the gateway or agent boundary. Centralize in `internal/memory/graph_access.go`:

- active lifecycle: `ValidFrom ≤ now < ValidUntil`, not deleted, not retired, current head;
- partition checks;
- evidence visibility.

History is an explicit mode. It may include superseded or expired content the caller could otherwise read, never erased content. `audit` does not bypass ownership or session access.

**Gateway callers.**

- Content requires authenticated operator read (or an implying scope) **and** the existing admin-or-sole-resident rule.
- Resolve `agentId` as `handleMemoryProvider` does today, and enforce selected-agent agreement even for admins.
- Use `RecordAgent` plus trusted session attribution; a conflict denies.
- Non-admin reads of session-derived content go through `WithSessionWriteAccess`; if session authorization is unavailable, deny. The existing admin session override stays.
- Every operator mutation requires admin, including review and entity reassignment.

**Agent callers.**

- Reads require runtime scope: the same owner for `user`, the workspace for `project`, the exact session for `local` and `session`, the exact agent for `agent`, listed membership in `Extra["memory"]["teams"]` for `team`.
- Enforce applicable agent and session attribution in addition to the partition match.
- An agent cannot supply trusted session, source, path, actor, taint or approval values through tool arguments.
- Agent assertions are explicit links, but an agent has no authority to approve model or curation proposals.

**Projection of nodes and edges.**

- Projection follows admission, never the reverse.
- An entity requires visible current support.
- An edge requires both endpoints visible and all the evidence needed to disclose its assertion. Omit an unauthorized, evidence-dependent edge; do not leak its ID or a count of omissions.
- Do not expose raw partition keys, private source paths or rejected candidate IDs in debug output.
- Prompt injection additionally requires `IsMemoryInjectionEligible` semantics for every seed, intermediate and result, and an active, untainted link. Trust classification is not authorization.

**Consistency.**

- Read a consistent authority view, perform external access checks without holding write locks, and recheck applicable access when delivering the response.
- Mutations use existing session admission outside the store lock and recheck lifecycle and compare-and-set inside it. Do not hold memory locks while calling session coordination.
- For expiry that happens without a store write, reads enforce wall-clock access. A client that displays a validity boundary re-reads at the next visible boundary.

#### Gateway v4 methods

- `memory.get` keeps its `MemoryReference` shape, text revision hash and line ranges.
- `memory.search` is routed through the shared gate and keeps the `MemorySearchResponse.Results` shape, built from admitted records. It gains an optional `agentId`, required on multi-agent configurations under the same rule as `memory.get`. **This deliberately stops search results that were previously returned without authorization.**
- New request objects are closed, reject `null` for supplied fields, and use camelCase.

| Method (scope) | Request | Reply |
|---|---|---|
| `memory.list` (read) | `{agentId?, scopes?, types?, tags?, order?, limit?, cursor?}` | `{records, nextCursor, truncated?}`. One summary per visible lineage (its current head), ordered by lineage ID ascending, or newest first when `order` is `recent`. |
| `memory.put` (admin) | `{agentId?, id?, text, type?, scope?, subject?, tags?, confidence?, pinned?, durable?}` | `{record, previousId?}`. Without `id` it creates; with `id`, that ID is the expected current version. On edit, omitted optional fields inherit. On create the defaults are type `fact`, scope `agent`, confidence `0.75`, flags false. `pinned` sets the lineage attribute; a request that changes only `pinned` creates no version and returns no `previousId`. The server supplies manual operator provenance. Creating in a project or session scope requires a trusted binding and is rejected without one. |
| `memory.graph.get` (read) | `{agentId?, root?, history?, depth?, scopes?, types?, tags?, linkTypes?, includeProposed?, limit?, cursor?}` | `{nodes, edges, nextCursor, truncated}`. `root` is `{kind, id}` where `kind` is `record`, `lineage` or `entity`. `history: true` requires a record or lineage root, returns version and supersession entries only, and disallows graph filters, depth and the proposal view. The proposal view is admin-only. |
| `memory.graph.link.evidence` (read) | `{agentId?, linkId, includeProposed?, limit?, cursor?}` | `{items, nextCursor?}`. Enumerates a stored link's admitted evidence in `(version_id, role)` order under the same gate and connection-local, frame-bounded paging rules; `includeProposed` is admin-only. |
| `memory.link.put` (admin) | Create: `{agentId?, sourceId, targetId, type, confidence?, validFrom?, validUntil?}`. Revise: `{agentId?, id, expectedRevision, confidence?, validFrom?, validUntil?, review?}` | `{edge}`. On create, source and target are lineage IDs. `review` is `active` or `rejected` and applies only to a proposal. Omitted revision fields inherit. |
| `memory.link.remove` (admin) | `{agentId?, id, expectedRevision}` | `{id, revision, removed: true}`. |
| `memory.entity.resolve` (admin) | `{agentId?, operation, assignments?, targetEntityId?, decisionId?}` | `{decisionId, changed, entityId?}`. `operation` is `merge`, `split` or `undo`. Assignments are `{mentionId, expectedRevision}`. Merge requires a target; split derives kind and partition from the assignments; undo takes only a decision ID. |

**Shapes.**

- `RecordSummary`: `id`, `lineageId`, `type`, `scope`, `subject`, `summary`, `tags`, `updatedAt`, `reference`. It is used in lists and graph nodes.
- `RecordDetail` extends the summary with what an editor must show and deliberately keep: `confidence`, `pinned` (from the lineage), `durable`, `validFrom`, `validUntil`, `origin` (class only), `sourceKind`, `tainted`. `memory.put` returns it, and `memory.graph.get` returns it for the root node and for history nodes. Private paths and session IDs are never included.
- The replication methods (`memory.sync.*`) and the `memory.sync.pairing` event are specified in §3.7 and follow the same rules as the methods above.
- Graph nodes are discriminated: `lineage` with a summary; `record` with a summary (history only); `entity` with `id`, `entityType`, `label`.
- Edges contain `id`, `revision`, typed `source` and `target`, `type`, `state`, `confidence`, optional validity bounds, and authorized provenance (`kind`, producer or actor identifier, evidence version IDs, optional model identifier).
- History record nodes carry a `history: true` selector. `memory.get` gains an optional `history: true` (same exact version reference and line ranges, under history admission) so the desktop can show a version's text. Without it, `memory.get` stays current-only: a reference to a superseded version returns `status: "not_found"`, as it does today. A client that holds an old reference finds the current head through `memory.graph.get` with a `lineage` root.

**Paging.**

- `limit` defaults to 50, range 1 to 200.
- Cursors are opaque, expire, and are bound to the connection generation, the caller and the normalized selectors. Cache up to four cursor snapshots per connection for 60 seconds, each bounded to 2,000 visible graph entries.
- `memory.list` orders by lineage ID with an after-lineage cursor, resolves each head at read time, and never materializes the full list. A lineage keeps its position when it is edited, so paging neither skips nor repeats a memory. (Ordering by version ID would do both, because every edit gives the head a new ID.)
- `order: "recent"` gives the desktop a newest-first view. "Newest" changes as memories are edited, so it cannot be paged with a stable cursor; it is served from a snapshot under the same rules as graph reads: up to 2,000 visible lineages ordered by head update time then lineage ID, bound to the connection and the selectors, held for 60 seconds, and invalidated by a mutation, after which the client reads again. The reply's `truncated` flag is set when more than 2,000 lineages matched.
- `memory.graph.get` traverses allowed neighbours breadth-first, sorted by link type then edge ID. Depth defaults to 1, maximum 3.
- Filter lineage candidates by scope, type and tag. An entity must have supporting admitted mentions.
- With no root, return only matching nodes and the edges induced by them.
- Never traverse a hidden or filtered node as a bridge.
- Caps per traversal: 32 admitted neighbours per frontier node, 1,000 nodes, 1,000 edges, 20,000 examined candidates. If the scan cannot finish within the examined-candidate cap, return a generic resource-limit error rather than a misleadingly complete result.
- `truncated` reports visible traversal caps. It says nothing about hidden objects.
- A missing root and an invisible root return the same empty page.
- A page is a stream of stable node entries followed by edge entries. Every paged edge includes stubs for its two admitted endpoints; clients dedupe nodes by `(kind, id)`.
- Each page revalidates access. A cursor is rejected as stale on visibility loss or selector mismatch. `nextCursor` is omitted at the end, as in the existing list methods.
- A current mutation never silently splices into a snapshot: the snapshot is invalidated and the client starts a fresh read.
- An encoded response stays under the runtime's configured `MaxPayloadSize` (1 MiB by default): stop before exceeding it and leave the omitted entry for the next page. Summary and label fields are bounded so that a single entry always fits.

**Errors.** The gateway has no `NOT_FOUND`, `FORBIDDEN` or `CONFLICT` code today, and handler errors are mapped by message substring (§1). Handlers therefore return **typed errors**, and `mapGatewayWSError` gains explicit cases for them ahead of its substring matching. A message containing "forbidden" must never be left to the substring rules, which would turn it into `NOT_LINKED`.

| Condition | `code` | `details` |
|---|---|---|
| Malformed input | `INVALID_REQUEST` | none |
| Missing scope for the method (when scopes are enforced) | `INVALID_REQUEST` | `code: METHOD_SCOPE_REQUIRED` (existing) |
| Caller lacks admin, or private-memory admission, for a mutation | `INVALID_REQUEST` | `code: MEMORY_FORBIDDEN` |
| Mutation target missing or invisible | `INVALID_REQUEST` | `code: MEMORY_NOT_FOUND` |
| Stale expected head or revision | `INVALID_REQUEST` | The existing `PreconditionConflictError` shape: `resource` (`memory.record`, `memory.link` or `memory.assignment`), `expected_event`, `current_event` |
| Stale or mismatched cursor | `INVALID_REQUEST` | `code: MEMORY_CURSOR_STALE` |
| Traversal examined-candidate cap hit | `INVALID_REQUEST` | `code: MEMORY_RESOURCE_LIMIT` |
| Authority unavailable or migrating | `UNAVAILABLE` | none |

Reads keep today's convention: a missing or invisible target is a successful reply (`status: "not_found"` for `memory.get`, an empty page for lists and graphs), not an error.

**The admin check is in the handler.** The runtime's scope check runs only when scopes are enforced for the principal, so every mutating handler also checks for admin itself.

**Registration.** Each new mutating method declares a replay policy. None is added to `controlPlaneWriteMethods`: three writes a minute would stall a graph editor, and compare-and-set already makes a repeated write safe.

**Advertisement.** Graph methods and `memory.changed` are advertised in `hello-ok` only when the authority is initialized. The method and event lists are built at startup, following the `WithMeetingTranscriptMethods` precedent, so the decision is made once per daemon run.

#### Invalidation event

- Advertise `memory.changed` with a payload of exactly `{}`.
- Admit authenticated operator subscribers that have read scope and private-memory admission.
- Filter at delivery using the commit receipt's before and after visibility, so that hides and removals also invalidate prior readers.
- Changes to who may read also invalidate, although they produce no memory commit: a session sharing change from the session coordinator and a user-profile change (which can end sole-resident status) each trigger a re-evaluation of the affected connections and one `memory.changed` to those whose admission changed.
- Never broadcast inaccessible commit activity to every read-scoped connection.
- Coalesce pending invalidations per connection. Store mutation goroutines do not write to sockets.
- When access revocation removes all eligibility, invalidate the previously admitted connections once and then end their memory subscription, without exposing later changes.
- On reconnect a client installs subscriptions before reading. Graph and list cursors are connection-local.
- A duplicate event only asks for another refresh. Overflow follows the existing v4 generation invalidation. An uncertain write is reconciled by reading, not by replaying.

#### Agent tools and CLI

- Add `memory_graph`, `memory_link_put` and `memory_link_remove` to `internal/agent/toolbuiltin/memory_unified.go` and to the existing profile and policy registration. They use the same model with snake_case arguments. `memory_graph` returns one bounded response with `truncated` and omitted counts and never a cursor (fifth-round decision). The link tools create, edit and remove only the agent's own explicit assertions.
- `memory_write`, `memory_update`, `memory_forget`, `memory_get`, query and explain, reflection and apply, and pin and pinned use the canonical writes and reads with a trusted actor. Compatibility aliases stay.
- Add `graph` to the query and explain modes.
- Gate reflection candidate listing and apply by visible evidence and targets.
- `memory_stats` and `memory_health`, when available to agents, must not expose other partitions through samples or aggregate counts.
- Extend `metiq memory` with `graph`, `link put`, `link remove`, `entity resolve` and `history`, and extend the existing `sync` command with `status`, `retry`, `connect`, `disconnect`, `pair` and `devices` (§3.7).
- In remote mode the CLI uses the gateway contracts for content and mutations, not privileged direct reads.
- Standalone local commands keep their role as trusted local operator tools. A mutating command acquires the authority lock (§3.3) and refuses to run while a daemon holds it.
- `sync retry` clears failure backoff and reconciles again. It never re-enables an ineligible object and never sends plaintext v1. The existing `--force-republish` flag keeps its meaning for legacy outbox rows.

### 3.6 Producers and graph recall

#### Deterministic producers

- On a committed record replacement, store the exact supersession edge in the same transaction.
- Reflection: resolve sources to version evidence. A merge uses the **union** of prior and new source IDs and creates a successor. Commit the candidate status, the record and head, and the links atomically. Markdown is written after commit.
- Promotion: in `promoteSummarizedGroup`, use the already selected source IDs and the existing transaction to add `derived_from` edges. Propagate the most restrictive partition and taint, or skip a consolidation that would cross partitions.
- An individual topic relabel is a revision, not a rewrite of text history.
- Compaction writes structural links through the transaction helper.
- SQL-only dreaming remains a SQLite feature. The portable store consumes the same deterministic graph mutations and legacy evidence; it gets no new dream scheduler.

#### Model enrichment worker

A daemon-owned worker consumes durable work after commit.

| Control | Value |
|---|---|
| Enable switch | `Extra["memory"]["graph_model_enabled"]`, default `true`. It has an effect only when a provider is configured; set it to `false` to keep record text in the process. |
| Rate | `graph_model_calls_per_hour`, default 24, range 1 to 120, per daemon |
| Provider | Must be explicitly configured before any record leaves the process |
| Concurrency | One model call at a time |
| Calls per record version | At most two: one extraction call, then at most one batched disambiguation call |
| Extraction output | Up to 12 mentions and 8 link proposals |
| Disambiguation input | Up to eight offered entities per mention |
| Per-call limits | 10 s deadline; at most 8,192 input and 1,024 output tokens |
| Text sent | At most 4 KiB per version, plus authorized candidate snippets from the same partition; no tools, no memory injection |

- Reuse the structured response-format adapter pattern in `provider_model_extractor.go`. Do not reuse the global synchronous turn-extraction switch (`METIQ_MEMORY_MODEL_EXTRACTION`); existing turn extraction stays separate.
- Admit only content that is current, from a trusted interactive origin, untainted and not recalled. `local` and `session` content never goes to provider enrichment.
- Validate strict shapes, spans, cited evidence and allowed predicates against the offered input. Unknown IDs and model-written authority labels have no effect.
- On success, recheck current versions and eligibility, then commit mentions, assignments and `proposed` link revisions.
- One retry after backoff for a transient failure. An invalid response is terminal for that version until an explicit retry.
- When the rate is saturated, durable work stays pending. Turn writes never block on enrichment.
- Backlog: at the default rate the worker covers at most 12 versions an hour, so enabling it on an existing store takes a long time to catch up. Work is keyed by lineage, so the queue holds at most one row per eligible lineage and a newer head replaces the pending row. The worker takes the most recently updated heads first, and drops a row at dequeue if its version is no longer the head.
- On shutdown, cancel outstanding calls, join the worker before closing the authority, and leave unfinished jobs retryable.

#### Curation contradictions

- Use the existing `DetectContradictions` heuristic; do not write a second detector. It is a method over `CurationManager`'s in-memory topics today, so extract the pair test into a pure function over claim views and call it from both places. Its severity is the constant `0.5`, so every curation link has confidence `0.5` until the detector grades its results.
- Adapt authoritative records to scoped claim views. Select at most 100 current same-subject versions per partition per work item. Map claims back only through their actual `SourceIDs`.
- For a multi-source claim, choose the first live ID in stable sorted order on each side. Skip same-record and unresolved pairs.
- Write at most 20 proposed `contradicts` links per run, each with a deterministic key from the claim pair and evidence.
- Existing review artifacts can be imported through the same adapter on explicit maintenance. Never infer links from prose, and never duplicate the graph's review state in JSON review files.
- Curation is event-driven on changes to an affected subject. It is not a polling sweep.
- Write limitations and dropped-proposal counts to admin diagnostics.

#### Graph recall

Add `mode: "graph"` to `MemoryQuery` and to explain, and a startup option `Extra["memory"]["graph_prompt_recall"]`, default `true`. Explicit graph mode is available whether or not model enrichment is on. Automatic prompt recall adds a graph lane unless the option is set to `false`. Reuse the lexical and vector candidate providers and `rankMemoryRecords`. Explicit queries can set `graph_depth: 2`; the prompt lane remains at one hop. Graph mode requires a trusted access binding. A mention's evidence and the current assignment must be visible; an exact alias match from a hidden record is not a seed.

1. **Seed.** Within the existing recall deadline (the graph lane is capped at 1.5 s, including embeddings), seed up to 16 lexical versions, 16 vector versions and eight exact normalized entity or alias phrase matches. An entity seed requires visible support; inspect at most 16 current mentions per seeded entity. Hydrate and gate before enqueueing.
2. **Expand.** Bidirectional; one hop by default, two hops optionally in explicit mode. Per node inspect at most 16 admitted transitions. Cap the total at 128 visited nodes and 256 examined admissible transitions. Keep visited IDs with their best path score, and enqueue a better path only at the same or a shorter depth. Traverse active `mentions`, `related_to`, `supports`, `refines`, `part_of`, `caused_by` and `derived_from`. Do not traverse supersession, contradictions, proposals, stale evidence or hidden nodes. A `mentions` step counts as one transition. Apply caller filters and injection rules before expansion, not only at output.
3. **Rerank.** Rank unique current lineages. `base` is the existing weighted score from `rankMemoryRecords`; a lineage reached only by expansion has no lexical rank, so its lexical component is 0 and the other components (salience, recency, confidence, pin, durability, type, scope) apply as usual. `seedStrength` is the maximum of the normalized lexical score (min-max over this query's lexical seeds; a single seed scores 1), the vector similarity clamped to `[0,1]`, or 1 for an exact entity seed. `pathScore = seedStrength × product(edge confidence) × 0.6^hops`, taking the best eligible path; a direct record seed has zero hops. Final score is `0.75 × base + 0.25 × pathScore`, ties by lineage ID. Apply the existing result and token caps, MMR if configured, and the 8% prompt budget. Explain output shows the visible seed category, hop count, score components and truncation, and never the identity of a rejected neighbour.
4. **Degrade.** On deadline, a configured vector provider failing or missing the graph deadline (`embeddings_unavailable`), or no graph seeds, return lexical results with an explicit degraded reason in explain. When vector retrieval is not configured, expand from lexical and entity seeds normally and report `vector_status: not_configured`. Equal-scoring lexical seeds share strength 1. Reserve a small portion of the same deadline to re-admit cached lexical results on failure; never start another search or return a result whose access cannot be rechecked in that time. If the caller cancelled (as opposed to the graph sub-budget expiring), return cancellation.

Traversal uses bounded adjacency reads, not a backend-specific recursive query, so SQLite and JSON share semantics. SQLite uses an indexed lookup per frontier. Application work is proportional to the examined candidates plus bounded reranking, not to total graph size.

**Evaluation.** Extend the existing recall evals with: entity resolution precision and abstention, multi-hop recall@5 and @10, the count of unreviewed-edge injections, hidden-path leakage, and p95 latency by hub degree. Required fixture outcomes:

- graph mode finds the authored two-hop answer that lexical mode cannot;
- zero injections through unauthorized or proposed edges;
- the ordinary-mode baseline is unchanged;
- the graph lane respects the deadline and token caps.

Report JSON and SQLite latency separately. SQLite benchmark fixtures include a skewed hub with 10,000 edges.

### 3.7 Nostr replication

This section was redesigned after a Nostr protocol audit (`docs/reviews/metiq-memory-graph-nostr-protocol-audit-2026-12-24.md`) and four decisions that followed it. It speaks an existing memory convention, Buzz's NIP-AE "Agent Engrams", for the current head of each memory, and adds a metiq companion log for what NIP-AE leaves to companion specifications: versions, entities, typed links and revocations. A second device is added by connecting it to the agent's signer over NIP-46 or, where the key is local, by an encrypted key copy through Buzz's NIP-AB ceremony. Sets are reconciled with NIP-77, not with timestamp cursors.

#### Scope and roles

- This plan replicates **one owner's memory across the devices that act as the same agent**. Sharing memory with other people is deferred to a later phase with its own design (see "Scope classification" in §4).
- A **memory space** is one (agent, owner) pair, as in NIP-AE. The agent is the public key of the device's key holder (see "Keys"); by default that is the daemon's own signer identity. The owner is the pubkey that owns the partition, which is the resident's profile ID.
- Partitions that replicate: `user`, `agent` and `project` partitions owned by that owner. `local`, `session` and `team` partitions never replicate.
- Replication is opt-in through `Extra["memory"]["graph_sync"]` (`enabled`, default `false`, and an optional `relays` override). Pairing a device turns it on for both devices.

#### Keys

The agent signs every event. Content is encrypted with NIP-44 v2 under the conversation key between agent and owner, called `K_c` here, so the owner can read their agent's memory from any NIP-AE client and can never write it. NIP-AE also derives every record address from `K_c`, and requires a reader to check that derivation.

**The harness is never a signer.** The daemon and the clients act as NIP-46 clients only. Sync code calls one *key holder* interface that can sign, encrypt to the owner, decrypt from the owner and derive an address, with two implementations:

| Key holder | Where the agent key lives | Notes |
|---|---|---|
| Local | In this daemon, as a local key | Everything is computed in the process. No signer is involved. |
| Remote, over NIP-46 | In a signer the user runs, reached through a `bunker://` or `nostrconnect://` connection | The managed key option. The device holds no key and no `K_c`. |

By default the key holder is the daemon's own signer, whichever kind it is. `graph_sync.key_holder` can name a different one for memory alone (see "Adding a device").

**One method beyond standard NIP-46.** Standard NIP-46 offers `sign_event`, `nip44_encrypt` and `nip44_decrypt`. It cannot hand over `K_c` or compute a keyed hash with it, so it cannot produce a NIP-AE address. One method is added, specified in the `cascadia-nips` profile (row MG6.0) and to be proposed as an amendment to NIP-46. It is implemented in the signer, not in this repository; this repository implements only the client call.

| Method | Parameters | Result |
|---|---|---|
| `nip44_derive` | peer pubkey, label, item | `lower_hex(HMAC-SHA256(K_c, utf8(label) || 0x00 || utf8(item)))` |

- With the label `agent-memory/v1/d-tag` and a slug as the item, the result is NIP-AE's address. No other label is used.
- The permission is `nip44_derive:<label>`, in NIP-46's `method:parameter` form, so a session can be limited to this one use.
- A memory connection asks the signer for `sign_event` on kinds 30174, 78, 5 and 22242 (relay AUTH), `nip44_encrypt`, `nip44_decrypt`, and `nip44_derive` for that label. Granting, limiting and revoking a session is the signer's job.
- Encryption and decryption use the standard methods, one item per request. A derived address is stored with its object mapping and a decrypted body is applied to the local store, so the signer is asked once per new address and once per event.

What a device can do, by its key holder:

| Key holder | Receives and applies | Publishes | Checks addresses |
|---|---|---|---|
| Local key | Yes | Yes | Yes |
| Signer with `nip44_derive` | Yes, while the signer is reachable | Yes, while the signer is reachable | Yes |
| Signer without `nip44_derive` | Yes, while the signer is reachable | No | No |

- A device whose signer lacks the method is a read-only replica. It learns this from the signer's error on the first derivation. It stores received heads as `unverified` and applies none until it can check their addresses (NIP-AE head-selection rule 4); they apply once the method answers. Its own changes commit locally and wait as durable `signer` work, and they publish if the signer later answers the method. Health names the missing method and counts what is waiting. It publishes nothing at all, so that no other device waits on a dependency that cannot arrive.
- **While a remote key holder is unreachable:** memory already in the local store reads and recalls as usual; a local change commits at once and its key operations wait as durable work; a received event is verified, stored `sealed` and applied when the signer answers. An unanswered request does not fail the work. It is sent again when the signer connection is re-established, with exponential backoff between attempts.
- Memory connections authenticate to relays through the key holder, on a **dedicated relay pool**. The daemon's shared pool has one AUTH handler and may be signed in as a different identity.

#### Events

| Event | Kind | Cleartext tags | Content |
|---|---|---|---|
| Head engram | 30174, addressable (NIP-AE) | exactly one `d` (blinded slug), exactly one `p` (owner), `alt`, `-` | NIP-44 v2 JSON body |
| Graph log entry | 78, regular (NIP-78) | `d` (the registered group value), `p` (owner), `type`, `schema`, `-` | NIP-44 v2 operation envelope |
| Deletion request | 5 (NIP-09) | `e` for each revoked log event, `k` | empty |
| Relay list | 10002 (NIP-65) | the agent's existing relay list | — |

Kind and tag constants come from `cascadia-go`, never from literals. The companion log and a crosswalk entry for 30174 are written up in `cascadia-nips` first (row MG6.0); that profile fixes the `type` and `schema` values and the application identifier used in pairing.

**Head engrams.** One per replicated lineage.

- Slug: `mem/metiq/<lineage object UUID>`. The `d` tag is NIP-AE's derivation, `lower_hex(HMAC-SHA256(K_c, utf8("agent-memory/v1/d-tag") || 0x00 || utf8(slug)))`. No plaintext form of the slug appears in tags.
- Body: `{"slug": …, "value": <the head version's text>, "metiq": {…}}`. NIP-AE readers must ignore unknown body fields, so a Buzz tool sees an ordinary memory and metiq reads the extension.
- The `metiq` extension holds `v: 1`, the lineage and version object UUIDs, `type`, `scope`, `subject`, `summary`, `tags`, `confidence`, validity bounds, origin class and the partition binding.
- A forgotten or revoked lineage is a tombstone: the same slug with `"value": null`.
- Head selection is NIP-AE's rule: among valid events for the address, the greatest `created_at`, ties broken by the lowest event ID. Relays keep the same event, so a fresh device and an old one agree. When writing a head or tombstone, `created_at` is the later of now and one second after the head it replaces.
- A body is not replicated, and the record is reported, when it exceeds the NIP-44 plaintext limit of 65,535 bytes, or when a `nip44_decrypt` response carrying it would exceed that limit. The second bound is the tighter one, and it applies on every device so that a memory written on one can be read on all.
- metiq writes under `mem/metiq/`, plus the `core` record, which it authors from the agent's configured profile (fifth round). It never writes or alters any other slug.

**Graph log entries.** Immutable history and everything NIP-AE does not model.

- Operation kinds (closed set): `version`, `lineage` (pin state and retirement), `entity`, `mention`, `assignment`, `link`, `entity_decision`, `revoke`.
- Envelope: `v: 1`, operation UUID, operation kind, object UUID, optional predecessor operation UUIDs, the operation's creation time, and a typed body. References to versions, mentions, links and lineages are object UUIDs. Evidence refers to exact version objects.
- The group `d` value is a fixed string registered with the profile. It is not derived: the `type` and `schema` tags already say in the clear what these events are, so hiding the group would hide nothing, and a fixed value lets a device read the log without any key operation. The `p` tag separates one owner's log from another's.
- Each operation is signed once, as a regular event, and never re-signed or re-dated. Its event ID is stable for the life of the memory space.
- Where two revisions of one object compete, the winner is the one whose event has the greatest `created_at`, ties broken by the lowest event ID: the same rule as heads. There is no separate logical counter.
- Strip local paths, session IDs, private metadata and operator identity details from every body.

**Validation on receipt.** Verify the event ID and signature; require the agent as author and the owner in `p`; check tags against the profile; decrypt; validate the body's UUIDs, limits and enums. Reject events more than 10 minutes in the future. Do not age out valid history or revocations. A device that can derive also checks that a head's `d` tag re-derives from the slug in its body, as NIP-AE requires, and discards the event otherwise. A device that cannot derive cannot establish NIP-AE validity, so it stores the head as `unverified`, does not apply it, and verifies and applies it once derivation is available.

**Legacy.** The v1 plaintext builders and replay in `nostr_sync.go` remain for migration and tests only. Production never subscribes to or publishes v1.

#### Relays

- Memory relays are the agent's NIP-65 write relays, as NIP-AE specifies. `graph_sync.relays` is the agreed fallback set when the agent publishes none, and an override when the operator wants memory on fewer relays. With neither, sync stays off. There are no built-in defaults.
- Prefer `wss`. A `ws://` URL is accepted only for a loopback address (local relays and test fixtures).
- Read each relay's NIP-11 document through the existing cache (`internal/nostr/runtime/relay_info.go`). A memory relay must support NIP-42 and NIP-70. NIP-77 is preferred and its absence is reported. Size and count limits are respected: an event over a relay's limit is not sent there and is reported.
- Health reports a device whose memory relays share no relay with the agent's published list, because such a device would silently never converge.

#### Sync with one relay

1. **Authenticate first.** Complete NIP-42 AUTH with a positive OK before any REQ, EVENT or NEG-OPEN. NIP-78 relays serve these kinds only to their authenticated author; an EOSE on an unauthenticated connection means nothing. Never fall back to an unauthenticated read.
2. **Open the live subscription.** One REQ with two filters, `{kinds:[30174], authors:[agent], #p:[owner]}` and `{kinds:[78], authors:[agent], #d:[group], #p:[owner]}`, and `limit: 0`. It stays open until shutdown. Opening it first means nothing is missed while history is reconciled.
3. **Reconcile history.**
   - With NIP-77: run negentropy over each filter against the events held locally. Fetch the IDs only the relay has, by `ids`, to EOSE. Publish the IDs only this device has, after rechecking eligibility. If the relay answers `NEG-ERR` with a record limit, split the range by time and continue.
   - Without NIP-77: read the full filtered set to EOSE, paging backward with an inclusive `until` equal to the oldest `created_at` received, deduplicating by event ID, until a page is shorter than the relay's advertised limit or brings no new IDs (fifth round; a full one-second page with no new IDs marks the relay `incomplete`). Then publish what the relay did not return.
4. **Run step 3 again after every reconnect**, and whenever a local store event says previously blocked operations can now be applied. No `since` cursor and no skew bound are used anywhere: `since` applies to the signed `created_at`, so a cursor cannot see an event that arrives late.
5. **Dedupe by event ID** before decrypting. Verify the event ID and signature before storing an event as `sealed`. IDs already recorded as invalid are not fetched again.
6. **Shutdown.** Cancel subscriptions, send CLOSE where possible, join the workers, then close the pool and the store.

Reconnection uses exponential backoff. One relay's EOSE or completed reconciliation says nothing about another relay.

#### Publishing

- A committed local mutation produces its events in the same store transaction as the mutation. With a remote key holder, the operation waits as durable `signer` work until the signer has derived, encrypted and signed it.
- Each new event is published at once to every connected memory relay. What a relay still lacks later is found by reconciliation, so there is no per-relay delivery queue. The store keeps, per event and relay, only the last OK outcome and the next attempt time of a failure.
- A single timer armed for the next due retry implements backoff. It is not a polling loop.

| Relay answer | Meaning here |
|---|---|
| `OK true`, including `duplicate:` | Acknowledged for that relay. |
| `OK false` with `rate-limited:` or `error:` | Retry with backoff. |
| `OK false` or `CLOSED` with `auth-required:` | Authenticate, then retry once. |
| `OK false` or `CLOSED` with `blocked:`, `restricted:`, `invalid:` or `pow:` | Permanent for that relay; reported; the relay is marked degraded. |
| `CLOSED` with any other reason, or a disconnect | Reconnect with backoff and reconcile. |

#### Eligibility and identity mapping

- A record must be durable, pinned or operator-approved in trusted state; of trusted interactive owner or agent origin; untainted; not recalled; not forgotten; and not an episode or transient summary.
- Pin is read from the lineage. Unpinning a memory that was eligible only because it was pinned revokes it on the other devices; pinning it again shares it under a new object UUID.
- Evaluate eligibility on every publish and again on receipt. Historical eligible versions may be sent for a lineage even when no longer current.
- Entities, aliases, mentions, links and decisions require eligible endpoint records and eligible evidence. Send only allowed aliases and assignments, and only links that are active after review, explicit, or structural. Pending proposals stay local.
- Before the first publish, persist a mapping from each local object to a random object UUID. On receipt, invert it; previously unknown objects get deterministic local IDs derived from the memory space, type and UUID.
- A local echo resolves through the existing mapping, so the sender never gets a duplicate record. Local IDs never appear in a body.
- Received records are bound to the local partition that the body's binding names for this owner, never to an access list supplied by the sender.

#### Apply and converge

- Pipeline: validate → decrypt → type and eligibility check → dedupe by event ID and operation UUID → atomically store the event and operation, map IDs and apply.
- Applying a remote operation never causes a publish.
- An operation with a missing dependency is staged invisibly, indexed by the missing object; the dependency's arrival drives the retry. Revocations never wait.
- Staged operations are bounded at 10,000 per memory space. At the bound the device stops applying new operations and reports the space as incomplete. Events it declined are not recorded as held, so the next reconciliation offers them again; nothing is lost and no checkpoint is needed.
- The current version of a lineage is the one named by its surviving head engram. `version` log entries carry history. A version no engram points to is history.
- Revoking or tombstoning the head makes the lineage unavailable, as §3.1 requires. No sibling takes its place by default; only a new head does.
- An entity decision carries its whole assignment batch in one operation and applies atomically. Competing decisions are resolved per mention by the ordering rule above; the loser is kept for review. Entities are never merged automatically by name, and because assignments are direct, overlapping merges cannot form redirect cycles.
- A terminal link removal suppresses automatic re-creation.

#### Revocation and deletion

- The encrypted `revoke` operation is the authority for replicas. It permanently denies the named object UUIDs, discards staged content for them, and wins regardless of arrival order.
- A forgotten lineage also gets a tombstone engram, so NIP-AE readers stop showing it.
- For every revoked log event the agent also publishes a NIP-09 deletion request, asking relays to drop the ciphertext. Relay acceptance is recorded and is not treated as proof of erasure.
- NIP-62 is not used. It asks a relay to drop everything from a key, and the agent's key is also its chat identity.
- A published object that loses eligibility is revoked, not silently omitted. Sharing it again uses a new object UUID and therefore a new address.
- `local_only` forget publishes nothing.
- NIP-70 protection (`-`) means supporting relays accept memory events only from the authenticated agent, which stops a third party re-publishing ciphertext elsewhere.
- Relays and anyone who already fetched an event may keep it. Application denial is not physical erasure.

#### Adding a device

A second device needs a key holder for the same agent, and the same owner. How it gets one depends on where the agent key lives.

| The agent key is | How a device is added | Removing the device |
|---|---|---|
| In a signer (recommended for more than one device) | Connect the device to the signer. | Revoke its session in the signer. It can no longer sign, authenticate to relays, decrypt or derive. It keeps the memory text it had already synced, and no key. |
| A local key in one daemon | Copy the key to the new device, encrypted, through the NIP-AB ceremony. Or move the key into a signer first and use the row above. | Requires rotating the agent key, which this plan does not automate. |

**Connecting to a signer.** This is NIP-46's own flow; nothing passes between the two devices.

- The operator pastes a `bunker://` URI issued by the signer, or the device shows a `nostrconnect://` URI as a QR code for the signer to scan.
- The device asks for the memory permissions listed under "Keys" and nothing else.
- If the signer answers with an `auth_url`, the client shows it for the operator to open.
- Once connected, the agent is the signer's `get_public_key`. A device that already holds a memory space for a different agent refuses the connection.
- A daemon whose own signer is already the agent's needs no separate connection. Turning `graph_sync.enabled` on is enough.
- Otherwise the connection is stored in the secret store and named by `graph_sync.key_holder`. It is used for memory only; the daemon's own identity does not change.

**Copying a local key (NIP-AB).** Offered only by a daemon that holds the agent key itself.

1. The source device creates an ephemeral keypair and a 32-byte session secret and shows `nostrpair://<pubkey>?secret=<hex>&relay=<url>&v=1` as a QR code. The QR carries no key material.
2. The new device scans it. The two exchange ephemeral kind-24134 events, each addressed to the other's ephemeral key and encrypted with NIP-44 v2.
3. Both devices show a six-digit code derived from the exchange. The operator confirms they match on both; a mismatch aborts.
4. The source sends one `custom` payload: the agent, the owner, the memory relays, and the agent key as a NIP-49 `ncryptsec` under a passphrase typed on both devices. The new device acknowledges completion.
5. The new device stores the key in its secret store as a local key holder for memory, named by `graph_sync.key_holder`.

NIP-AB fixes the session at 120 seconds and each step at 30; these bound an interactive ceremony and are part of that protocol. The source records each copy it makes, because a copy cannot be taken back.

Other points:

- The gateway's existing `device.pair.code` flow is unrelated: it grants gateway access and moves no key.
- The NIP-AE and NIP-AB codecs are self-contained packages beside the existing per-NIP packages (`internal/nostr/nipae`, `internal/nostr/nipab`), so they can be shared with other fleet projects.
- CLI: `metiq memory sync connect [--bunker <uri>]`, `sync disconnect`, `sync pair`, `sync pair --accept <uri>` and `sync devices`.

Gateway methods. They follow the §3.5 rules for new methods: closed shapes, typed errors, a replay policy, no control-plane write flag, and advertisement only when sync can run on this daemon.

| Method (scope) | Request | Reply |
|---|---|---|
| `memory.sync.status` (read) | `{}` | `{enabled, keyHolder, canDerive, signerReachable?, agent, owner, relays, held, staged, sealed, unpublished, incomplete, reason?}`. `keyHolder` is `local`, `remote` or `none`. Each relay entry has `{url, connected, authenticated, negentropy, degraded, reason?}`. Counts only; no object values. |
| `memory.sync.connect.start` (admin) | `{signerUri?, label?}` | `{connectId, uri?}`. With `signerUri`, a `bunker://` URI from the signer, the device connects with it. Without it, the reply carries a `nostrconnect://` URI for the signer to scan or paste. |
| `memory.sync.disconnect` (admin) | `{}` | `{state}`. Logs out of the signer session, or forgets a copied key, and turns sync off on this device. Local memory stays. |
| `memory.sync.pair.start` (admin) | `{label?}` | `{pairingId, uri, expiresAt}`. Run on a source device that holds a local key; refused with a reason otherwise. The client draws `uri` as a QR code. |
| `memory.sync.pair.accept` (admin) | `{uri, label?}` | `{pairingId}`. Run on the new device with the scanned or pasted URI. |
| `memory.sync.pair.confirm` (admin) | `{pairingId, matches, passphrase}` | `{state}`. Sent on each device after the operator compares the codes. `passphrase` is never logged or echoed. |
| `memory.sync.devices.list` (admin) | `{}` | `{devices}`, each `{id, label, pairedAt}`: the key copies this daemon has made. Signer sessions are listed in the signer. |

Progress reaches the client as a `memory.sync.pairing` event, delivered only to the connection that started it: `{id, kind, state, code?, authUrl?, reason?}`. `kind` is `connect` or `pair`. States are `waiting`, `authorize` (carries `authUrl`), `compare` (carries the six-digit code), `transferring`, `complete` and `failed`. The client never polls.

#### Guardrail check (`AGENTS.md`)

| Guardrail | How this design meets it |
|---|---|
| No polling; no timers in place of event handlers | Publishing is triggered by commits; applying by relay events and store events. The only timer is retry backoff. |
| No timeout-based completion | History is complete at EOSE or at the end of a negentropy session, never after a wait. The NIP-AB session limits belong to an interactive ceremony. |
| EOSE-aware backfill to realtime | The live REQ opens first and stays open; history is reconciled beside it and ends on EOSE or negentropy completion. |
| OK handled (flag and message) | The table under "Publishing" maps each reason prefix to an action. |
| CLOSED handled | Same table; a terminal reason marks the relay degraded. |
| NIP-42 AUTH | AUTH completes before the first REQ, EVENT or NEG-OPEN, on a dedicated pool signed through the key holder. |
| Scoped filters | Kinds, the agent as author, and `#p` or `#d`. |
| Dedupe and idempotency | By event ID before decrypting, and by operation UUID on apply. |
| Replaceable and addressable semantics | Addressable events only for heads, where latest-wins is the meaning; history is regular events. |
| Relay lists (NIP-65) | Memory relays are the agent's published write relays. |
| Inbound validation | Event ID, signature, author, owner tag, timestamp bound, tags and body shape. |
| No queue or RPC abstraction over Nostr | No delivery queue; what a relay lacks is learned from the relay. NIP-46 is used as specified, for key operations only. |
| NIP-11 capability check | NIP-42 and NIP-70 required, NIP-77 preferred, limits respected. |
| Cleanup and backoff | Worker cancellation, CLOSE, join; exponential backoff on reconnect. |
| Event-driven tests | Fixture relays with EVENT, EOSE, OK, CLOSED, AUTH and NEG barriers and fake clocks; no sleeps. |

### 3.8 Configuration summary

All keys are under `Extra["memory"]` and are read at startup.

| Key | Default | Effect |
|---|---|---|
| `graph_path` | `~/.metiq/memory-graph.json` | Location of the portable store on installs configured without SQLite. |
| `graph_model_enabled` | `true` | Runs the enrichment worker (mentions, entity resolution, link proposals) when a provider is configured. |
| `graph_model_calls_per_hour` | `24` (1 to 120) | Rate limit for enrichment model calls. |
| `graph_prompt_recall` | `true` | Adds the graph lane to automatic prompt recall. Explicit `mode: "graph"` works regardless. |
| `graph_sync` | `{enabled: false}` | `enabled` turns on replication for this owner's memory; connecting to a signer or receiving a key copy sets it. `relays` optionally overrides the agent's NIP-65 write relays. `key_holder` optionally names a secret that holds a NIP-46 connection or a key for the agent; absent, the daemon's own signer is used. |
| `teams` | absent | List of `{team_id, agents, operators}`. Membership for `team` scope; absent means all team access is denied. |

## 4. File-by-file impact

New paths are proposed names. Where a file is named only by a symbol it owns, confirm the owning file by following the existing call site before landing the change. Do not add a second dispatcher or copy a registry.

| File | Change |
|---|---|
| `internal/memory/record.go` | Add lineage and partition fields, exact-ID normalization, and version-copy semantics. Keep the six-method interface and the legacy DTO projection. |
| `internal/memory/graph.go` **new** | Graph types, closed enums, store interfaces, mutation invariants and shared transition validation. The foundation for both authorities. |
| `internal/memory/graph_access.go` **new**; `internal/memory/scope.go` | Trusted access shape and shared admission; reuse scope and record-agent parsing. |
| `internal/memory/sqlite_graph.go` **new** | v2 DDL, lineage backfill, indexed reads and the transactional graph executor. |
| `internal/memory/sqlite.go`; `internal/memory/sqlite_unified.go`; `internal/memory/vector_retrieval.go`; `internal/memory/session_forget.go` | Versioned open with `_pragma=` and `_txlock=immediate`, the authority lock, record column bindings and scanners, atomic update, and routing legacy ingest through canonical insert semantics. Replace same-ID content upserts. Update every `memoryRecordSelectSQL` caller, inline column list and raw `memory_records` statement together, including `diagnostics.go` and `promotion.go`. |
| `internal/memory/maintenance.go`; `internal/memory/maintenance_test.go`; `internal/memory/compaction_v2.go`; `internal/memory/sqlite_forget.go` | Version checks and counts, dry-run and rollback tests, graph-safe repairs, reverse evidence purge and deny guards. |
| `internal/memory/json_graph.go` **new** | Portable authority, process locking, atomic persistence and the one-time import; shares a contract suite with SQLite. |
| `internal/memory/backend.go`; `internal/memory/hybrid.go`; `internal/memory/hybrid_unified.go`; `internal/memory/legacy_unified.go` | Authority selection and status, typed calls routed without projection fall-through, projection repair feed, legacy interfaces preserved. |
| `internal/memory/index.go`; `internal/memory/qdrant.go` | Export legacy records for migration; join by exact IDs; persist and restore the Qdrant original ID; support retirement and rebuild. Local vector adapter changes belong in `backend.go`; no graph schema goes into `internal/memory/lancedb`. |
| `internal/memory/durable_files.go` | YAML-node preservation, format-2 topic files and manifest import and export, root guards and replay-safe projection. |
| `internal/memory/reflection.go`; `internal/memory/promotion.go`; `internal/memory/curation.go` | Source union and transactional structural writes; the scoped contradiction adapter and administrative review import. |
| `internal/memory/graph_enrichment.go` **new**; `internal/memory/model_extraction.go`; `internal/memory/provider_model_extractor.go` | Commit-driven bounded worker and types, and the structured provider adapter. Existing turn extraction stays separate. |
| `internal/memory/graph_query.go` **new**; `internal/memory/ranking.go`; `internal/memory/diagnostics.go`; `internal/memory/eval.go`; `internal/memory/eval_baseline.go` | Shared traversals, graph ranking and explanations, graph metrics and separately versioned graph baseline fields. |
| `internal/memory/nostr_sync.go`; `internal/memory/nostr_outbox.go`; `internal/memory/nostr_sync_test.go`; `internal/memory/nostr_outbox_test.go` | Operation envelope, eligibility, identity mapping and apply for the companion log and head engrams; publish outcomes; v1 isolated; legacy diary bookkeeping intact. |
| `internal/nostr/nipae/` **new**; `internal/nostr/nipab/` **new** | Self-contained NIP-AE engram codec (address derivation, body, tombstone, head selection) and NIP-AB pairing ceremony (URI, kind-24134 exchange, comparison code, payload). |
| `internal/nostr/nip77/sync.go`; `internal/nostr/runtime/relay_nip77.go`; `internal/nostr/runtime/relay_info.go` | Run reconciliation on an authenticated memory connection, split on `NEG-ERR`, and read relay capabilities and limits from the existing NIP-11 cache. |
| `internal/nostr/nip46/client.go`; `internal/nostr/nip46/types.go`; `internal/nostr/nip70/protected.go`; `internal/nostr/events/kinds.go` | The `nip44_derive` client call and its permission string; protected tag on memory events; kind and tag constants from `cascadia-go`. No production code serves NIP-46. |
| `/Users/bizarro/Documents/Projects/cascadia-nips` (sibling repository) | A NIP-CAS profile for the companion log on NIP-78 regular kind 78, a crosswalk entry for NIP-AE kind 30174, and the pairing application identifier; regenerated `cascadia-go` constants. |
| `internal/nostr/relaypool/pool.go`; `internal/nostr/relaypool/connection.go`; `internal/nostr/relaypool/wire.go`; `cmd/metiqd/memory_graph_sync.go` **new**; `cmd/metiqd/memory_sync_pairing.go` **new** | AUTH-first connections, typed per-relay subscription notifications, per-REQ EOSE, NEG frames, and the daemon-owned replication and pairing lifecycle on a dedicated pool. No second socket implementation. |
| `cmd/metiqd/main.go`; `cmd/metiqd/memory_prompt.go`; `cmd/metiqd/control_rpc_memory_provider.go`; `cmd/metiqd/control_rpc_ops.go`; `cmd/metiqd/control_rpc_memory_maintenance.go`; `cmd/metiqd/control_rpc_transport.go`; `cmd/metiqd/control_rpc_memory_graph.go` **new** | Authority and worker ownership, the recall lane, private read reuse, graph, list and link dispatch, status and authorization adapters, typed-error cases in `mapGatewayWSError`, and graph consistency in `doctor.memory.status`. Check `persistMemories` (`cmd/metiqd/main_handlers.go`), distillation, `memory_pin` and import call sites for bypasses. |
| `internal/agent/toolbuiltin/memory_unified.go`; `internal/agent/toolbuiltin/memory_pin.go`; `internal/migrate/memory_import.go`; `cmd/metiq/memory_cmd.go` | Tool definitions and adapters, canonical local import, CLI commands, graph eval and sync diagnostics. Adapt tool profile registration wherever the existing `memory_update` policy is declared. |
| `internal/gateway/methods/schema_methods.go`; `internal/gateway/methods/schema_memory_provider.go`; `internal/gateway/methods/schema_common.go`; `internal/gateway/methods/schema_memory_graph.go`; `internal/gateway/methods/schema_memory_sync.go` **new** **new**; `internal/gateway/methods/descriptors.go`; `internal/gateway/methods/method_registry.go` | Strict shapes and descriptors; the get and search additions; scopes; graph method discovery gated on an initialized authority. |
| `internal/gateway/ws/event_bus.go`; `internal/gateway/sessioncoord/sharing.go`; the existing WS subscription admission and hello feature projection | Advertise, authorize, filter and deliver `memory.changed` on the existing dispatcher; hook session sharing and user-profile changes into its re-evaluation; gate hello consistently with `SupportedMethods`. |
| `docs/protocols/schema/gateway-v4/gateway.schema.json`; `docs/protocols/schema/gateway-v4/traces/memory-graph.jsonl` **new**; `internal/gateway/protocol/contract/`; `internal/gateway/protocol/contractfixture/` | Curated schemas, decoder parity, a trace and real-daemon scenarios. Extend the Go reference client only where typed calls and traces need it. No native UI. |
| `docs/protocols/gateway-v4-client-contract.md`; `docs/plans/metiq-desktop-app-2026-12-24.md` | Document exact gateway behaviour and cursor and refresh rules; point W10.2 at the Beads contract gate. |
| `docs/concepts/memory.md`; `docs/MEMORY_SCHEMA.md`; `docs/reference/CONFIGURATION_GUIDE.md`; `docs/reference/file-paths.md`; `docs/parity/memory-feature-dispositions.md`; `docs/parity/gateway-method-parity.json` | Document authority, migration, actual capabilities, the defaults and how to turn them off, pairing and what a removed device keeps, storage and wire privacy, and parity. |
| `internal/memory/graph_store_test.go`, `internal/memory/graph_query_test.go`, `internal/memory/graph_access_test.go`, `cmd/metiqd/control_rpc_memory_graph_test.go` **new** | Backend parity, fault and race coverage, recall and evidence visibility, CLI and gateway behavioural acceptance. |

**Scope classification.**

- **Required:** all authority, privacy, contract, producer, Markdown, sync and recall work above.
- **Deferred:** sharing memory with other people (project or team spaces across owners; candidates are the registry's OCK profile, NIP-CAS-0011, and Marmot); wiki entity pages; automatic entity merges; arbitrary predicates; rotation of the agent key; a portable dream scheduler.
- **Out of scope:** graph databases; changes to the legacy `MemoryDoc` wire schema; Qdrant graph payloads; replacing the current relay stack; native UI work.

## 5. Risks and migration

- **Rollback is a restore, not a writable downgrade.** Back up SQLite in a WAL-consistent state, the portable JSON file and the durable roots before upgrade. A v1 executable cannot maintain v2 invariants; do not run it on migrated data. To roll back, restore the backup to separate paths, accounting explicitly for post-upgrade writes and retained erasure markers. Disable sync on a rolled-back daemon; restoring files does not roll back v2 relay history.
- **Legacy history defects are irreversible.** Report ambiguous chains, missing references and unbound scopes; keep the available records and old lifecycle assertions. Never synthesize the overwritten version of a record.
- **Privacy tightening changes behaviour.** Some search, tool and audit results that were returned before will disappear. `memory.search` gains an authenticated-operator check, which also cuts off control callers outside the WebSocket gateway that reach it today. `memory_update` can no longer change a record's scope. Keep response shapes, document the stricter gate, and verify sole-resident, multi-agent and session-sharing transitions with real daemon tests. Check the session coordinator's actual read and admission locking before wiring the recheck, and use its supported callback pattern rather than nesting locks.
- **Projection drift is expected and not authoritative.** Simulate an unavailable Qdrant, an interrupted Markdown export and a stale base index. No read may return a deleted record or an unauthorized endpoint from any of them. Verify full legacy Qdrant enumeration before migration; original IDs that cannot be recovered require a rebuild or an explicit migration report, not a guessed join.
- **Replication is eventual and depends on relays.** No complete memory space can be promised if relays prune events or reject protected ones. Keep the last known local state and report per-relay degradation and unresolved dependencies. Validate rejoin manually on two isolated profiles, including opposite arrival orders, a device paired in each mode, revoked and replayed objects, and shutdown during reconciliation. Document rebuilding a memory space from an authoritative backup as the recovery path.
- **Scope assumptions need validation.** Confirm which authenticated principal supplies a stable owner ID, which workspace identifier survives path aliases, and which writer paths rely on mutable IDs. Where an authoritative mapping cannot be demonstrated, quarantine rather than widen access. Inventory the direct SQL and legacy ingest callers of `writeMemoryRecordWithExecutor`, and the callers of `scanMemoryRecordRows`, before the schema changes (row MG1.1).
- **What a removed device keeps.** A device connected to a signer holds no key. Revoking its session in the signer stops it signing, authenticating, decrypting and deriving. It keeps the memory text it had already synced, in its own store. A device that received a key copy holds the agent key and can only be removed by rotating it, which this plan does not automate. Operators are told this when they add a device and in the configuration guide.
- **Draft specifications.** NIP-AE and NIP-AB are Buzz drafts; NIP-AB is proposed upstream and unmerged, and an unrelated upstream proposal also uses the name NIP-AE. The codecs are versioned and isolated in their own packages so a change to either draft touches one place.
- **Writing through a signer needs one method no signer has yet.** Standard NIP-46 cannot derive a NIP-AE address. Until a signer implements `nip44_derive`, a device whose key is in a signer is a read-only replica. The method is specified in the registry (MG6.0); implementing it in a signer is outside this plan, and the user will follow up on it. This plan builds the client side and tests it against a fixture signer.
- **Sync through a signer depends on the signer being reachable.** While it is offline, new events wait sealed and local changes wait unpublished. Health reports the counts and the reason.
- **A first sync through a signer is slow.** It costs one decrypt request per memory, over relays. Progress is reported. If this proves too slow in practice, a batch method is the remedy, and it would be a second signer change.
- **Enrichment is on by default.** When a provider is configured, the text of eligible records goes to it without a further opt-in. The configuration guide says so, and one setting turns it off.
- **A failed SQLite no longer degrades quietly.** Today the daemon continues on the JSON index when the configured backend fails to open. With the graph, typed memory reports unavailable instead; legacy search keeps working. Operators see this in `memory.status`.
- **Version churn.** Confidence and tag changes create versions. Each produces a Markdown file, projection work and possibly a sync operation, and breaks held references to the previous version. Pin does not.
- **Clocks decide ties, not delivery.** Reconciliation compares event IDs, so a wrong clock cannot hide an event. It can decide which of two competing heads wins, because the rule is greatest `created_at`. Events more than 10 minutes in the future are rejected.

## 6. Verification

- Package tests and race tests for `./internal/memory`, `./internal/nostr/relaypool`, `./internal/nostr/nip77`, `./internal/nostr/nip46`, `./internal/nostr/nipae`, `./internal/nostr/nipab`, `./internal/gateway/...`, `./cmd/metiqd` and `./cmd/metiq`.
- `go vet ./...`, `go build ./...` and `bash scripts/client-conformance.sh go`.
- The extended `metiq memory eval` against both authorities, using isolated profiles.
- Available native conformance on the same schema revision. C and Swift graph-client results and three-platform G10 UI results are recorded only after those clients exist. **A Go daemon gate does not close G10.**
- No test uses sleeps to wait for relay or store events.

Replication tests run against a fixture relay that holds each frame behind a barrier. They cover the frames the protocol audit found untested:

| Case | Expected |
|---|---|
| The relay sends an unsolicited EOSE before the initial AUTH completes | No REQ is outstanding, so the frame is ignored; the client sends its first REQ only after AUTH's positive OK and treats only that REQ's EOSE as backfill completion. |
| The relay demands re-authentication on an authenticated subscription (a new AUTH challenge or `CLOSED auth-required:`) | The client discards any EOSE from the unauthenticated window, authenticates, reissues the REQ, and treats backfill as complete only on the reissued REQ's EOSE. |
| The relay drops the connection after the live REQ | A new REQ follows, its own EOSE is observed, and reconciliation runs again. |
| A peer publishes an old backlog after this device went live | Every event arrives, whatever its `created_at`. |
| The relay answers `NEG-ERR` with a record limit | The range is split and reconciliation completes. |
| The relay does not advertise NIP-77 and truncates at its `max_limit` | Backward paging with `until` reads the whole set. |
| `OK false` with each of `rate-limited:`, `error:`, `auth-required:`, `blocked:`, `restricted:`, `invalid:` and `pow:` | The action in the §3.7 table, once each. |
| `CLOSED` with `auth-required:`, with a terminal reason, and with an unknown reason | Re-authenticate; mark degraded; reconnect and reconcile. |
| The relay rejects a protected event | The relay is reported as unusable for memory; nothing is sent unprotected. |
| Two relays deliver the same event | It is applied once. |
| The pairing codes differ | The ceremony aborts and no payload is sent. |
| A second responder answers | The source keeps the first valid offer, ignores the later one (NIP-AB), and counts it in pairing status. |
| The signer answers `nip44_derive` with an unknown-method error | The device receives and applies, publishes nothing, and health names the method. |
| The same signer later answers `nip44_derive` | The waiting changes are published. |
| A head arrives whose `d` tag does not re-derive from its slug | A device that can derive discards it; one that cannot holds every head as `unverified` and applies none until it can derive. |
| The signer stops answering during a sync | Events are held `sealed`, local changes wait as `signer` work, and both complete when it answers. |
| The signer revokes the session | Signing, relay AUTH, decryption and derivation all fail, and health says the session was refused. |
| A device that holds a space for one agent connects to a signer for another | The connection is refused and nothing is stored. |
| `memory.sync.pair.start` on a daemon whose key is in a signer | Refused with the reason. |

## 7. Phases and execution index

Tracking lives in Beads, not in this file. Each row below is one Beads issue under epic `swarmstr-pus4r`, with the row ID at the start of its title, and the issues' blocking dependencies mirror the "Depends on" column. The gate MG-C is `swarmstr-pus4r.31`; rows W10.2, W10.3 and W10.4 of the desktop plan (epic `swarmstr-5v4ua`) depend on it. This table is the specification for those issues; it is not a status tracker.

No row advertises a capability it has not implemented: graph methods, the event and the tools appear in `hello-ok` and tool profiles only when their row lands.

Sizes: S is under a day, M is one to three days, L is more than three days.

### Phase order

| Phase | Purpose | Depends on |
|---|---|---|
| 1 | Atomic versions and the SQLite authority | none |
| 2 | Portable authority, projections and lifecycle | 1 |
| 3 | Shared access and the local contract | 2 |
| 4 | Markdown and deterministic writers | 2 |
| 5 | Model enrichment, curation and graph recall | 3, 4 |
| 6 | Replication and pairing | 2, 4; the registry profile (MG6.0) and the relay seam (MG6.3) can start at once. MG6.0 is landed by the user in `cascadia-nips` |
| Gate | Contract gate for the desktop plan | 3, 4, 5, 6 |

Phases 3 and 4 can run in parallel, as can phases 5 and 6.

### Rows

| Row | Goal | Done when | Key files | Depends on | Size |
|---|---|---|---|---|---|
| MG | Epic: Memory Graph. | Owns every row below; the ID of MG-C is recorded in W10.2, W10.3 and W10.4 of the desktop plan. | this plan | none | S |
| MG1.1 | Identity rules and call-site inventory. | `LineageID` and `PartitionKey` exist on `MemoryRecord`; IDs are trimmed and never lowercased; the partition key encoding is fixed and tested for each scope, with `team` bound through `Extra["memory"]["teams"]` and denied for a caller that is not listed; the `teams` key loads and validates, reporting unknown agent IDs and malformed pubkeys and refusing duplicate team IDs; a written inventory lists every caller of `writeMemoryRecordWithExecutor`, `scanMemoryRecordRows` and `memoryRecordSelectSQL`, every inline column list and raw `memory_records` statement, every writer that bypasses the typed store, how the `memory_scope:`, `memory_agent:` and `memory_workspace:` keywords map to a partition, and which principal supplies the owner and workspace identifiers; graph types and closed enums compile in `graph.go`. | `internal/memory/record.go`, `internal/memory/graph.go`, `internal/memory/scope.go` | MG | M |
| MG1.2 | SQLite v2 schema and graph executor. | All §3.3 tables, `CHECK` constraints and indexes are created idempotently, including the sync operation and pending tables; `busy_timeout` and `synchronous` are set through `_pragma=` DSN parameters and mutation transactions open with `_txlock=immediate`; `GraphStore` is implemented on SQLite for links, mentions, assignments, decisions and work rows; an identical replay is a no-op and a different body under the same revision ID is a conflict; no `INSERT OR REPLACE` on revisions; a SQL `RAISE(ABORT)` fault leaves no half-applied graph mutation. | `internal/memory/sqlite_graph.go`, `internal/memory/sqlite.go`, `internal/memory/graph_store_test.go` | MG1.1 | L |
| MG1.3 | Atomic update and canonical write path. | `UpdateMemoryRecord` reads, compares and commits successor, head, pointers, FTS, evidence and the supersession edge in one transaction; the original text of the predecessor survives; a patch to tags, subject, type or confidence also creates a successor; a patch that changes only pin updates the lineage in place with actor and time and creates no version, and every read of a head fills `Pinned` from the lineage; and a patch that would change the partition is rejected; of two concurrent edits to one head exactly one wins and the other gets a conflict; a `RAISE(ABORT)` trigger on the successor insert leaves the predecessor, the head, the FTS index and the evidence unchanged; legacy ingest and every inventoried writer go through canonical insert semantics; every scanner, inline column list and raw statement reads the new columns. | `internal/memory/sqlite_unified.go`, `internal/memory/sqlite.go`, `internal/memory/diagnostics.go`, `internal/memory/compaction_v2.go`, `internal/memory/reflection.go`, `internal/memory/nostr_sync.go`, `internal/memory/vector_retrieval.go`, `internal/memory/session_forget.go`, `internal/memory/promotion.go` | MG1.2 | L |
| MG1.4 | Migration, lineage backfill and consistency checks. | A WAL-consistent backup is taken before the first v2 stamp, or the report says backups are disabled; the upgrade runs from open and from `migrations.memory.apply`; a dry run changes nothing; migration is repeatable across reciprocal, dangling, branched and cyclic fixtures and reports each case; a legacy row whose lowercased agent or workspace keyword matches no configured value, or more than one, is quarantined, as is any unbound row; reflection and `promoted_to` evidence is backfilled; each lineage's pin is backfilled from its head; `doctor.memory.status` reports graph consistency (dangling heads, evidence without versions, links across partitions); v2 is stamped only after checks pass; a failed migration advertises no graph capability. | `internal/memory/sqlite_graph.go`, `internal/memory/maintenance.go`, `internal/memory/maintenance_test.go`, `cmd/metiqd/control_rpc_memory_maintenance.go` | MG1.3 | L |
| MG2.1 | Portable JSON authority, authority lock and shared contract suite. | One graph-store contract suite passes on both authorities; the JSON store reopens correctly after a simulated crash before rename; the authority lock (§3.3) is implemented for both authorities on Unix and Windows, a second writer is refused while it is held, and a lock left by a dead process does not block a restart; corrupt and future schemas are refused; the one-time legacy import records disagreements instead of guessing. | `internal/memory/json_graph.go`, `internal/memory/graph_store_test.go`, `internal/memory/index.go`, `internal/memory/sqlite.go` | MG1.4 | L |
| MG2.2 | Authority selection and no fallback writes. | Startup selects exactly one authority by the §3.3 table and `GraphStatus` reports it through `memory.status` and `doctor.memory.status`; a failed typed write is an error, never a successful projection write; typed reads never fall back to legacy emulation; a configured SQLite that fails to open yields `unavailable` and never a writable JSON authority. | `internal/memory/backend.go`, `internal/memory/hybrid.go`, `internal/memory/hybrid_unified.go`, `internal/memory/legacy_unified.go`, `cmd/metiqd/main.go`, `cmd/metiqd/control_rpc_memory_provider.go` | MG2.1 | M |
| MG2.3 | Projection joins and rebuild. | Qdrant persists and returns the original `record_id`; old points are rebuilt from the authority; every projection hit is hydrated against the authority before use; superseded versions leave search entries; with Qdrant down or the base index stale, reads return no deleted or superseded item. | `internal/memory/qdrant.go`, `internal/memory/index.go`, `internal/memory/backend.go` | MG2.2 | M |
| MG2.4 | Forget, erasure and compaction on the graph. | Each forget mode has the effects in the §3.3 table, including `local_only` hiding the typed row; a forgotten head hides the lineage and exposes no older version; session erasure purges dependent mentions, aliases, evidence, link payloads, queues and projections and keeps only denials; a link with mixed forgotten and surviving evidence is removed; after a projection rebuild, forgotten evidence does not reappear; compaction never clears a denial. | `internal/memory/sqlite_forget.go`, `internal/memory/session_forget.go`, `internal/memory/compaction_v2.go`, `internal/memory/sqlite_graph.go`, `internal/memory/json_graph.go` | MG2.2 | M |
| MG3.1 | Shared access gate. | `memory.get`, `memory.search`, the agent tools, reflection candidate listing and apply, and prompt recall all admit through `graph_access.go`; every projection hit is authorized after hydration; `memory.search` no longer returns content the caller could not `memory.get`, with its result shape unchanged, and requires an authenticated operator; a `MemoryReference` to a current version resolves as before and one to a superseded version returns `not_found` without `history`; `team` access follows the `teams` configuration; sole-resident, multi-agent and session-revocation transitions are tested against a real daemon; agent `memory_stats` and `memory_health` reveal nothing about other partitions. | `internal/memory/graph_access.go`, `internal/memory/scope.go`, `cmd/metiqd/control_rpc_memory_provider.go`, `cmd/metiqd/control_rpc_ops.go`, `cmd/metiqd/memory_prompt.go`, `internal/agent/toolbuiltin/memory_unified.go` | MG2.3 | L |
| MG3.2 | Record methods: extend list and put, add history and the recent view. | Desktop row W9.5 has landed `memory.list` and `memory.put` on the atomic update path; this row extends them and does not duplicate them. `memory.list`, `memory.put` and `memory.get` with `history` have closed request shapes, registered scopes, a replay policy and curated schema coverage, and are in the startup method set only with an initialized authority; the default list pages by lineage, and a memory edited between pages is neither skipped nor repeated; `order: "recent"` returns newest first from a snapshot with the bounds in §3.5, refuses a cursor from another connection or after a mutation, and sets `truncated` past 2,000 lineages; `memory.put` returns `RecordDetail`, and a request that changes only `pinned` creates no version; handlers return typed errors and `mapGatewayWSError` maps them per the §3.5 table; each mutating handler checks admin itself; W9.5's tests `TestMemoryPutSupersedes` and `TestMemoryListHonoursPrivateScope` still pass. | `internal/gateway/methods/schema_memory_graph.go`, `internal/gateway/methods/schema_methods.go`, `internal/gateway/methods/descriptors.go`, `internal/gateway/methods/method_registry.go`, `cmd/metiqd/control_rpc_memory_graph.go`, `cmd/metiqd/control_rpc_transport.go`, `docs/protocols/schema/gateway-v4/gateway.schema.json` | MG3.1, W9.5 (desktop plan, `swarmstr-5v4ua.57`) | L |
| MG3.3 | Graph, link and entity methods, with their bounds. | `memory.graph.get`, `memory.link.put`, `memory.link.remove` and `memory.entity.resolve` land together with every cap, cursor rule and the frame-size guard in §3.5, and are not advertised before that; a hub larger than one page pages to completion with no duplicate edges; stale and cross-connection cursors are refused; a missing and an invisible root return the same empty page; the daemon contract tests `MemoryGraphHidesEdgeToInvisibleRecord`, `MemoryGraphPagesLargeNeighbourhood`, `MemoryLinkRequiresAdmin` and `MemoryLinkEditSupersedesNotRewrites` are written here and pass. | `cmd/metiqd/control_rpc_memory_graph.go`, `cmd/metiqd/control_rpc_memory_graph_test.go`, `internal/memory/graph_query.go`, `internal/gateway/methods/schema_memory_graph.go`, `docs/protocols/schema/gateway-v4/gateway.schema.json` | MG3.2 | L |
| MG3.4 | `memory.changed` invalidation. | The event is advertised and carries `{}`; delivery is filtered by before and after visibility; a connection that cannot read a partition receives nothing for its commits; a hide invalidates prior readers; a session sharing change and a user-profile change each produce one invalidation for the connections whose admission changed; invalidations coalesce; no store goroutine writes to a socket. | `internal/gateway/ws/event_bus.go`, `cmd/metiqd/control_rpc_memory_graph.go`, `cmd/metiqd/main.go`, `internal/gateway/sessioncoord/sharing.go` | MG3.2 | M |
| MG3.5 | Agent tools and CLI. | `memory_graph`, `memory_link_put` and `memory_link_remove` are registered under profiles and policy; an agent can change only its own explicit links and cannot approve proposals; `metiq memory graph`, `link put`, `link remove`, `entity resolve` and `history` work; remote mode uses the gateway; a standalone mutating command fails fast while the daemon holds the authority lock. | `internal/agent/toolbuiltin/memory_unified.go`, `internal/agent/toolbuiltin/memory_pin.go`, `cmd/metiq/memory_cmd.go`, `cmd/metiqd/main.go` | MG3.3 | M |
| MG4.1 | Durable Markdown format 2 and manifest. | A durable root round-trips into a fresh authority with the same lineages, links, entities and denials; unknown YAML keys survive a rewrite; `pinned` is written from the lineage, and a pin change rewrites it in the head's file without creating a file; an interrupted export retries from durable work; a stale Markdown file cannot resurrect a retired or forgotten version; a file cannot widen partition, origin or eligibility; the manifest never enters a prompt. | `internal/memory/durable_files.go`, `internal/memory/graph.go` | MG2.4 | L |
| MG4.2 | Deterministic writers. | Reflecting twice keeps the union of sources; reflection supersession is one transaction; promotion commits `derived_from` edges with their source evidence in the existing transaction and skips cross-partition consolidation; compaction writes structural links through the transaction helper. | `internal/memory/reflection.go`, `internal/memory/promotion.go`, `internal/memory/compaction_v2.go` | MG2.4 | M |
| MG5.1 | Enrichment worker and entity resolution. | The switch is on by default and does nothing without a configured provider; with it off no record leaves the process; with it on, the worker obeys every limit in §3.6, takes the newest heads first and drops work for a version that is no longer the head; homonyms produce abstention, not a merge; model output with unknown IDs, bad spans or hidden evidence changes nothing; proposals are stored as `proposed`; merge, split and undo over model-created assignments are reversible; provider cancellation and shutdown leave work retryable; `local` and `session` content is never sent. | `internal/memory/graph_enrichment.go`, `internal/memory/provider_model_extractor.go`, `internal/memory/model_extraction.go`, `cmd/metiqd/main.go` | MG3.3, MG4.2 | L |
| MG5.2 | Curation contradictions as proposed links. | The pair test is one pure function used by `CurationManager` and by the graph adapter; a subject change triggers one bounded curation run; proposals are deterministic and idempotent across runs; no more than 20 per run; a removed proposal is not re-created; existing review files import only on explicit maintenance. | `internal/memory/curation.go`, `internal/memory/graph_enrichment.go` | MG3.3, MG4.2 | M |
| MG5.3 | Graph recall mode and prompt lane. | `mode: "graph"` works in query and explain on both authorities; the prompt lane is on by default and `graph_prompt_recall: false` removes it; scoring follows §3.6, including the zero lexical component for expanded nodes; hidden intermediates are never bridges; proposed, stale and tainted links are never traversed for injection; deadline and token caps hold; degradation returns lexical results with a reason. | `internal/memory/graph_query.go`, `internal/memory/ranking.go`, `internal/memory/diagnostics.go`, `cmd/metiqd/memory_prompt.go` | MG3.1, MG4.2 | L |
| MG5.4 | Graph evaluation and benchmarks. | The eval reports the §3.6 metrics; the four required fixture outcomes pass; the ordinary-mode baseline is unchanged; JSON and SQLite latency are reported separately, including the 10,000-edge hub on SQLite; graph baseline fields are versioned separately. | `internal/memory/eval.go`, `internal/memory/eval_baseline.go`, `cmd/metiq/memory_cmd.go`, `internal/memory/graph_query_test.go` | MG5.1, MG5.3 | M |
| MG6.0 | Registry profile for memory events. | In `cascadia-nips`: a NIP-CAS profile defines the companion log on NIP-78 regular kind 78 (the `type` and `schema` values, the group `d` derivation, the operation envelope, the closed operation kinds, the ordering rule and revocation); the registry lists kind 78, with crosswalk entries for NIP-AE kind 30174 and NIP-AB kind 24134; the NIP-46 method `nip44_derive`, its permission string and the error a signer gives for an unknown method are specified; the log's group `d` value is registered; the pairing application identifier and the `custom` payload shape are fixed; test vectors for the address derivation and for `nip44_derive` are published with the profile; `cascadia-go` is regenerated and this repository's `go.mod` uses the release that carries the constants. | `/Users/bizarro/Documents/Projects/cascadia-nips`, `go.mod`, `internal/nostr/events/kinds.go` | MG | M |
| MG6.1 | NIP-AE engram codec. | `internal/nostr/nipae` derives addresses that match the profile's vectors and any the draft gives; encodes and decodes bodies and keeps unknown fields when it re-encodes; treats `"value": null` as a tombstone; encodes and decodes the `core` profile record; selects the head by greatest `created_at`, then lowest event ID; rejects an event without exactly one `d` and one `p` tag, with the wrong author, or over 65,535 plaintext bytes; the package imports nothing from `internal/memory`. | `internal/nostr/nipae/` | MG6.0 | M |
| MG6.2 | Companion envelope, eligibility and identity mapping. | `graph_sync` loads and validates; with no agent relay list and no `relays` override, sync is off with a health report; a non-loopback `ws://` relay is refused; the `core` record is published from the agent's configured profile and republished when that profile changes; head engrams carry only `d`, `p`, `alt` and `-`, and log entries only `d` (the registered group value), `p`, `type`, `schema` and `-`; kinds and tags come from `cascadia-go` constants; no local ID, path or session ID appears in a body; eligibility is evaluated on publish and on receipt per §3.7, with pin read from the lineage; every published object has a persisted random UUID and a local echo maps back to the same local object; all key operations go through the key-holder interface, and no sync code reads a key or `K_c` directly; a derived address is cached with its object mapping; production code cannot build or subscribe to v1. | `internal/memory/nostr_sync.go`, `internal/memory/nostr_sync_test.go`, `internal/memory/sqlite_graph.go`, `internal/memory/json_graph.go` | MG6.1, MG2.4, MG4.2 | L |
| MG6.3 | Relay seam: AUTH first, an EOSE per REQ, typed close and NEG frames. | A memory connection completes NIP-42 AUTH before its first REQ, EVENT or NEG-OPEN and never reads unauthenticated; a single-relay subscription reports typed events, an EOSE for every REQ including after reconnect, and terminal CLOSED and disconnect, and does not rewrite `since`; NEG-OPEN, NEG-MSG, NEG-CLOSE and NEG-ERR travel on the same authenticated connection, and the NIP-77 client accepts that connection instead of dialling its own; a `NEG-ERR` record limit reaches the caller as a typed error; existing `SubscribeRelay` and `nip77.Sync` callers behave as before; tests use a fixture relay with frame barriers and no sleeps. | `internal/nostr/relaypool/pool.go`, `internal/nostr/relaypool/connection.go`, `internal/nostr/relaypool/wire.go`, `internal/nostr/nip77/sync.go`, `internal/nostr/runtime/relay_nip77.go` | MG | L |
| MG6.4 | Apply and converge on both stores. | Both stores hold events, operations, pending dependencies, outcomes and devices (§3.3) and apply operations idempotently by event ID and operation UUID; applying a remote operation publishes nothing; reverse-order dependencies stage and then apply when the dependency arrives; two profiles given the same events in opposite orders reach the same heads, links and assignments; competing revisions resolve by `created_at`, then lowest event ID, and the loser is kept for review; the head of a lineage is the one its surviving engram names; received records bind to the local partition named for this owner; at 10,000 staged operations the device stops applying, reports the space incomplete, and records nothing for the events it declined; an invalid event's ID is kept and its body dropped. | `internal/memory/nostr_sync.go`, `internal/memory/sqlite_graph.go`, `internal/memory/json_graph.go`, `internal/memory/graph_store_test.go` | MG6.2 | L |
| MG6.5 | Daemon sync workers: live subscription, reconciliation and publishing. | Memory sync runs on its own pool, authenticated through the key holder, in this row the local one; relays come from the agent's NIP-65 list or the override, and each relay's NIP-11 document is checked for NIP-42, NIP-70, NIP-77 and limits; the live REQ (two filters, `limit: 0`) opens before history is reconciled; with NIP-77 a relay's set is reconciled in both directions and a record-limit `NEG-ERR` splits the range; without it, history pages backward with `until` to a short page; reconciliation runs again after every reconnect and no filter uses `since`; on two profiles, a backlog published after the peer went live is received; every event carries the `-` tag; each OK and CLOSED reason takes the action in the §3.7 table; events are produced in the same transaction as the mutation; there is no per-relay delivery queue and `EnqueueMemoryOutboxEvent` is not used; legacy outbox rows are untouched; `memory.sync.status` and `metiq memory sync status` and `retry` work; shutdown during reconciliation closes subscriptions and joins workers. | `cmd/metiqd/memory_graph_sync.go`, `internal/memory/nostr_outbox.go`, `internal/nostr/runtime/relay_info.go`, `internal/nostr/nip70/protected.go`, `internal/gateway/methods/schema_memory_sync.go`, `cmd/metiq/memory_cmd.go`, `cmd/metiqd/main.go` | MG6.3, MG6.4 | L |
| MG6.6 | Revocation, tombstones and deletion requests. | Forgetting a published record sends a `revoke` operation for every dependent published object, a tombstone engram for the lineage when the forgotten version is its head (a forgotten historical version is revoked with its dependents and the head stays available, per the §3.3 forget table), and a NIP-09 deletion request for each revoked log event; a revocation wins over a replayed or late operation in either arrival order; revoking or tombstoning the head makes the lineage unavailable and no sibling takes its place; an object that loses eligibility, including by unpinning, is revoked; a revoked UUID and its address are never reused; `local_only` forget publishes nothing; a relay's acceptance of a deletion request is recorded and never reported as erasure; no NIP-62 event is built for the agent key. | `internal/memory/nostr_sync.go`, `internal/memory/sqlite_forget.go`, `cmd/metiqd/memory_graph_sync.go` | MG6.5 | M |
| MG6.7 | NIP-AB pairing ceremony package. | `internal/nostr/nipab` builds and parses the `nostrpair://` URI (ephemeral key, 32-byte secret, one to three relays, no key material, at most 2,048 characters); exchanges kind-24134 events encrypted with NIP-44 v2; derives the six-digit code as the draft specifies; aborts on a code mismatch and at the draft's session and step limits; the source accepts only the first valid offer and ignores later ones, as NIP-AB requires; carries a `custom` payload under 4,096 bytes; holds no secret after completion or abort; imports nothing from `internal/memory`; tests drive both sides through a fixture relay with a fake clock and no sleeps. | `internal/nostr/nipab/` | MG6.0 | M |
| MG6.8 | Remote key holder over NIP-46. | The NIP-46 client gains the `nip44_derive` call and passes the profile's vectors against a fixture signer in tests, which is the only implementation of the method this plan delivers; no production code serves NIP-46; a daemon whose signer is a `bunker://` URL to a signer with the method syncs to the same heads as a local-key daemon on two isolated profiles; with a signer that lacks the method the device receives, holds heads as `unverified` without applying them, publishes nothing, names the method in health, and verifies and applies held heads and publishes its waiting changes once the method answers; a device that can derive discards a head whose address does not re-derive; every request carries one item and none exceeds 65,535 bytes; while the signer is unreachable, received events are stored `sealed`, local changes wait as `signer` work, and both complete when it answers; a revoked session is reported as refused; no key or `K_c` reaches a device that uses a remote key holder. | `internal/nostr/nip46/client.go`, `internal/nostr/nip46/types.go`, `internal/memory/nostr_sync.go`, `cmd/metiqd/memory_graph_sync.go` | MG6.0, MG6.5 | L |
| MG6.9 | Adding a device: signer connection and encrypted key copy. | The six connection, pairing and device methods and the `memory.sync.pairing` event land with closed shapes, scopes, a replay policy and schema coverage, and are advertised only when sync can run; `memory.sync.connect.start` connects with a pasted `bunker://` URI or returns a `nostrconnect://` URI, asks only for the memory permissions, and passes a signer's `auth_url` to the client through the event; the connection is kept in the secret store under `graph_sync.key_holder` and leaves the daemon's own identity unchanged; a device that holds a space for another agent refuses the connection; `memory.sync.pair.start` works only on a daemon with a local key, and the payload carries the agent, the owner, the relays and an `ncryptsec`; the passphrase appears in no log, event or reply; each key copy is recorded and listed; after either path the new device reconciles to the same heads as the first on two isolated profiles; `memory.sync.disconnect` logs out or forgets the copied key, turns sync off and leaves local memory; `metiq memory sync connect`, `disconnect`, `pair`, `pair --accept` and `devices` work. | `cmd/metiqd/memory_sync_pairing.go`, `internal/nostr/nip46/client.go`, `internal/gateway/methods/schema_memory_sync.go`, `internal/gateway/ws/event_bus.go`, `cmd/metiq/memory_cmd.go`, `docs/protocols/schema/gateway-v4/gateway.schema.json` | MG6.7, MG6.8 | L |
| MG7.1 | Documentation, parity records and desktop plan amendments. | The concept, schema, configuration, file-path and parity documents describe the authority per backend, migration, the defaults and how to turn them off, wire privacy, how to add a device with a signer or with a key copy, how to move a local key into a signer, and what a removed device keeps; `internal/nostr/changed-nip-matrix.md` and `internal/nostr/nip-support-classification.md` list NIP-AE, NIP-AB, the `nip44_derive` method and the memory use of NIP-77, NIP-70 and NIP-09; the client contract documents the new methods, error details, cursor rules, `memory.changed` and `memory.sync.pairing`; stale statements named in §1 are corrected; the desktop plan still matches "Relation to the desktop plan", and any later change to this contract is carried into rows W9.5, W9.13 and W10.2 to W10.4. | `docs/concepts/memory.md`, `docs/MEMORY_SCHEMA.md`, `docs/reference/CONFIGURATION_GUIDE.md`, `docs/reference/file-paths.md`, `docs/parity/memory-feature-dispositions.md`, `docs/parity/gateway-method-parity.json`, `docs/protocols/gateway-v4-client-contract.md`, `internal/nostr/changed-nip-matrix.md`, `internal/nostr/nip-support-classification.md`, `docs/plans/metiq-desktop-app-2026-12-24.md` | MG3.5, MG5.4, MG6.6, MG6.9 | M |
| MG-C | W10.1 daemon contract gate. | The four daemon contract tests written in MG3.3 pass against the real daemon; filtered, value-free invalidation and refusal of old-generation cursors are verified; the fixture-relay cases in §6 pass; the Nostr protocol audit is run again on the implemented sync and pairing code and leaves no open finding; the v4 schema, the trace `memory-graph.jsonl` and the contract fixtures are frozen, the `memory.sync.*` methods included; every §6 command passes; the gate ID is published to W10.2, W10.3 and W10.4. | `docs/protocols/schema/gateway-v4/traces/memory-graph.jsonl`, `internal/gateway/protocol/contract/`, `internal/gateway/protocol/contractfixture/`, `docs/plans/metiq-desktop-app-2026-12-24.md` | MG3.4, MG3.5, MG4.1, MG5.2, MG5.4, MG6.6, MG6.9, MG7.1 | M |

### Relation to the desktop plan

The amendments this plan asked of the desktop plan were applied to it on 2026-12-24. MG7.1 keeps the two documents in step from here.

- W10.1 is satisfied by this plan plus the creation of the MG epic. It no longer depends on W9.5.
- W9.5 delivers `memory.list` and `memory.put` with the request and reply shapes of §3.5, less `order`, `history` and `RecordDetail`. It depends on MG1.3, because its promise that `memory.put` "supersedes rather than rewrites" cannot hold on today's update path, which overwrites the old text (§1). MG3.2 then extends both methods.
- W9.13, the phase 9 memory browser, needs only what W9.5 delivers. Phase 9 therefore waits for MG1.3 and for nothing else in this epic.
- Three desktop rows depend on MG-C:
  - W10.2, the graph editor.
  - W10.3, which moves the browser onto this contract: `order: "recent"`, re-reading on `memory.changed`, `RecordDetail`, version history, and pin in place.
  - W10.4, adding a device: connecting to a signer, the key copy with its QR code and six-digit code, sync status, and the list of key copies.
- G10 gains four client tests for W10.3 and W10.4 beside the four graph tests. A Go daemon gate still does not close G10.

## 8. Changes from the planning export, the design critique and the protocol audit

The specification in §2 to §7 integrates the planning pass in full. A design critique then checked the plan against the code and the planning pass (`docs/reviews/metiq-memory-graph-plan-critique-2026-12-24.md`); each finding was verified in source before it was applied. A Nostr protocol audit (`docs/reviews/metiq-memory-graph-nostr-protocol-audit-2026-12-24.md`) and a second round of decisions followed. These are the places where this document differs from the planning pass, and why.

### Corrections to match the code

| Change | Reason |
|---|---|
| Gateway errors use `INVALID_REQUEST` or `UNAVAILABLE` with details, returned as typed errors with explicit cases in `mapGatewayWSError`. Conflicts reuse `PreconditionConflictError`. No new `NOT_FOUND`, `FORBIDDEN` or `CONFLICT` codes. | Those codes do not exist. The mapper matches message substrings and would turn "forbidden" into `NOT_LINKED` (`internal/gateway/protocol/errors.go:3-9`, `cmd/metiqd/control_rpc_transport.go:224-250`). |
| Mutating handlers check admin themselves. | The runtime's scope check runs only when `ScopesEnforced` is set (`internal/gateway/ws/runtime.go:1608`). |
| `nextCursor` is omitted at the end of a list, not `null`. | Existing list methods use `omitempty` (`internal/gateway/methods/schema_sessions_catalog.go:40,64`). |
| The relay subscription gap is stated precisely. | `SubscribeRelay` already exposes a one-shot EOSE and a CLOSED reason. What is missing is an EOSE per re-issued REQ, a disconnect signal, the typed close, AUTH before the first frame, and NEG frames on the same connection (`internal/nostr/relaypool/pool.go:185-318,476-525`). |
| Memory sync runs on its own relay pool. | A pool has one AUTH handler and shares connections per URL (`pool.go:19-25`). |
| The foreign-key decision rests only on out-of-order evidence, and the connection pragmas move to `_pragma=` with `_txlock=immediate`. | Foreign keys could be enabled pool-wide; the DSN parameters used today are ignored by the driver (`internal/memory/sqlite.go:205-217`). |
| `metiq memory sync` is extended, not added. | The command exists with `--force-republish` (`cmd/metiq/memory_cmd.go:789`). |
| The contradiction heuristic is extracted into a pure function. | `DetectContradictions` is a method over in-memory topics with no production caller (`internal/memory/curation.go:596-646`). |
| File locations are named: `schema_common.go`, `memory_pin.go`, `main_handlers.go`, `control_rpc_transport.go`, `vector_retrieval.go`, `session_forget.go`. | The planning pass left these to be found. |

### Design changes

| Change | Reason |
|---|---|
| `memory.list` pages by lineage ID, not version ID. | Every edit gives the head a new random ID, so a version-ordered cursor skips or repeats memories. |
| SQLite gains the sync tables in §3.3. | The planning pass gave the JSON store a `sync_operations` collection and SQLite nowhere to keep staged bodies, predecessors or losing branches. |
| Revoking the selected head makes the lineage unavailable. | Otherwise replication would fall back to a sibling, which §3.1 forbids. |
| At the pending bound the device stops applying and records nothing for what it declined. | "Stop admission without discarding" needs a way to fetch what arrived while admission was stopped; the next reconciliation offers those events again. |
| `RecordDetail` adds confidence, pin, durability, validity, origin class, source kind and taint. | `memory.put` inherits omitted fields, and the desktop detail view promises provenance; a client cannot keep what it never received. |
| An edit that would change the partition is rejected. | The planning pass said a move is a new lineage and did not say what an edit does. |
| One authority lock is defined for both stores, on Unix and Windows. | The planning pass relied on a lock for SQLite that does not exist. |
| A per-mode forget table was added. `local_only` hiding the typed row and purging its content locally is this plan's reading of the existing mode, which already hard-deletes chunks. | The effects were spread across sentences and `local_only` was under-specified. |
| A backend-to-authority table was added; a configured SQLite that fails to open yields `unavailable`. | Which installs get the portable store was implicit. |
| Enrichment backlog order, recall scoring for expanded nodes, NIP-11 handling and loopback `ws://` are specified. | Each was left open. The planning pass said "prefer `wss`"; that wording is kept, with `ws://` limited to loopback. |
| Session sharing and user-profile changes trigger `memory.changed`. | The planning pass required it and named no producer. |
| New mutating methods declare a replay policy and are not control-plane writes. | The 3-per-minute write limit would stall a graph editor (`cmd/metiqd/main.go:7218`). |

### Changes from the protocol audit and the second round of decisions

The audit reported 15 findings against the replication design. All were applied except where noted.

| Change | Reason |
|---|---|
| Each memory's head is a NIP-AE engram (kind 30174). History, entities, links and revocations are regular kind-78 events. This replaces one addressable kind-30078 event per operation with cleartext `t` and `n` tags. | Audit findings 2, 3 and 13. Addressable events are replaced by relays, so they cannot hold an immutable log; and an existing memory convention was available. |
| The agent signs and the owner can read. This replaces the dedicated namespace key from the planning pass. | Decision of the second round; it is NIP-AE's model, and an owner can read the memory with any NIP-AE client. |
| History is reconciled with NIP-77, or by paging to a short page where a relay lacks it. No live subscription or resume cursor uses `since`; only bounded NIP-77 reconciliation ranges do (fifth round). Events are signed once. This replaces checkpoints and, in an interim revision of this plan, re-signing after five minutes with a 15-minute skew bound. | Finding 1. `since` applies to the signed `created_at`, so a cursor misses late events; re-dating immutable operations to compensate is wrong, and the repository already has a negentropy client. |
| Competing revisions are ordered by event `created_at`, then lowest event ID. The logical counter is gone. | Finding 12. Relays keep the event that rule selects, so a new device and an old one agree. |
| AUTH completes before the first REQ, EVENT or NEG-OPEN. | Finding 4. NIP-78 relays serve these kinds only to their authenticated author. |
| A relay's limits are read from NIP-11, and a full read pages backward until a short page. | Finding 5. Asking for no limit does not stop a relay truncating. |
| Each OK and CLOSED reason has an action. | Finding 7. |
| Memory relays are the agent's NIP-65 write relays, with a configured fallback. | Finding 8. |
| Revocation also publishes a tombstone engram and a NIP-09 deletion request. | Finding 9. **Not applied:** the audit also suggested NIP-62 on teardown. It asks a relay to drop everything from a key, and the agent's key is also its chat identity. |
| Memory events carry the NIP-70 protected tag. | Finding 10. |
| There is no per-relay delivery queue. The store keeps the last outcome per event and relay. | Finding 11. Reconciliation already tells a device what a relay lacks. |
| The NIP-77 client is changed to run on an authenticated connection and to split on a record limit. | Finding 14. |
| A table of fixture-relay cases was added to §6 and to the gate. | Finding 15. |
| A device is added by connecting it to the agent's signer over NIP-46, or by an encrypted key copy through NIP-AB where the key is local. The harness ships and runs no signer. The signer gains one method, `nip44_derive`. | Finding 6 and the decisions of the second, third and fourth rounds. Two interim revisions were rejected by the user: one sent the read key to the new device, and one had the daemon serve NIP-46 sessions, added a headless signer, and added batch methods. NIP-AE needs a keyed hash that standard NIP-46 lacks; the batch methods were only a speed-up. |
| `user`, `agent` and `project` memory of one owner replicates. Sharing among several people is deferred. | Decisions of the second round. The planning pass replicated only project partitions bound to a shared namespace. |
| Model enrichment and the graph recall lane are on by default. | Decision of the second round. The planning pass had both opt-in. |
| Pin is a lineage attribute that changes in place. | Decision of the second round. Before it, a pin change made a version. |
| `team` membership comes from a new `teams` configuration key. | Decision of the second round. Before it, `team` was denied everywhere. |
| `memory.list` gains a snapshot-based `order: "recent"`. | Decision of the second round. |
| W9.5 delivers `memory.list` and `memory.put` after MG1.3, and MG3.2 extends them. | Decision of the second round; MG3.2 no longer carries W9.5's tests as a fallback. |
| NIP-70 stays mandatory for a memory relay, and unpinning revokes a memory that synced only because it was pinned. | Decisions of the third round. |
| The log's group `d` value is a registered constant, not a derived one. | The `type` and `schema` tags are already in the clear, so blinding the group hid nothing, and a fixed value lets a device read the log without a key operation. |
| Phase 6 grew from five rows to ten: a registry row, two codec packages, a remote key holder row and a row for adding a device were added. | The new wire format and pairing flow. |

### Structure

| Change | Reason |
|---|---|
| The six coarse rows became 30 work rows plus the epic and the gate, each with Goal, Done when, Key files, Dependencies and Size. Every exit proof from the planning pass is kept in a row. | One Beads issue per reviewable change. |
| Gateway work is split by method: records (MG3.2), then graph, links and entities with their bounds (MG3.3). | No method is advertised before its caps and cursors exist. |
| Authorization of projection hits moved from MG2.3 to MG3.1, which now depends on MG2.3. | The gate does not exist before MG3.1. |
| The epic no longer depends on W9.5. | Phases 1 and 2 do not touch `memory.list` or `memory.put`, and W9.5 itself needs the MG1.3 fix. |
| The relay seam row (MG6.3) depends only on the epic. | It changes the relay pool alone and can start early. |
| A documentation row (MG7.1) was added; it also owns the desktop plan amendments. | The planning pass listed the documents in file impact but gave them no row. |
| A terms table, a configuration summary (§3.8) and a guardrail check table (§3.7) were added. | They collect facts stated across the design; they add no behaviour. |
| An open-questions section is kept. | The planning pass settled the scaffold's questions; new ones surfaced. |
| "Avoidable" is titled "Out of scope". | Wording only. |

## 9. Open questions

The planning pass settled the seven questions the scaffold carried, and three later rounds of decisions settled the rest (the tables under "User decisions"). What remains needs a decision from the user or a check during implementation.

1. **The NIP-AE `core` record.** Settled in the fifth round: metiq authors `core` from the agent's configured profile.
2. **Owner and workspace identity.** The owner of a memory space is taken to be the resident's profile pubkey. MG1.1 must confirm what supplies it on an install with several residents, and find a workspace identifier that survives path aliases. Where none exists, rows are quarantined.
3. **Draft specifications.** Settled in the fifth round: the codecs track the latest NIP-AE and NIP-AB drafts without a pin. The name NIP-AE is still contested upstream.
4. **Body size and first-sync speed through a signer.** A memory must fit in one `nip44_decrypt` response to be readable on every device, which is tighter than NIP-44's own limit; and a first sync costs one request per memory. MG6.8 measures both, and the configuration guide states the bound.
5. **Predicate reliability.** How reliable model extraction is for `supports`, `refines`, `part_of` and `caused_by` on agent memories is unconfirmed. Proposals stay unreviewed and out of recall until approved, which bounds the harm; MG5.4 measures it. With enrichment now on by default, this matters sooner.

## 10. References

- `docs/plans/metiq-desktop-app-2026-12-24.md` (DD8, DD9, W9.5, W10.1, W10.2, G10)
- `AGENTS.md` (Beads, Nostr guardrails, review checklist)
- `docs/concepts/memory.md`, `docs/MEMORY_SCHEMA.md`, `docs/parity/memory-feature-dispositions.md`, `docs/protocols/nostr-event-driven-guide.md`, `docs/protocols/gateway-v4-client-contract.md`
- Reference checkouts: `openclaw` (`docs/plugins/memory-wiki.md`, `docs/concepts/memory-architecture.md`), `hermes-agent-main` (`agent/learning_graph.py`)
- Zep temporal knowledge graph: https://arxiv.org/html/2501.13956 ; Graphiti prompts: https://github.com/getzep/graphiti/tree/main/graphiti_core/prompts
- Mem0: https://arxiv.org/html/2504.19413 ; MemGPT: https://arxiv.org/abs/2310.08560 ; GraphRAG: https://arxiv.org/abs/2404.16130 ; LightRAG: https://arxiv.org/abs/2410.05779 ; HippoRAG: https://arxiv.org/abs/2405.14831 ; A-Mem: https://arxiv.org/abs/2502.12110
- W3C PROV data model: https://www.w3.org/TR/prov-dm/
- SQLite recursive CTEs: https://sqlite.org/lang_with.html ; Qdrant payload: https://qdrant.tech/documentation/concepts/payload/
- Memory poisoning (MINJA): https://proceedings.neurips.cc/paper_files/paper/2025/hash/42a97bbd9844d2bf68596730af80bcdf-Abstract-Conference.html
- NIP-01 (addressable events): https://github.com/nostr-protocol/nips/blob/master/01.md ; NIP-09: https://github.com/nostr-protocol/nips/blob/master/09.md ; NIP-11: https://github.com/nostr-protocol/nips/blob/master/11.md ; NIP-42: https://github.com/nostr-protocol/nips/blob/master/42.md ; NIP-44: https://github.com/nostr-protocol/nips/blob/master/44.md ; NIP-78: https://github.com/nostr-protocol/nips/blob/master/78.md ; NIP-46: https://github.com/nostr-protocol/nips/blob/master/46.md ; NIP-49: https://github.com/nostr-protocol/nips/blob/master/49.md ; NIP-65: https://github.com/nostr-protocol/nips/blob/master/65.md ; NIP-70: https://github.com/nostr-protocol/nips/blob/master/70.md ; NIP-77: https://github.com/nostr-protocol/nips/blob/master/77.md
- Buzz: https://github.com/block/buzz (draft NIP-AE "Agent Engrams" and NIP-AB "Device Pairing" in its `docs/nips/`); NIP-AB upstream proposal: https://github.com/nostr-protocol/nips/pull/2328
- Fleet registry: `/Users/bizarro/Documents/Projects/cascadia-nips` (NIP-78 memory registration, NIP-CAS-0011 OCK); Go constants in `git.sharegap.net/cascadia/cascadia-go`
- `docs/reviews/metiq-memory-graph-plan-critique-2026-12-24.md`; `docs/reviews/metiq-memory-graph-nostr-protocol-audit-2026-12-24.md`
- Graph CRDTs: https://perso.lip6.fr/Marc.Shapiro/papers/2011/Comprehensive-CRDTs-RR7506-2011-01.pdf
