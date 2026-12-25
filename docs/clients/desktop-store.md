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
or beyond the 100 MiB snapshot-body budget, least recently read first. The
budget is for retained payload, not filesystem usage (SQLite can reuse free
pages, and WAL is separate). Acknowledged rows with cleared payload are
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

Tests use isolated vaults, a real SQLite page cap for `SQLITE_FULL`, and
scan raw database and live WAL bytes after known data has been committed.
These tests do not qualify live gateway policy or native GUI workflows.
