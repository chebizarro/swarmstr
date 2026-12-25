# Nostr Protocol Audit — `docs/plans/metiq-memory-graph-2026-12-24.md` (plan, not code)

Date: 2026-12-24. Scope: the Nostr replication design in §3.7 of the plan, plus the Nostr-touching parts of §1, §3.3, §3.8, §5 and rows MG6.1 to MG6.5. This is an audit of a design, so "observed pattern" means plan text. The comparison points are `AGENTS.md`, `docs/protocols/nostr-event-driven-guide.md`, upstream NIPs on `master`, the `cascadia-nips` registry, the Nostr packages already in this repository, and Buzz (`block/buzz`), a Nostr-first workspace for humans and agents with its own draft NIPs.

**Disposition (added after the plan was revised the same day).** This audit describes the plan as it stood before the revision; row numbers and section text it cites have since changed. All 15 findings were applied to the plan, with one exception in finding 9: NIP-62 is not used, because the plan's later decision makes the agent's own key the memory author, and that key is also its chat identity. The plan's §8 lists each change against its finding.

Top risks:

- Reconnect uses a `since` cursor, and the plan re-signs events to make that cursor work. Both are wrong for an immutable log, and the repository already has NIP-77.
- One addressable kind-30078 event per immutable operation uses replaceable coordinates for records that are never replaced.
- The wire format is bespoke where Buzz's NIP-AE (agent memory) and NIP-AB (device pairing) and the fleet's own `cascadia-nips` memory profile already exist.
- AUTH is treated as a reaction. NIP-78 relays serve only the authenticated author, so a REQ sent first can end in an empty EOSE that the plan records as a complete backfill.
- The first backfill has "no truncating limit", but relays truncate anyway.

## Findings

### [1] Reconnect by `since`, repaired by re-signing — Critical, D and I
§3.7 "Daemon transport" and "Wire format" — reconnect with `since` = checkpoint minus a 15-minute skew bound; an event older than 5 minutes is re-signed with a fresh `created_at` and sent to every relay again.
→ NIP-01 applies `since` and `until` to the signed `created_at`, for live matches as well as stored ones. A cursor on it cannot see an event that arrives late with an old timestamp. Re-dating an immutable operation gives it a new event ID and a new signature, so the same operation exists under several IDs, and the 5- and 15-minute constants are timers standing in for reconciliation.
→ The plan itself lists the residual loss (a sender more than 10 minutes slow is missed until manual repair). Every stale retry also rewrites the event on every relay.
Fix: reconcile sets, not timestamps. At connect and after every reconnect, run NIP-77 negentropy over the scoped filter on relays that advertise `77` in NIP-11, alongside the live REQ; fetch the IDs the relay has and publish the IDs it lacks. `internal/nostr/nip77/sync.go` already implements the client (`Sync`, `LocalOnly`, `RemoteOnly`) and `internal/nostr/runtime/relay_nip77.go` gates it on NIP-11. Without NIP-77, run a full scoped backfill to EOSE (finding 5) and dedupe by event ID. Sign each operation once and never re-sign. Delete the reuse window and the skew bound.

### [2] Addressable events used as an immutable log — Critical, G
§3.7 "Wire format" — kind 30078 with `d=metiq:memory:v2:<namespace>:<operation>`, one address per operation, "so address replacement cannot erase competing revisions".
→ Addressable kinds mean "latest per `(kind, author, d)`" (`docs/protocols/nostr-event-driven-guide.md:213-239`). Giving every immutable operation its own coordinate is legal and fights the kind's meaning; the re-signing in finding 1 then depends on replacement. Upstream NIP-78 now defines regular kind `78` for apps that store many events of one type, grouped by a tag.
→ Relays index thousands of single-use coordinates; a client or relay that treats 30078 as settings-like state behaves unpredictably; the `d` value also states in clear that this is metiq memory.
Fix: split by meaning. Immutable history (versions, link revisions, mentions, assignments, decisions, revocations) goes in regular events. Current state that is genuinely "latest wins" (one head per lineage) goes in addressable events.

### [3] Bespoke format where NIP-AE, NIP-AB and the fleet registry exist — High, H
§3.7 "Wire format" and "Namespace, key and relays" — custom tags `t=metiq-memory-v2` and `n=<namespace>`, a dedicated namespace key, hardcoded kind and tag strings.
→ Buzz defines NIP-AE "Agent Engrams": addressable kind 30174, **signed by the agent**, one `d` (an HMAC-blinded slug) and one `p` (the owner), NIP-44 v2 between agent and owner so both can read, bodies `{"slug":"core","profile":…}` and `{"slug":"mem/…","value":…}`, `value: null` as tombstone, head = greatest `created_at` then lowest ID, read from the agent's NIP-65 write relays. Readers must ignore unknown body fields, and typed taxonomies are left to companion NIPs. That is the base record a Nostr-first harness is expected to speak. Separately, `cascadia-nips` registers the fleet's memory profile on `NIP78_APP_DATA` with `type=memory`, a `schema` tag and `d=<type>:<namespace>:<id>`, and requires generated constants (`cascadia.NIP78_APP_DATA`, `TagType`, `TagSchema`); `internal/nostr/events/kinds.go:70` still hardcodes 30078. The plan matches neither.
→ No other harness or tool can read metiq memory, and the plan would add a third private convention to a fleet that has a registry to prevent that.
Fix: choose the record profile deliberately (decision for the owner of both registries): NIP-AE engrams for lineage heads with metiq's graph as a versioned companion, or the Cascadia NIP-78 memory profile, or both. Whatever is chosen is written up as a NIP-CAS profile, and constants come from `cascadia-go`.

### [4] AUTH is reactive; NIP-78 needs it first — High, C
§3.7 "Daemon transport" — "Reuse NIP-42"; the pool authenticates after a relay says `auth-required`.
→ NIP-78 says relays SHOULD require AUTH before accepting or serving these kinds and SHOULD serve them only to their author. A REQ sent before AUTH can legitimately return nothing and EOSE. This repository already recorded the problem: `internal/nostr/changed-nip-matrix.md:11,17` marks the legacy 30078 path as blocked for pre-AUTH privacy and moved the app-data tools to `DialProtectedRelay` (`internal/nostr/relaypool/wire.go:41`), which waits for a positive AUTH OK before the first REQ or EVENT.
→ An empty EOSE is recorded as a completed backfill and the checkpoint advances over data the relay holds.
Fix: on memory relays, complete AUTH with a positive OK before the first REQ, EVENT or NEG-OPEN, and never fall back to an unauthenticated read. An EOSE on a connection that has not authenticated is not completeness.

### [5] "No truncating limit" does not stop relays truncating — High, D and H
§3.7 "Daemon transport" — "The first backfill subscribes to the whole configured namespace with no truncating limit."
→ Relays apply their own `max_limit` (NIP-11 `limitation`) and send EOSE after a capped page. NIP-AE says the same of its own listing: best-effort, "Nostr has no protocol-level pagination."
→ A namespace larger than the relay's cap looks fully synced after one page.
Fix: where NIP-77 is available it enumerates the whole set. Otherwise page backward with `until` set just below the oldest `created_at` received, until a page comes back short of the relay's advertised limit; read that limit from NIP-11 through the existing cache (`internal/nostr/runtime/relay_info.go`).

### [6] A shared secret key is copied by hand; no pairing, no device removal — High, H
§3.7 "Namespace, key and relays" and open question 3 — one namespace key "shared out of band"; "removing one holder without rotating the namespace [is] not supported".
→ The ecosystem has answers: NIP-46 remote signing (`sign_event`, `nip44_encrypt`, `nip44_decrypt`, implemented here as client and signer in `internal/nostr/nip46/`), NIP-49 encrypted key export, and Buzz's NIP-AB pairing ceremony (`nostrpair://` QR, ephemeral kind 24134, NIP-44 v2, a six-digit comparison code, 120-second session, payload types `nsec`, `bunker`, `connect` and namespaced `custom`). The gateway's own `device.pair.code` flow grants gateway access only and moves no key (`cmd/metiqd/control_rpc_device_bootstrap.go:123-169`).
→ Keys travel through chat or files, and a lost device forces a full rotation.
Fix: pair with the NIP-AB ceremony. What the payload carries is a design decision: an encrypted key (works offline, no per-device removal), a NIP-46 connection (no key copy, per-device removal, needs the signer reachable), or a per-device key with wrapped data keys.

### [7] OK and CLOSED reasons are not classified — Medium, C
§3.7 "Outbound delivery" — "Retry transient failures … Surface permanent failures."
→ NIP-01 gives machine-readable prefixes. The plan does not say which are which, so two implementers will differ.
Fix: state the table. `OK true` (including `duplicate:`) acknowledges. `rate-limited:` and `error:` retry with backoff. `auth-required:` authenticates then retries once. `blocked:`, `restricted:`, `invalid:` and `pow:` are permanent for that relay and are reported. The same prefixes on `CLOSED` end the subscription with the same meaning.

### [8] No relay list for the memory author — Medium, H
§3.7 "Namespace, key and relays" — relays come only from local configuration; "no automatic publication to relays discovered through NIP-65."
→ `AGENTS.md` requires respecting NIP-65 relay lists, and NIP-AE reads from the agent's kind-10002 write relays. With hand-configured lists, two devices can drift onto disjoint relays and never notice.
Fix: the memory author publishes its relay list and devices read it: NIP-65 kind 10002, or the encrypted private relay list of NIP-37 (kind 10013, `BuildPrivateRelayList` in `internal/nostr/nip37/drafts.go`) if the relay set itself is sensitive. The pairing payload carries the initial relays. Health reports a device whose configured relays do not intersect the published list.

### [9] Revocation never asks relays to delete — Medium, C and H
§3.7 "Apply and converge" — revocation is an encrypted application tombstone; "Relays and third parties may keep ciphertext."
→ NIP-09 (kind 5) lets the author ask relays to drop specific events, and NIP-62 asks a relay to drop everything from a key. Both exist here (`internal/nostr/nip62/vanish.go`; NIP-09 is classified as implemented in `internal/nostr/nip-support-classification.md`). The plan uses neither.
→ Forgotten memory stays on relays as ciphertext that every current or former key holder can still decrypt.
Fix: keep the application tombstone as the authority for replicas, and also publish a NIP-09 deletion for each revoked event. On namespace teardown, publish NIP-62 to its relays. Record relay acceptance of the request; do not treat it as proof of erasure.

### [10] Events are not protected against rebroadcast — Medium, H
§3.7 "Wire format" — no `["-"]` tag.
→ Without NIP-70, anyone who obtains a ciphertext event can publish it to other relays, which widens retention beyond the relays the owner chose and defeats finding 9. `nip70.Protect` exists (`internal/nostr/nip70/protected.go:9-67`).
Fix: mark every memory event protected. Supporting relays then accept it only from the authenticated author.

### [11] A per-relay delivery queue rebuilds an outbox over the relay — Medium, G
§3.3 `memory_graph_sync_deliveries`, §3.7 "Outbound delivery", CLI `sync retry` — a ledger row per operation per relay, drained in batches of 100.
→ The guide forbids queue-style wrappers over relays (`nostr-event-driven-guide.md:31-38,243-280`). With reconciliation, "what does this relay lack" is a question the relay answers; a local ledger of the same fact drifts from it.
Fix: keep the signed event and its last OK outcome per relay for diagnostics and backoff. Derive what to send from reconciliation (finding 1). The pending-bound recovery in §3.7 becomes "reconcile again" instead of "re-issue from a frozen checkpoint".

### [12] Head selection differs from what relays keep — Medium, F
§3.7 "Apply and converge" — the head is the greatest `(logical counter, operation UUID)`, both inside the ciphertext.
→ If heads are published as addressable events (finding 2, and NIP-AE), relays keep the greatest `created_at`, lowest ID. A device with a slow clock can lose the relay's slot while winning the plan's order, so a fresh device reads a head the others reject.
Fix: one rule. Either the regular-event log is the only authority for order and an addressable head is a rebuildable hint, or heads use the NIP-01 rule and the counter is dropped.

### [13] Redundant cleartext routing tag — Low, E
§3.7 "Wire format" — `n=<namespaceUUID>` and `t=metiq-memory-v2`.
→ With one author per memory space, `authors` plus `kinds` already scopes the filter; the extra tags only label the events for observers. `n` is not a registered tag in `cascadia-nips`.
Fix: filter on kinds and authors, plus `#p` or `#d` where the chosen profile defines them. Use `type` and `schema` only if the profile requires them in clear.

### [14] NIP-77 client cannot be used as it stands — Low, H
`internal/nostr/nip77/sync.go:105-123,189-210` — `Sync` opens its own connection and a fresh pool, takes no signer, and returns `MaxRecords` from `NEG-ERR` without splitting the range.
→ It cannot authenticate (finding 4) and fails on large sets.
Fix: a plan row to run reconciliation on the authenticated memory connection and to split on `NEG-ERR`.

### [15] Test plan misses the frames these fixes add — Low, J
Rows MG6.3 and MG6.4 — fixture relay with EVENT, EOSE, OK, CLOSED and AUTH barriers.
Fix: add NEG-OPEN, NEG-MSG and NEG-ERR; an AUTH-first relay that answers an unauthenticated REQ with an empty EOSE; a relay that truncates at `max_limit`; each OK-false prefix; and acceptance of kind 5.

## Good patterns

- No polling and no sleeps: drains are triggered by commits and relay events; the only timer is retry backoff.
- EOSE is taken per REQ and the same REQ stays live; one relay's EOSE is never read as completeness elsewhere.
- OK is checked for the accepted flag and the reason; only an accepted OK acknowledges.
- Dedupe by event ID and by operation ID; applying a remote operation never triggers a publish.
- NIP-11 is probed; missing key or relays disables sync and never downgrades to plaintext.
- Inbound validation covers ID, signature, author, tags and a 10-minute future bound, matching the guide.
- Subscriptions are cancelled and workers joined on shutdown; reconnect uses exponential backoff.
- Tests are specified against frame barriers and fake clocks.

## Suggested order

1. Decide the record profile and the key and pairing model (findings 3 and 6); they shape everything below.
2. Restructure the wire: regular events for history, addressable for heads, protected, with registry constants (2, 10, 12, 13).
3. Replace cursors with reconciliation and AUTH-first reads; page the fallback; drop re-signing and the delivery queue (1, 4, 5, 11, 14).
4. Add relay lists, deletion requests and the reason table (7, 8, 9).
5. Extend the fixture relay and the row acceptance criteria (15).

## Sources

- NIP-01, NIP-09, NIP-11, NIP-42, NIP-46, NIP-49, NIP-62, NIP-65, NIP-70, NIP-77, NIP-78: https://github.com/nostr-protocol/nips (read 2026-12-24; NIP-78 now defines regular kind 78 beside addressable 30078).
- Buzz: https://github.com/block/buzz ; NIP-AE Agent Engrams `docs/nips/NIP-AE.md` (draft, kind 30174); NIP-AB Device Pairing `docs/nips/NIP-AB.md` (draft, kind 24134; upstream proposal nostr-protocol/nips#2328 is open). Note: an unrelated open upstream PR (#2220) also uses the name NIP-AE.
- Local: `/Users/bizarro/Documents/Projects/cascadia-nips` (`03-canonical-taxonomy.md`, `docs/nostr-native-event-strategy.md`, `nips/NIP-CAS-0011.md`); `/Users/bizarro/Documents/Projects/nostrc/docs/plans/groundhog-buzz-relay-support-2026-12-07.md` and the related review.
