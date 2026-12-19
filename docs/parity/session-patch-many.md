# Atomic `sessions.patchMany`

`metiqd` stores SessionDoc, session sharing, and session placement changes in
`~/.metiq/session-docs.sqlite`. Keep this file with the daemon's state and use
one authoritative daemon per Nostr author. The database is bound to that author;
starting a relay-only writer or restoring an older copy of the database against
the same author is not supported. Existing addresses are read from the relay on
first adoption. Failed backfills are not treated as absence. After adoption,
SQLite wins over relay state, including when a sharing or placement fence was
verified absent. A database open failure stops daemon startup rather than
falling back to nontransactional writes.

A batch accepts 1–100 distinct `targets` and a common `patch`. Targets carry a
`key` and optional `agentId`, `expectedSessionId`, and
`expectedLifecycleRevision`. The revision returned in SessionDoc is the ID of
its signed projection event. The transaction checks the current document and
its sharing and placement fences, then stores each new document and its outbox
row together. A failed target leaves every document unchanged; each outcome
reports either its own failure or `batch-aborted`. This is intentionally stricter
than the pinned OpenClaw implementation's per-target partial success.

The supported patch fields are `label`, `autoLabel`, `icon`, `color`, `category`,
`boardFace`, `boardPresentation`, `pinned`, and `sidebarRoot`. Fields that have
runtime, lifecycle, or security effects outside this transaction, as well as
unimplemented target preconditions, are rejected rather than applied as inert
metadata. Presentation patches require `operator.write` or `operator.admin`
and the user's access to each session. Relay-only DocsRepositories and the
local JSON runtime SessionStore do not provide a batch transaction.

On startup and after commits, the outbox attempts delivery in commit order.
Retries keep the original signature, event ID, `d` tag, and `created_at`. New
revisions have strictly increasing timestamps for their address. A relay must
accept the event or acknowledge it as a duplicate before the gateway
notification is emitted. Failure leaves the row pending until the next trigger.
Gateway events are live invalidations, not durable subscriber receipts; a crash
between emission and acknowledgement can replay the same `(sessionKey,
revision)`. Reconnecting clients should refresh from the authoritative store.
