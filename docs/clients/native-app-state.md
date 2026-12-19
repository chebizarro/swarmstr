# Native app state and lifecycle (7.3)

This contract applies to the GTK and macOS apps. It extends the
[gateway v4 client contract](../protocols/gateway-v4-client-contract.md).
The app owns daemon profiles, the selected session, ephemeral run previews,
the currently displayed pending approval IDs, and local node consent. The
daemon owns run and approval state. V1 does not persist a transcript cache,
approval rows, run previews, or grants from a previous connection.

## Daemon profiles and first-run trust (D8)

Store one record per daemon and trust binding using the
[v1 profile schema](../protocols/schema/gateway-v4/native-profile.schema.json).
The only fields are integer `schema_version:1`, lowercase UUID `id`, a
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
| `fips` | Plain WS to the expected peer's derived FIPS IPv6 address. Require the canonical lowercase server `npub` in `peer_pubkey`. Validate its checksum and the endpoint's address against the expected derivation before sending credentials, require the host FIPS transport, and disable proxies and redirects. No TLS pin and no gateway authority from the FIPS identity alone. |
| `relay-chat` | WSS relay endpoint plus the expected daemon Nostr `npub` in `peer_pubkey`. Validate the key and authenticated sender using the relay-chat protocol. Relay TLS authenticates the relay, not the daemon. Never use gateway credentials on the relay. |

Endpoint strings are configuration, not arbitrary URLs: v1 allows a host
with optional numeric port and a simple path. Userinfo, query strings and
fragments are not allowed. Profile validation is structural; it does not
prove a valid dialing port, an npub checksum, endpoint reachability or
authorization. Validate all consumed trust data before use, not just on save.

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
persist the returned device token in the vault before declaring pairing
complete. Discard the bootstrap material, never persist or log it, and use
only the device token on subsequent connects. Loopback and port-forwards
do not silently approve pairing. If the local file is absent or unreadable,
show `metiq devices approve <id>` and wait for the pairing event; do not
search other profiles' files or fall back to weaker authentication.

Remote profiles never read or use the local shared token. Use an existing
authorized operator or a single-use `device.pair.code` setup code (ten
minutes, at most the authorized selected scopes). Pairing or transport trust
is not authorization; use only the role and scopes reported by `hello-ok`.
A locked vault is not a missing key and must never trigger replacement.

## Launch, reconcile and generation fences

- At launch load non-secret profiles and select the requested profile, or
  offer local setup if none exists. After trust and credential checks, dial
  and subscribe before loading sessions, history or approvals. Keep
  disconnected, loading, permission-denied, unsupported and locked distinct.
- A connection generation owns its waiters, subscriptions and queued
  callbacks. The app additionally owns a selection epoch. Advance it before
  changing endpoint, profile or session and when invalidating a connection.
  Cancel old local work and compare both owner/generation and selection
  epoch at the point of UI mutation. Reconnecting to the same endpoint or
  reselecting the same session does not make old work current. A fresh app
  instance owns a new epoch namespace; never persist/reuse a generation,
  queued action or approval grant. A C generation number is scoped to its
  owning client, not globally unique. Use the owner and generation together.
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

## Background versus explicit Quit

Window close hides the UI; it does not disconnect. Keep operator
subscriptions and the node connection while the app is active in the
background. Linux uses a GApplication hold and the background portal where
available; macOS uses the LSUIElement status item. Lack of a tray does not
prevent normal window activation or notifications. Background operation
does not grant capture consent.

Explicit Quit stops admitting new work and disables UI callbacks. In order:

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
3. Close both connections and wait for the client owners to reach their
   closed state and drain local operations before exiting. A deadline can
   fail shutdown and force cleanup, but cannot certify cancellation or a
   successful close. No sleeps, polling or timeout-as-completion.

The shared capture trace begins at a synthetic admitted adapter boundary.
It verifies cancellation reporting and close ordering, not actual permission
UI, Nostr invocation delivery, device hardware, or the eventual platform
Quit handlers. Native app integration remains in 7.1/7.2; node runtime and
capability delivery remain in 7.4.
