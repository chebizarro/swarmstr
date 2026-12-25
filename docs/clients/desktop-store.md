# Desktop cache storage (W6.1)

The native stores use SQLCipher Community Edition, not the platform's plain
SQLite. The minimum is **SQLCipher 4.14.0 and SQLite 3.51.3**: [SQLCipher
4.13.0](https://github.com/sqlcipher/sqlcipher/blob/v4.13.0/VERSION) embedded
SQLite 3.51.2, and [4.14.0](https://www.zetetic.net/blog/2026/03/17/sqlcipher-4.14.0-release/)
is the first SQLCipher release with the [SQLite WAL-reset fix](https://sqlite.org/wal.html#the_wal_reset_bug).
The runtime checks both values on an in-memory connection before touching
a cache. Missing ciphers, older engines, invalid keys and unreadable files
do not fall back to plaintext or reset an existing database.

## Packaging

- **Linux:** Use pkg-config's `sqlcipher` when its actual runtime passes the
  configure-time check. The native pkg-config version may report the SQLite
  baseline, not the cipher version. An older/missing library or a cross build
  that cannot run the probe uses the SHA-256-pinned Meson wrap. It builds the
  upstream amalgamation with OpenSSL's `libcrypto`; the fallback hides its
  SQLite symbols to avoid interposing on SQLite used elsewhere in the process.
  CI installs `libsqlcipher-dev`, `libssl-dev`, Tcl and the existing compiler
  and build tools. The key is a binary Secret Service item.
- **macOS:** Use [Zetetic's GRDB fork](https://github.com/sqlcipher/GRDB.swift)
  at 7.12.1, with the official [SQLCipher SwiftPM
  binary](https://github.com/sqlcipher/SQLCipher.swift) pinned separately to
  4.14.0. GRDB's regular SwiftPM product links plain SQLite; it is not a
  substitute. Swift 6.1 or later is required. The app builder embeds the
  selected SQLCipher framework; the OS key is a non-syncing, when-unlocked,
  this-device-only Data Protection Keychain item. The namespace directory is
  excluded from backup.
- **Windows:** Use [`Microsoft.Data.Sqlite.Core` and an explicit provider](https://learn.microsoft.com/en-us/dotnet/standard/data/sqlite/custom-versions)
  — not the default SQLite bundle or the older `bundle_e_sqlcipher`.
  `SQLitePCLRaw.provider.sqlcipher` binds the matching native
  `sqlcipher.dll` built from the checksum-pinned Community Edition source,
  statically linked to MSYS2's architecture-matched OpenSSL. Build the
  amalgamation with `apps/windows/prepare-sqlcipher.sh`, then the DLL with
  `apps/windows/build-sqlcipher.ps1`. The project copies the RID-matched DLL
  into build/publish output. Put desktop state beneath the user's
  non-roaming local app-data directory: DPAPI protects the namespace key in
  current-user scope. No commercial SQLCipher package or license key is needed.

## Ownership and storage boundary

The serialized, non-UI store owner supplies the trusted tuple (profile ID,
credential reference, authenticated gateway device ID, role) and per-binding
enablement. The directory and key slot use SHA-256 of the length-framed tuple,
not an endpoint or a selected gateway user. Only successful authenticated
initialization can create a namespace; offline reopen requires its existing
database and matching OS-vault key. No grant is persisted. The owner closes
and purges the old tuple on profile removal, device replacement, authoritative
revocation or authenticated identity mismatch. Ordinary disconnect does not
purge it. If the key deletion fails while the vault is unavailable, ciphertext
has already been removed; retry key deletion with the closed-binding purge
operation. Offline data may not reflect revocation the app has not learned.

Schema version 1 has `snapshot`, `outbox`, `pending_edit`, and `local_pref`.
The body of a snapshot is `{source, projection, checkpoint?}`. The sessions,
history and tasks projections are arrays capped at 100, 500 per session and
500 entries, respectively. Non-history kinds have one row per namespace.
Reads refresh recency; reads and writes evict snapshots unused for 30 days
or when the per-binding database, WAL and SHM files together exceed 100 MiB,
least recently read first. The serial store owner checkpoints and truncates
WAL before eviction, compacts the database to reclaim free pages, and checks
actual file lengths again. Only snapshots are evicted for space: if drafts,
outbox, pending edits and database overhead alone exceed the budget, they
are retained. Acknowledged rows with cleared payload are
removed seven days after their update. Outbox inserts are limited to 100
unresolved rows with at most 16 KiB of UTF-8 text each; they are not evicted to
make room. A failed commit must not clear the composer.

This layer receives display-safe, already redacted projections. It does not
discover session cache policy, process relay events, apply offline edits or
admit a run. A positive policy is required to store/read history and queue
text, and incognito is always refused. The caller must filter individual
entries in aggregate projections. W6.2 owns projecting read models; W6.3
owns delivery, expected-state transitions and clearing reconciled payload;
W6.4 owns pending-edit merge and sensitive-path screening. No cache API
writes command credentials, attachments or draft preferences.

## Saved sessions and history (W6.2)

The chat views load the previous binding's saved session list before the
first live read. Opening an eligible session displays its saved transcript
while the live view catches up. Both are marked **Saved / Offline**. The
operator subscription is established before live reads; a push received
while a query is running marks it dirty and schedules one follow-up.
A gateway with no relevant advertised events is unsupported for live
projections; the client does not bypass subscription with one-off session or
history reads, and it does not drain the outbox.

Only positively cacheable sessions are written to the session projection.
Saved transcript rows carry display text and role only, not live previews,
run state, tool data, attachments or transcript metadata. History that is no
longer cacheable has its saved projection removed.
An unavailable or unreadable projection is not a successful empty read. The
outbox can queue cold-start offline text only after reopening the same
binding's encrypted store and finding a positively cacheable saved session
and transcript. Dispatch still needs live grants and reconciliation.

The live history model owns its newest `deltaCursor` and `stateRevision`.
It uses them together only with the same session and advertised delta
support. A saved display projection is not a live checkpoint: the first
live history read is full. Backward pagination sends only `beforeCursor`
and keeps those pages separate from the newest checkpoint and saved tail.
A stale page boundary restarts from a latest full read.

## Binding lifecycle and the composer (W6.3)

The native lifecycle modules are `desktop-storage-lifecycle.c`,
`DesktopStorageLifecycle.swift`, and `DesktopStorageLifecycle.cs`. Their
settings are app-local and keyed by profile ID **and** credential reference;
no setting or grant is written into the gateway trust record. Manual pairing
starts unselected. Managed onboarding may record an association for the
exact local binding (`ManagedService` in GTK metadata and the corresponding
native lifecycle metadata elsewhere); only that association supplies the
managed-local default. An explicit choice overrides the default. Changing
transport or seeing a loopback address is not evidence of management.

The connection owner passes the device ID used on the authenticated
operator socket, not a UI selection or a freshly read key that might differ
from the one that signed the connection. The lifecycle opens the namespace
for that binding, preserves it across ordinary disconnects, and purges it
on disable. A different authenticated device never adopts an old outbox.
Use the same owner for saved projections; a transient disconnect is not
permission to initialize a new database. The gateway can decline storage
per session regardless of the profile preference.

The context rechecks current session policy and the absence of an active
run against `chat.history` before draining an eligible session. A terminal
event prompts another reconciliation. Only `chat.submit` may dispatch an
outbox row; the existing `agent` path is online-only when storage is off,
the receipt methods are missing, or no positive policy is available for the
session. An unresolved send is not converted into a legacy send. An
ambiguous row may settle from `chat.submitStatus` or by matching a user
transcript entry's `clientMessageId`; text is never used as correlation.

The macOS standalone-daemon smoke is selected by setting
`METIQ_MACOS_OUTBOX_SMOKE=1` together with `METIQ_MACOS_APP_SMOKE` (absolute
path to the built `MetiqApp`) and `METIQ_CONFORMANCE_DAEMON` (absolute path
to the built `metiqd`), then running
`go test -count=1 -v -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd`.
The harness provisions a disposable paired identity and session and uses an
in-memory cache vault; it does not open the login Keychain.

## Pending edits (W6.4)

Drafts use the same enabled, unlocked binding as the outbox. Config has one
row per binding; tasks have one row per task ID. A merge keeps the row ID,
original base and each field's first original value. The caller supplies the
cached typed schema and display-safe originals; no sensitive or uneditable
config field can be added. A draft based on a different revision requires a
new review, not an implicit rebase.

Explicit submission checks that the reviewed draft is still current and
commits `submitting` before dispatch. Config sends one `config.desktopPatch`
with `restart: "defer"`; a task sends `tasks.update` with its expected revision.
A structured precondition rejection yields `conflict`. Config validation also
reads the fresh schema; changed fields yield `failed: schema_changed`, with
`invalid_fields` naming the affected paths and their values removed from the
row. Remaining assignments can be reviewed again against a fresh base. The
row remains `submitting` if delivery is indeterminate. Reconnect/Refresh may
call reconciliation, which reads `config.desktopGet` or `tasks.get` and compares
only touched values. An unavailable read leaves the row unresolved; no path
replays the mutation. Review, rebase choices and dismissal UI belong to W7.7.

The macOS live fixture above also submits a task edit, discards its successful
reply at the persistence boundary, reconnects to reconcile by value, and
verifies that reusing the stale task revision conflicts.

Tests use isolated vaults, a real SQLite page cap for `SQLITE_FULL`, and
scan raw database and live WAL bytes after known data has been committed.
These tests do not qualify live gateway policy or native GUI workflows.
