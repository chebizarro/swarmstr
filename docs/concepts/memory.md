---
title: "Memory"
summary: "How metiq memory works — tools, backends, pinned vs stored, lifecycle"
read_when:
  - You want the memory file layout and workflow
  - You want to understand memory_pin vs memory_store
  - You want to configure a vector backend (Qdrant + Ollama)
  - You want to know how memory persists across sessions and restarts
---

# Memory

metiq memory has two layers: **workspace files** (Markdown on disk) and an
**indexed memory store** (queryable via agent tools). Both persist across
sessions and daemon restarts.

---

## 1. Workspace Memory Files (Markdown)

Plain Markdown files in the agent workspace are the simplest form of memory.
The model only "remembers" what is written to disk.

| File | Purpose | Loaded when |
|------|---------|-------------|
| `MEMORY.md` | Concise long-term memory index | Main/private session prompt assembly |
| `memory/*.md` with typed frontmatter | Detailed durable topic memories | Summarized in the file-memory prompt contract |
| `memory/YYYY-MM-DD.md` or similar logs | Daily / raw working notes | Operator/session workflows, not treated as typed topic memory by default |

These files live under the active agent workspace. See [Agent workspace](/concepts/agent-workspace).

### File-backed memory contract

metiq now treats `MEMORY.md` as an **index**, not the place for long-form dumps.
Keep it concise and move detailed durable memories into topic files under `memory/`.

Typed topic files should use frontmatter like:

```yaml
---
name: user-prefs
description: Durable response-style and workflow preferences
type: feedback # user | feedback | project | reference
---
```

Files under `memory/` without valid typed frontmatter can still exist, but they are treated as raw notes/logs rather than canonical typed topic memory.

Safety and prompt-budget rules for the canonical file-backed contract:

- `MEMORY.md` is treated as a concise prompt-facing index and is truncated to a bounded prompt budget when rendered.
- If `MEMORY.md` exceeds the safe read limit, metiq ignores the file content for prompt assembly and emits guidance to move detail into typed topic files under `memory/`.
- Unreadable `MEMORY.md` files or typed-topic scan failures surface prompt warnings instead of being presented as empty memory.
- Typed topic discovery is restricted to files that resolve inside the active workspace root; symlink escapes are ignored.

### Scoped file-memory surfaces

When agent memory scope is enabled, metiq applies the same `user` / `project` / `local`
contract to the writable file-backed memory surface, not only to indexed memory.

| Scope | File-backed surface |
|------|----------------------|
| `user` | `~/.metiq/agent-memory/<agent>/` |
| `project` | `<workspace>/.metiq/agent-memory/<agent>/` |
| `local` | `<session-workspace>/.metiq/agent-memory-local/<agent>/` |

Operationally:

- project-scope agent memory is isolated per workspace + agent
- local-scope agent memory is isolated per routed session/workspace surface
- user/local agent-memory surfaces can be **seeded from a project snapshot** stored under `<workspace>/.metiq/agent-memory-snapshots/<agent>/`
- if a newer project snapshot exists after seeding, metiq warns in the prompt instead of overwriting the existing user/local memory automatically
- when memory scope is unset, metiq falls back to the legacy workspace-root `MEMORY.md` + `memory/` surface

**When to write:**

- Durable high-level index entries → `MEMORY.md`
- Detailed durable facts, rules, project context, or references → typed topic files in `memory/`
- Day-to-day notes and running context → raw note files under `memory/`
- If someone says "remember this" → save the durable fact in the smallest relevant file-backed memory surface

### Team/shared memory foundation

metiq now has a **project-scoped shared memory foundation** for repo/team knowledge under:

```text
<workspace>/.metiq/team-memory/
<workspace>/.metiq/team-memory-sync/state.json
```

This is the canonical local surface for future shared-memory sync work. The current foundation provides:

- a dedicated shared-memory root instead of ad hoc file sharing
- relative-key validation for shared memory entries (Markdown only)
- traversal and symlink-escape protection against paths resolving outside the workspace root
- secret scanning before shared-memory writes and before sync/export packaging
- optimistic-concurrency write semantics via expected checksums
- a local sync-state file for checksums/version/timestamps and future push/pull status

Operationally:

- shared-memory files are Markdown files rooted under `.metiq/team-memory/`
- `MEMORY.md` can act as the shared high-level index, with additional topic files under nested paths such as `memory/*.md`
- hidden files/directories are ignored by export packaging
- oversized shared-memory files are rejected on write and on export
- if a file contains detected secrets, the write/export is blocked and the affected relative path plus finding type are surfaced
- current behavior is **foundation only**: metiq does not yet run watcher-based automatic team-memory sync or remote push/pull transport from this surface

Use this surface only for project knowledge that should be shareable across collaborators. Keep personal or per-session material in the scoped file-memory and session-memory surfaces instead.

### Maintained session memory

Separate from durable file-backed memory, metiq now maintains a **per-session working summary artifact** under:

```text
<workspace>/.metiq/session-memory/<session>.md
```

This file is:

- updated during the session lifetime rather than only on `/new` or `/reset`
- thresholded and bounded, so it does not rewrite on every turn
- managed by the daemon with a fixed template/validation contract
- intended for continuity and working-state capture, not as canonical durable project memory

Operationally:

- successful turns accumulate pending session-memory progress in the background
- successful future turns can receive a bounded **Session Memory Recall** block assembled from the maintained artifact
- the daemon records bounded `recent_memory_recall` samples in session state so operators can inspect what indexed/file/session memory was injected most recently
- `/summary` forces the maintained session-memory artifact to be brought current for the active session
- `/compact`, automatic context compaction, and `sessions.compact`/`memory.compact` wait for or refresh the artifact before compacting
- `/new` and `/reset` flush the artifact before transcript rollover, then keep the maintained file for the next phase of the session while resetting transcript checkpoints and pending counters
- surfaced session-memory paths are validated against the expected per-session artifact path and only logical artifact paths are exposed back to the model/operators

Current configuration lives under `extra.memory.session_memory`, for example:

```json
{
  "extra": {
    "memory": {
      "session_memory": {
        "enabled": true,
        "init_chars": 8000,
        "update_chars": 4000,
        "tool_calls_between_updates": 3,
        "max_excerpt_chars": 16000,
        "max_output_bytes": 24000
      }
    }
  }
}
```

---

## 2. Memory Tools

metiq exposes five agent-facing tools for the indexed memory store.
All tools work against the configured backend (JSON-FTS or Qdrant).

### `memory_pin` — long-term knowledge (system prompt injection)

Pin a fact to the agent's long-term knowledge base. **Pinned entries are
injected into the system prompt at the start of every turn**, so they persist
across all sessions and conversations automatically.

```
memory_pin(text: "User prefers UTC timestamps", label: "user_timezone")
→ {"id": "pin-ab12cd34", "pinned": true}
```

**Use for:** stable facts, user preferences, rules, anything the agent must
always know. Keep entries concise — each one costs system-prompt tokens on
every turn.

### `memory_pinned` — list pinned knowledge

List all entries in the long-term knowledge base. Returns IDs and text so
you can audit or remove outdated entries with `memory_delete`.

```
memory_pinned()
→ [{"id": "pin-ab12cd34", "text": "User prefers UTC timestamps", "label": "user_timezone"}, ...]
```

### `memory_store` — session/general memory (query only)

Store a piece of information for later retrieval via `memory_search`.
Stored entries are **not** injected into every turn — they are only surfaced
when the agent (or system) explicitly searches for them.

```
memory_store(text: "Project deadline is 2026-04-15", topic: "project:metiq")
→ {"id": "a1b2c3d4e5f6g7h8", "stored": true}
```

**Use for:** session context, decisions, ephemeral facts, anything that
should be findable but doesn't need to be in every system prompt.

### Scoped worker / agent memory

For routed agents and ACP workers, metiq can apply the canonical `src`
memory-scope contract:

- `user` — share memory across projects for the same agent identity
- `project` — restrict memory to the same agent + workspace
- `local` — restrict memory to the same agent + routed session/workspace surface

This is implemented through metiq's indexed backend and runtime/session/workspace
surfaces rather than `src`'s filesystem layout. The scope is resolved by the
runtime and then applied consistently to:

- pinned memory loaded into the static prompt
- retrieved recall added to per-turn context
- `memory_store` / `memory_pin` writes
- ACP worker task envelopes and spawned child sessions

metiq also records a bounded `recent_memory_recall` sample in local session
state for successful turns. These samples capture redacted deterministic recall
metadata (selected memory IDs/paths, counts, latency, injected-block size) so
retrieval quality can be reviewed before any reranker is considered. There is
currently **no** LLM reranker in the runtime.

### `memory_search` — semantic/full-text recall

Search the memory index for entries matching a query. Returns ranked results
across all sessions.

```
memory_search(query: "project deadline", limit: 5)
→ [{"memory_id": "...", "text": "Project deadline is 2026-04-15", "unix": 1711929600, ...}, ...]
```

With the JSON-FTS backend, this is keyword-based. With the Qdrant backend,
this is semantic (vector similarity via Ollama embeddings).

### `memory_delete` — remove an entry

Delete a previously stored or pinned memory entry by its ID. Use when
information is outdated, incorrect, or no longer relevant.

```
memory_delete(id: "a1b2c3d4e5f6g7h8")
→ {"deleted": true, "id": "a1b2c3d4e5f6g7h8"}
```

---

## 3. Pinned vs Stored — When to Use Each

| | `memory_pin` | `memory_store` |
|---|-------------|----------------|
| **Surfaced how** | Injected into every system prompt | Only via `memory_search` |
| **Survives restarts** | ✅ Yes | ✅ Yes |
| **Cross-session** | ✅ Always visible | ✅ Searchable from any session |
| **Token cost** | Per-turn (system prompt) | Zero until searched |
| **Best for** | Rules, preferences, stable facts | Decisions, session notes, ephemeral context |
| **Lifecycle** | Manual (`memory_delete`) | Manual or compaction |

**Rule of thumb:** If the agent needs it on _every_ turn, pin it.
If the agent only needs it _sometimes_, store it.

---

## 4. Storage Backends

| Configured backend | Typed record and graph authority | Search projections |
| --- | --- | --- |
| Unset or `sqlite` | `~/.metiq/memory.sqlite` (or `extra.memory.path`) | SQLite FTS and embeddings; separate JSON lexical index. |
| `memory` / `json-fts` | Portable JSON graph (`~/.metiq/memory-graph.json`, or `extra.memory.graph_path`) | Local lexical index. |
| `local-vector` / `lancedb` | Portable JSON graph | Local JSON vector index (not a LanceDB database) and lexical index. |
| `qdrant` | Portable JSON graph | Qdrant vector points and local lexical index. Remote point UUIDs do not seed local record identities. |
| Registered backend | Portable JSON graph only after a complete export with lifecycle guards establishes the authority | Without a safe export, a fresh install can retain legacy behavior without graph capabilities. An existing or unsafe-to-open authority is not replaced with a writable lexical index. |

A lexical or vector projection cannot acknowledge a failed authority write. Back up the authority and lifecycle state, not just the search index. At upgrade, SQLite migrates its existing typed records and imports legacy JSON with lifecycle guards. On first initialization the portable store seeds from supported local sources and restores guards. Keep the old store and workspace identity ledger through migration. Already-imported versions do not become editable by replaying their legacy documents.

Legacy owner- and workspace-scoped rows bind only when trusted local configuration and identity make the attribution unambiguous; otherwise they are quarantined. A legacy assertion that crosses partitions is recorded separately and does not enter the graph. Check `doctor.memory.status` for authority, migration and quarantine diagnostics before enabling replication. Bound durable Markdown can round-trip a partition's records and graph metadata; importing it is not permission to write to another partition.

See the [schema](../MEMORY_SCHEMA.md), [configuration](../reference/CONFIGURATION_GUIDE.md#memory-graph-settings) and [file paths](../reference/file-paths.md#memory-file-surfaces).

### Operator health surface

`doctor.memory.status` exposes the current memory runtime surface for operators.
The payload includes:

- `index` — availability, counts, and whether counts came from the primary backend or fallback index
- `store` — backend kind plus primary/fallback health, degraded state, last error, retry timing, and `fallback_active`
- `file_memory` — surfaced file-memory counts and recent recall sample counts
- `session_memory` — configured thresholds, tracked sessions, pending/in-flight work, and stale artifact counts
- `maintenance` — compaction counts plus latest memory-flush timing

Use this surface when diagnosing missing recall, Qdrant outages, stale session-memory artifacts, or compaction behavior.

---

## 5. Relay Storage

Graph replication is **off by default**. Enable `extra.memory.graph_sync.enabled` only on devices and relays you intend to use. The daemon replicates one owner's eligible `user`, `agent` and `project` memories, not a shared team graph. Eligibility requires trusted interactive origin and a pin, approval or durable classification; it excludes episodes, transient or tainted/recalled data and local denials. Unknown portable project mappings can leave records staged rather than assigning them to an arbitrary local workspace.

NIP-AE heads and the kind-78 companion log are encrypted; the agent signs and the owner can read. The relay still sees the agent, owner tag and other [wire metadata](../MEMORY_SCHEMA.md#replication-wire-schema-opt-in). Replication requires NIP-42 AUTH and NIP-70 protected-event support, uses NIP-77 where available, and otherwise reconciles history with bounded EOSE-driven pages. Separate legacy turn-document state has its own envelope and clear tags; disabling graph sync does not disable that projection.

### Add or remove a device

- **Signer connection (no agent key copied):** on the new device use `metiq memory sync connect --bunker URI`, or use `metiq memory sync connect` and give the generated `nostrconnect://` invitation to the signer. Follow any approval URL reported by the signer. The connection is stored as a memory-only key holder; the daemon's identity does not change. If the daemon already uses the appropriate signer at bootstrap, it can enable sync with that signer without a new memory-only grant. A signer without `nip44_derive` cannot publish; heads whose address cannot be checked stay unverified and unapplied.
- **Encrypted key copy:** only a device with a local agent key can run `metiq memory sync pair`. On the new device use `metiq memory sync pair --accept URI` with the source's invitation. Compare the six-digit code on both devices, confirm only if it matches, and enter the same passphrase on each. The invitation carries no persistent agent key; the encrypted transfer carries a passphrase-wrapped copy that the recipient stores in its secret store. Treat invitations and passphrases as secrets. `metiq memory sync devices` lists the copies this source registered, not signer sessions.
- **Move a local key to a signer:** import the **same** agent key into a signer you operate, using that signer's own secure import procedure. Authorize the [memory operations](../reference/CONFIGURATION_GUIDE.md#memory-graph-sync-over-a-bunker-signer), connect to that signer and verify the same agent and owner and healthy replication before retiring the old key material. Installing a memory-only grant switches the key holder for memory but does not remove a daemon's bootstrap key or migrate its other workloads. To stop holding that bootstrap key, migrate those workloads to a managed bootstrap signer before removing the local key. Metiq does not import keys into a signer, rotate a key, or erase existing copies for you.
- **Remove access:** revoke a device's NIP-46 session at the signer. On the device, `metiq memory sync disconnect` stops sync and removes any named memory-only credential; a logout attempt can be unconfirmed, and the default daemon signer is not logged out. A removed device keeps previously synced local memory. A remote signer client never held the agent key; an independently retained key copy cannot be revoked and requires agent key rotation to exclude it from a new memory space. Relays and previous readers can retain copies. NIP-09 requests and Metiq's application revocations are not physical erasure.

See the [gateway contract](../protocols/gateway-v4-client-contract.md#memory-graph-and-replication) for progress events and status. The gateway device pairing flow grants gateway access and does not move a memory key.

---

## 6. Garbage Collection and Compaction

Memory entries are **not automatically pruned**. They accumulate until:

1. **Manual delete:** Agent or user calls `memory_delete(id)` to remove
   specific entries.
2. **Compaction:** The `Compact(maxEntries)` method removes the oldest
   entries (by Unix timestamp) to keep total count below a threshold.
   This is called during session compaction workflows.
3. **Session pruning:** When a session is pruned, its transcript is deleted,
   but stored memory entries from that session **remain** in the index.
   This is intentional — memory outlives the conversation that created it.

The JSON-FTS backend keeps all entries in memory. For large indices,
consider periodic compaction or switching to Qdrant.

---

## 7. Automatic Memory Flush (Pre-Compaction)

When a session nears the context window limit, metiq triggers auto-compaction.
Before compaction, metiq now ensures the maintained session-memory artifact is
current for that session. Session-level compaction and rollover paths use the
same policy:

- wait for any in-flight session-memory extraction to finish
- run a bounded refresh if the maintained artifact is missing or stale for the session
- only then compact transcript/context state or clear the session transcript

- `/compact` — manually trigger compaction
- `/summary` — manually refresh the maintained session-memory artifact
- `/new` / `/reset` — start fresh after flushing the maintained artifact and preserving it across the rollover

---

## 8. Architecture Summary

Agent tools and operator gateway methods share a typed authority and private-memory access checks for graph reads and mutations. `memory_graph` returns one bounded response with `truncated` and per-collection omitted counts; it never issues or accepts a cursor. Narrow the root, depth, kinds or filters and call again. Gateway list, graph and evidence reads have connection-local pagination.

The graph recall lane is on by default in prompt recall (`graph_prompt_recall: false` disables automatic use, not explicit graph queries). Retrieved text and inferred links remain untrusted context, not tool authority. Deterministic curation records reviewable contradictions without consulting a model.

---

## Tips

- Keep pinned entries concise — they're in every system prompt
- Use `memory_pinned` periodically to audit and prune stale pins
- Use topics (`memory_store` `topic` param) to categorise entries for easier retrieval
- The agent can search its own memories proactively during heartbeats
- Memory survives session resets, compaction, and daemon restarts
- Preserve the typed authority and lifecycle guards; the JSON lexical index is not a backup of the graph.

### Graph model enrichment

The daemon uses one bounded worker on the SQLite or portable JSON authority.
`extra.memory.graph_model_enabled` defaults to `true`; set it to `false` to
prevent this worker from sending record text. It does not change the separate
legacy turn extractor. The worker uses the configured default agent's primary
completion adapter, without chat history, tool access, or fallback calls. If
the adapter cannot enforce a single tool-free request with a token cap, the
worker stays off. The per-daemon rolling hourly limit
(`extra.memory.graph_model_calls_per_hour`) defaults to 24 and accepts 1–120.

Only current, locally trusted interactive records qualify. Local and session
scopes, tainted/recalled content, and remote sync imports do not qualify.
Candidates use same-partition evidence; existing SQLite embeddings can extend
the lexical candidate list without any new embedding request. An exact person
name alone is never enough to attach a mention to an existing entity.
Inferred links stay proposed until reviewed.

`doctor.memory.status` reports invalid work counts by reason, without excerpts
or record IDs. To retry an invalid current version, use
`metiq memory enrich retry --version-id ID` against the daemon with admin
credentials (add `--agent-id ID` when there are multiple agents). This does
not override disabled enrichment or requeue transient failures whose automatic
retry budget is exhausted. A newer head gets its own job.

### Deterministic contradiction curation

Curation proposes contradictions without calling a model. It is on by default
and independent of model enrichment. Set `extra.memory.curation.enabled` to
`false` and restart the daemon to stop queueing and running curation jobs.
Existing proposals and pending jobs are kept. Set it back to `true` and restart
to resume pending work; changes made while disabled do not create jobs.
`doctor.memory.status` shows `graph.curation.disabled: true` when off.
