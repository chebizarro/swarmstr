# Native app state and lifecycle (7.3)

This contract applies to the GTK and macOS apps. It extends the
[gateway v4 client contract](../protocols/gateway-v4-client-contract.md).
The app owns daemon profiles, the selected session, ephemeral run previews,
the currently displayed pending approval IDs, and local node consent. The
daemon owns run and approval state. The [desktop plan](../plans/metiq-desktop-app-2026-12-24.md#3-decisions)
extends this contract to Windows and defines the planned workspace, transport
and offline behavior below. Approvals, live previews and grants remain ephemeral.

## Daemon profiles and first-run trust (D8)

Store one record per daemon and trust binding using the
[native profile schema (W1.3)](../protocols/schema/gateway-v4/native-profile.schema.json).
The only fields are integer `schema_version`, lowercase UUID `id`, a
`transport` discriminator, a credential-free `endpoint`, a lowercase UUID
`credential_ref` (an opaque vault reference, not a credential), and the
conditional `peer_pubkey`. Reject unknown fields and schema versions; do not
silently import or overwrite an unsupported file. Save inserts a new ID or
accepts an identical record; it does not edit a trust binding in place.
Use an app-owned private directory with one writer. The native stores can
also run in memory without touching an OS
vault. The profile file and vault are separate; deleting a file neither
revokes a pairing nor deletes a vault item.

| Transport | Endpoint and trust anchor |
|---|---|
| `local` (first-run default) | Plain WS to literal `127.0.0.1` or `[::1]`; no `peer_pubkey`. Same UID and explicit consent, not loopback alone, qualify the D8 bootstrap below. |
| `wss` (schema v2) | Exact configured scheme, host, port and path; system-PKI certificate with matching DNS name or IP. Explicit port 1–65535, simple path, no `peer_pubkey`, credentials, query, fragment or redirects. No TOFU, certificate bypass or plaintext fallback; normal certificate renewal does not require re-pairing. Pair by authorized setup code. |
| `fips` | Plain WS to the expected peer's derived FIPS IPv6 address. Require the canonical lowercase server `npub` in `peer_pubkey`. Validate its checksum and the endpoint's address against the expected derivation before sending credentials, require the host FIPS transport, and disable proxies and redirects. No TLS pin and no gateway authority from the FIPS identity alone. |
| `relay-chat` | WSS relay endpoint plus the expected daemon Nostr `npub` in `peer_pubkey`. Validate the key and authenticated sender using the relay-chat protocol. Relay TLS authenticates the relay, not the daemon. Never use gateway credentials on the relay. |

Continue writing v1 for `local`, `fips` and `relay-chat`; write v2 only for
`wss`. Keep v2 in a sibling `Profiles-v2` (macOS) or `profiles-v2` (Linux)
so older apps can still list v1. Merge by ID, reject conflicting duplicates,
and never rewrite v1 on read. Windows uses the same schema and vectors.
Labels, selection and service association are app-local metadata. A new
trust binding receives new IDs and vault slots, not the old cache or outbox.
Offer FIPS only after platform live interface and peer verification; never
substitute ordinary IPv6 or silently switch to WSS. Relay chat is experimental
and is not a gateway, credential or outbox transport.

Endpoint strings are configuration, not arbitrary URLs: v1 allows a host
with optional numeric port and a simple path. Userinfo, query strings and
fragments are not allowed. Profile validation is structural; it does not
prove a valid dialing port, an npub checksum, endpoint reachability or
authorization. Validate all consumed trust data before use, not just on save.
Linux and macOS refuse to dial WSS paths with dot segments rather than
letting the URL loader silently change the path. On Linux, WSS is unavailable
unless the installed libsoup exposes an aggregate WebSocket message limit
(`max-total-message-size`, available in libsoup 3.8). The app does not fall
back to local WS when the installed library lacks that limit.

Bind each gateway device key and credential to the profile and its role
(operator or node). Use distinct effective vault slots keyed by
`(id, credential_ref, role)`; use the same role-bound device key to redeem
its pairing and reconnect with its device token. Node and operator grants
are not interchangeable. Relay chat uses a separately consented Nostr signer
identity. Never reuse an old vault binding when replacing a daemon, changing
transport/endpoint or changing the expected identity: create a fresh profile
ID and credential reference and require explicit confirmation. No profile
load, metadata edit, or capability discovery creates an identity or pairs.

After local pairing consent, use only the configured daemon's `0600`,
same-UID state/config file for the shared `gateway_ws_token`. Verify the
opened file is a regular file owned by the current UID with the required
permissions; do not follow symlinks or redirects on this path. Use the token
once to connect as operator with the consented signed device on literal
loopback, issue a device-bound setup code for the requested scopes, and
close the shared-token connection. Redeem the code with that same key and
persist the returned device token in the vault before saving the profile
row or declaring pairing complete. Discard the bootstrap material, never persist or log it, and use
only the device token on subsequent connects. Loopback and port-forwards
do not silently approve pairing. If the local file is absent or unreadable,
show `metiq devices approve <id>` and wait for the pairing event; do not
search other profiles' files or fall back to weaker authentication.

Remote profiles never read or use the local shared token. Use an existing
authorized operator or a single-use `device.pair.code` setup code (ten
minutes, at most the authorized selected scopes). Pairing or transport trust
is not authorization; use only the role and scopes reported by `hello-ok`.
A locked vault is not a missing key and must never trigger replacement.
Remote profiles, even forwarded endpoints used as remote, never offer managed
onboarding or local-file import. Show partial pairing and recovery status;
never automatically redeem a possibly consumed code.

The planned DD3 setup handoff (W2.1, wizard W8.2) uses an inherited private
pipe for the setup endpoint/token and then the normal endpoint or startup
failure. Keep secrets out of argv, environment, stdout and logs. Closing the
pipe shuts down the temporary child gracefully. The wizard uses the same
`setup.*` RPCs as the CLI and does not independently write configuration.
After activation, use the normal gateway and explicit local trust flow. Only
one managed local instance is allowed per OS user.

## Launch, reconcile and generation fences

- At launch load non-secret profiles and select the requested profile, or
  offer local setup if none exists. After trust and credential checks, dial
  and subscribe before loading sessions, history or approvals. Keep
  disconnected, loading, permission-denied, unsupported and locked distinct.
- DD1 plans an application registry with one context per activated profile,
  shared by its windows, with one operator subscription and a separate
  role-bound connection for enabled node adapters. Auto-connect only the
  last selected profile; activating another leaves existing contexts intact.
  Explicit Disconnect closes that context and pauses its outbox. Retry
  transport failures with capped exponential backoff and no attempt limit;
  OS network-change events reset it. Trust, auth and protocol failures need
  explicit recovery.
- Windows own their route, daemon/agent/session selection and presentation
  epoch. Transport callbacks must match `(profile ID, connection owner,
  socket generation)`; detail reads, confirmations and navigation also
  match `(window ID, selection epoch, resource ID)` before mutation or
  submission. Advance the epoch on selection change or invalidation. A
  receipt can update its own durable outbox row, never another draft or
  window. Generations and presentation epochs are not durable identities.
- Under planned role ceilings (W3.6), role or policy changes close affected
  sockets. Drop old grants and protected live projections; reauthenticate
  and recompute availability before reads or draining sends. Authoritative
  revocation or authenticated identity mismatch purges the affected cache.
- An outbound mutation with an unknown outcome is not safe to retry. New
  connection admission and authoritative reads, not a delayed old callback,
  recover state. On disconnect a nonterminal preview becomes interrupted;
  replace or reconcile it from history under the current fence.
- Subscribe to `exec.approval.requested` and `exec.approval.resolved`, then
  call `exec.approval.list {}` on launch, reconnect and restart. Replace the
  local list from the daemon. Events are invalidations, not rows or grants;
  when a matching event overlaps the list read, mark it dirty and re-read
  after that buffered batch. Invalidate the displayed list on loss of the
  subscription. Dedupe projected rows by daemon-issued ID.
- Resolve only a currently listed, unexpired ID with an advertised decision
  after explicit user action. An old notification may reopen the approval
  view, never resolve. If the action is no longer current, refresh without
  sending it. If the action races a resolution or expiry, or the reply is
  indeterminate, refresh rather than claim success or replay. Approvals stay
  daemon-side (subject to normal expiry and policy) when no client is
  connected. Client shutdown or restart is not an approval decision.

## Offline projections and writes (DD4, planned W6.1–W6.4)

- Use SQLite with SQLCipher whole-file encryption (including WAL/journal),
  one serial writer off the UI thread, and immutable UI projections. Require
  the pinned SQLite minimum and a working cipher at open; never fall back
  to plaintext. Use a separate random OS-vault key and private database per
  `(profile ID, credential ref, actual gateway device ID, role)`. Open only
  with an unlocked vault and prior authenticated initialization. Removal,
  replacement, authoritative revocation or identity mismatch closes and
  purges the cache and stops sends; ordinary disconnect does not.
- Offer per-binding opt-in during pairing, preselected only for a
  desktop-managed local instance. Explain that offline data cannot reflect
  revocations not yet learned. Cache bounded display-safe snapshots only;
  never persist grants, approvals, questions, reasoning, tool output,
  credentials or references, auth URLs, artifacts, attachment bytes, or
  incognito data. History and durable sends require a positive session
  cache decision (W4.3); missing policy means online-only.
- Label cached data **Saved / Offline**. Subscribe and buffer before fresh
  reads; coalesce invalidations per query with one read and one dirty bit.
  Use history deltas only with a matching checkpoint and advertised support;
  keep old pages separate, replace on full/legacy, and reset on stale older
  cursors, deletion, branch change or lost access. Reconcile by identity,
  not text. Overflow requires a fresh subscription and snapshot.
- Queue text only for known eligible local sessions, clearing the draft
  only after commit. Drain FIFO with at most one in flight per binding
  after auth and session reconciliation; wait for a busy target via
  terminal push and history refresh or reconnect snapshot, not timers.
  Commit `sending` before writing. Accepted receipts acknowledge admission,
  definitive rejection fails the row, and uncertain delivery or restart
  while `sending` makes it ambiguous. Only proof of no write permits
  requeueing. Reconcile ambiguity via planned `chat.submitStatus` (W4.2)
  and positive transcript identity; never replay on missing status. An
  unresolved row blocks later sends to its session, not other sessions.
  Dismiss or copy to draft with a duplicate warning; a new send requires
  user action and a new ID. Vault/disk failure preserves the draft. Pause
  drain and settle in-flight work before a user-requested daemon restart.
- Save at most one pending edit per config document or task. Use cached
  schemas for eligible fields only. After fresh reads, require explicit
  review before submitting planned `config.desktopPatch` with `baseHash`
  (W3.2) or `tasks.update` with `expected_revision` (W3.4). Combine config
  changes into one patch. Stale bases conflict; sensitive, managed or
  removed fields fail with `schema_changed`. On indeterminate submission,
  read back: applied only if every touched value matches, otherwise conflict.
  Secrets, approvals, questions, abort, attachments, targeted steering,
  installs, deletions and service actions are online-only. Legacy sends and
  other mutations retain the no-replay rule.

## Dedicated streams and embedded content

The planned terminal (W9.9) and talk (W9.11) use dedicated connections, not
the operator subscription's socket. Close the streams with their owners
and do not auto-replay interactive input. Native code alone holds gateway
credentials and performs gateway calls; see the
[component policy](desktop-component-policy.md) for web view isolation.

## Background versus explicit Quit

Window close hides the UI; it does not disconnect. Keep operator
subscriptions and the node connection while the app is active in the
background. Linux uses a GApplication hold and the background portal where
available; macOS uses the LSUIElement status item. Lack of a tray does not
prevent normal window activation or notifications. Background operation
does not grant capture consent.

Explicit Quit stops new work and notifications, disables UI callbacks,
and drains pending cache commits. It never stops a managed daemon or
resolves its approvals. Preserve this ordering for each active context:

1. Cancel each admitted, still-running local node capture. Await adapter
   completion, release its resources, and suppress late success/progress.
   A capture whose adapter already produced a terminal outcome does not
   get a second result. For each cancelled capture, report
   `node.invoke.result {node_id,run_id,status:"cancelled",error:"cancelled"}`
   on its original node connection; do not use the cancelled adapter's
   cancellation token for the report. Await the matching successful receipt
   before closing a healthy connection. If the connection is already lost,
   the report is rejected, or shutdown fails, surface unconfirmed delivery;
   do not pretend the daemon has a result or replay it on another connection.
2. Leave pending approvals untouched. Stop local preview work. A daemon-owned
   run is not implicitly aborted by Quit (an explicit user abort is a
   separate action); its local preview was not proof of completion.
3. Close the operator, node and any dedicated stream connections. Wait for
   the client owners to reach their
   closed state and drain local operations before exiting. A deadline can
   fail shutdown and force cleanup, but cannot certify cancellation or a
   successful close. No sleeps, polling or timeout-as-completion.

The shared capture trace begins at a synthetic admitted adapter boundary.
It verifies cancellation reporting and close ordering, not actual permission
UI, Nostr invocation delivery, device hardware, or the eventual platform
Quit handlers. Native app integration remains in 7.1/7.2; node runtime and
capability delivery remain in 7.4.
