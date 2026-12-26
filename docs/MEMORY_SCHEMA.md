# Metiq memory schema

## Local authority

`MemoryRecord.ID` identifies an immutable content version; `LineageID` identifies the memory across edits. The lineage holds the current head and pin. An edit supplies the expected current version, creates a successor and changes the head atomically. Pin-only changes are in place. A record stores typed scope, partition, provenance, timestamps and validity alongside its text and retrieval fields. Scope is not permission: the authority binds owner, agent, workspace, session or team from trusted state.

Links identify assertions between lineages, not between the current text versions. Link revisions preserve assertion state and provenance; evidence names exact versions. Entities and their aliases come from versioned mentions, assignments and reversible resolution decisions. Hidden endpoints, evidence and entity labels are not part of a caller's graph view. Lineage history is distinct from inferred links. Local denials and erasure guards are not ordinary graph assertions.

SQLite is the default authority for records, versions, entities, links and lifecycle guards. Built-in non-SQLite configurations use the portable JSON graph snapshot as authority and keep lexical/vector stores as projections. A registered backend without a complete legacy export and guards cannot establish a graph authority. See [backend and migration policy](concepts/memory.md#4-storage-backends).

Managed durable Markdown contains typed frontmatter and a per-root `.metiq-graph.md` manifest with version digests, lineage and graph metadata, and denials in that root's closure. Import checks the daemon's configured partition binding, not the file's claims of ownership. It does not take sync eligibility from disk. Workspace prompt files and compiled wiki pages are separate surfaces.

## Replication wire schema (opt-in)

- **Kind 30174 (NIP-AE):** addressable encrypted engram heads, including the agent profile's reserved `core` record. Memory heads use an opaque derived `d` address; clear tags are `d`, owner `p`, `alt`, and the NIP-70 protected marker `-`.
- **Kind 78 (Metiq companion log):** regular encrypted operations for versions, pins, graph assertions, decisions and application revocations. The clear tags are the fixed log group `d`, owner `p`, `type`, `schema` and `-`; the group tag is not a replaceable object address. Object and evidence references use portable IDs inside ciphertext. Project bindings carry a portable workspace ID, not a local path or local workspace ID.
- The agent signs and the owner can read the NIP-44 payload. Relays can still observe the author, owner tag, kinds, addresses, times and traffic sizes. A managed signer does the key operations; no agent key or memory conversation key is exported to the connecting device. See [replication and device removal](concepts/memory.md#5-relay-storage).
- A receiver validates the envelope, verifies derived head addresses, and recomputes eligibility with local denials and the latest applicable pin. A NIP-09 request is not an application tombstone or proof of erasure.

## Legacy turn projection (not graph sync)

`state.MemoryDoc` is a separate kind-30078 state projection with address `metiq:mem:<memory-id>` and envelope type `memory_doc`. The payload can include `version`, `memory_id`, `type`, `session_id`, `role`, `source_ref`, `text`, `keywords`, `topic`, `unix` and `meta`. The daemon uses its state envelope codec (NIP-44 self-encryption by default); relay filter tags are outside the envelope, including `type=memory`, `t=memory`, protected session hash, and applicable role/topic/keyword tags. Hashing the session tag does not hide the other tags. This projection and the local JSON lexical index are not alternative graph authorities or graph replication formats.
