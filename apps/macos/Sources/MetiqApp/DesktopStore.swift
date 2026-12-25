import CryptoKit
import Foundation
import GRDB
import MetiqKit
import Security

struct DesktopCacheNamespace: Equatable, Sendable {
    let profile: UUID
    let credential: UUID
    let device: String
    let role: String

    var valid: Bool { !device.isEmpty && (role == "operator" || role == "node") }
    var slot: String {
        let binding = [profile.uuidString.lowercased(), credential.uuidString.lowercased(), device, role]
            .map { "\($0.utf8.count):\($0)" }.joined()
        return SHA256.hash(data: Data(binding.utf8)).map { String(format: "%02x", $0) }.joined()
    }
}

protocol DesktopCacheVault: Sendable {
    func desktopCacheKey(_ namespace: String) async throws -> Data?
    func createDesktopCacheKey(_ namespace: String, key: Data) async throws
    func deleteDesktopCacheKey(_ namespace: String) async throws
}

extension KeychainDeviceVault: DesktopCacheVault {}

/// One owner per namespace. The owner supplies the authenticated binding, not a selected user.
actor DesktopStore {
    enum Failure: Error { case policy, locked, cipherUnavailable, schema, closed }
    enum SnapshotKind: String, Sendable { case sessions, history, tasks, config, configSchema, agents }
    enum PurgeReason { case removal, replacement, revocation, identityMismatch }

    private let namespace: DesktopCacheNamespace
    private let vault: any DesktopCacheVault
    private let directory: URL
    private var queue: DatabaseQueue?
    private let retentionBytes: Int64

    private init(_ namespace: DesktopCacheNamespace, _ vault: any DesktopCacheVault,
                 _ directory: URL, _ queue: DatabaseQueue, _ retentionBytes: Int64) {
        self.namespace = namespace
        self.vault = vault
        self.directory = directory
        self.queue = queue
        self.retentionBytes = retentionBytes
    }

    /// A nil authenticated binding is an offline reopen, never permission to initialize.
    static func open(root: URL, namespace: DesktopCacheNamespace, authenticated: DesktopCacheNamespace?,
                     enabled: Bool, vault: any DesktopCacheVault, maxPages: Int? = nil,
                     retentionBytes: Int64 = 100 * 1024 * 1024) async throws -> DesktopStore {
        guard enabled, namespace.valid, authenticated == nil || authenticated == namespace else { throw Failure.policy }
        try await DatabaseQueue().read { try checkCipher($0) }
        let fm = FileManager.default
        let directory = root.appending(path: namespace.slot, directoryHint: .isDirectory)
        let database = directory.appending(path: "cache.db")
        let exists = fm.fileExists(atPath: database.path)
        var key: Data
        if let existing = try await vault.desktopCacheKey(namespace.slot) {
            guard exists, existing.count == 32 else { throw Failure.locked }
            key = existing
        } else {
            guard !exists, authenticated != nil else { throw Failure.locked }
            try fm.createDirectory(at: directory, withIntermediateDirectories: true,
                                   attributes: [.posixPermissions: 0o700])
            var cacheDirectory = directory
            var values = URLResourceValues()
            values.isExcludedFromBackup = true
            try cacheDirectory.setResourceValues(values)
            key = Data(count: 32)
            let status = key.withUnsafeMutableBytes { SecRandomCopyBytes(kSecRandomDefault, $0.count, $0.baseAddress!) }
            guard status == errSecSuccess else { throw Failure.locked }
            try await vault.createDesktopCacheKey(namespace.slot, key: key)
        }
        let raw = "x'" + key.map { String(format: "%02x", $0) }.joined() + "'"
        key.resetBytes(in: 0..<key.count)
        var config = Configuration()
        config.prepareDatabase { db in
            try db.usePassphrase(raw)
            _ = try Int.fetchOne(db, sql: "SELECT count(*) FROM sqlite_master")
            try db.execute(sql: "PRAGMA temp_store=MEMORY; PRAGMA foreign_keys=ON; PRAGMA synchronous=FULL")
            guard try String.fetchOne(db, sql: "PRAGMA journal_mode=WAL") == "wal" else { throw Failure.schema }
        }
        let queue = try DatabaseQueue(path: database.path, configuration: config)
        try await queue.write { db in
            let version = try Int.fetchOne(db, sql: "PRAGMA user_version")
            if version == 0 && !exists { try db.execute(sql: schema) }
            else if version != 1 { throw Failure.schema }
            if let maxPages, maxPages > 0 { try db.execute(sql: "PRAGMA max_page_count=\(maxPages)") }
        }
        return DesktopStore(namespace, vault, directory, queue, retentionBytes)
    }

    private static func checkCipher(_ db: Database) throws {
        func version(_ value: String?) -> [Int] {
            value?.split(separator: " ").first?.split(separator: ".").compactMap { Int($0) } ?? []
        }
        let cipher = version(try String.fetchOne(db, sql: "PRAGMA cipher_version"))
        let sqlite = version(try String.fetchOne(db, sql: "SELECT sqlite_version()"))
        guard cipher.count == 3, sqlite.count == 3,
              !cipher.lexicographicallyPrecedes([4, 14, 0]),
              !sqlite.lexicographicallyPrecedes([3, 51, 3]) else { throw Failure.cipherUnavailable }
    }

    func close() throws {
        try queue?.close()
        queue = nil
    }

    func purge(_ reason: PurgeReason) async throws {
        try close()
        try await Self.purge(directory: directory, namespace: namespace, vault: vault)
    }

    /// Also supports removal of an offline/locked namespace without opening its database.
    static func purge(root: URL, namespace: DesktopCacheNamespace, vault: any DesktopCacheVault,
                      reason: PurgeReason) async throws {
        guard namespace.valid else { throw Failure.policy }
        try await purge(directory: root.appending(path: namespace.slot), namespace: namespace, vault: vault)
    }

    private static func purge(directory: URL, namespace: DesktopCacheNamespace,
                              vault: any DesktopCacheVault) async throws {
        do { try FileManager.default.removeItem(at: directory) }
        catch let error as CocoaError where error.code == .fileNoSuchFile {}
        try await vault.deleteDesktopCacheKey(namespace.slot)
    }

    /// Commit the local text row only; admission, replay and reconciliation belong to W6.3.
    func enqueueText(for binding: DesktopCacheNamespace, sessionLookup: String, bodyJSON: String,
                     incognito: Bool, cacheAllowed: Bool, now: Int64) async throws -> UUID {
        guard binding == namespace, !incognito, cacheAllowed, !sessionLookup.isEmpty, now >= 0 else {
            throw Failure.policy
        }
        guard try await vault.desktopCacheKey(namespace.slot)?.count == 32 else { throw Failure.locked }
        guard let queue else { throw Failure.closed }
        let id = UUID()
        try await queue.write { db in
            try db.execute(sql: """
                INSERT INTO outbox(message_id,session_lookup,body,created_ms,updated_ms)
                VALUES (?,?,?,?,?)
                """, arguments: [id.uuidString, sessionLookup, bodyJSON, now, now])
        }
        return id
    }

    func outboxRows() async throws -> [DesktopOutbox.Row] {
        guard let queue else { throw Failure.closed }
        return try await queue.read { db in
            try Row.fetchAll(db, sql: """
                SELECT message_id,session_lookup,body,state FROM outbox
                WHERE state != 'acknowledged' ORDER BY ordinal
                """).map { row in
                guard let state = DesktopOutbox.State(rawValue: row["state"]) else { throw Failure.schema }
                return DesktopOutbox.Row(id: row["message_id"], session: row["session_lookup"],
                                         body: row["body"], state: state)
            }
        }
    }

    func advanceOutbox(_ row: DesktopOutbox.Row, to next: DesktopOutbox.State,
                       receipt: String? = nil, failureCode: String? = nil, now: Int64) async throws -> Bool {
        guard row.state.permits(next) else { throw Failure.policy }
        guard let queue else { throw Failure.closed }
        return try await queue.write { db in
            try db.execute(sql: """
                UPDATE outbox SET state=?,receipt=?,failure_code=?,updated_ms=?
                WHERE message_id=? AND state=? AND body=?
                """, arguments: [next.rawValue, receipt, failureCode, now, row.id, row.state.rawValue, row.body])
            return db.changesCount == 1
        }
    }

    func outboxTrackedSessions() async throws -> [String] {
        guard let queue else { throw Failure.closed }
        return try await queue.read { db in
            try String.fetchAll(db, sql: """
                SELECT DISTINCT session_lookup FROM outbox WHERE body IS NOT NULL AND state!='failed'
                ORDER BY session_lookup
                """)
        }
    }

    func reconcileOutboxTranscript(session: String, ids: [String], now: Int64) async throws {
        guard let queue else { throw Failure.closed }
        try await queue.write { db in
            for id in ids {
                guard let uuid = UUID(uuidString: id), uuid.uuidString.lowercased() == id else { continue }
                try db.execute(sql: """
                    UPDATE outbox SET body=NULL,state='acknowledged',updated_ms=?
                    WHERE session_lookup=? AND message_id=? AND body IS NOT NULL
                        AND state IN ('ambiguous','sending','acknowledged')
                    """, arguments: [now, session, uuid.uuidString])
            }
            try Self.prune(db, now: now)
        }
    }

    func editQueuedOutbox(id: String, text: String, now: Int64) async throws -> Bool {
        guard !text.isEmpty, text.utf8.count <= 16_384 else { throw Failure.policy }
        guard let queue else { throw Failure.closed }
        return try await queue.write { db in
            try db.execute(sql: """
                UPDATE outbox SET body=json_set(body,'$.text',?),updated_ms=?
                WHERE message_id=? AND state='queued'
                """, arguments: [text, now, id])
            return db.changesCount == 1
        }
    }

    func discardOutbox(id: String) async throws -> Bool {
        guard let queue else { throw Failure.closed }
        return try await queue.write { db in
            try db.execute(sql: "DELETE FROM outbox WHERE message_id=? AND state IN ('queued','ambiguous','failed')",
                           arguments: [id])
            return db.changesCount == 1
        }
    }

    func saveSnapshot(for binding: DesktopCacheNamespace, kind: SnapshotKind, lookup: String,
                      displayJSON: String, incognito: Bool, cacheAllowed: Bool, now: Int64) async throws {
        guard binding == namespace, !incognito, now >= 0, kind != .history || (cacheAllowed && !lookup.isEmpty) else { throw Failure.policy }
        guard let queue else { throw Failure.closed }
        let key = kind == .history ? lookup : ""
        try await queue.writeWithoutTransaction { [directory, retentionBytes] db in
            try db.inTransaction {
                try db.execute(sql: """
                INSERT INTO snapshot VALUES (?,?,?,?,?,?)
                ON CONFLICT(kind,lookup) DO UPDATE SET body=excluded.body,
                    fetched_ms=excluded.fetched_ms,last_read_ms=excluded.last_read_ms
                """, arguments: [kind.rawValue, key, UUID().uuidString, displayJSON, now, now])
                try Self.prune(db, now: now)
                return .commit
            }
            try Self.pruneDisk(db, directory: directory, limit: retentionBytes)
        }
    }

    func snapshot(for binding: DesktopCacheNamespace, kind: SnapshotKind, lookup: String,
                  incognito: Bool, cacheAllowed: Bool, now: Int64) async throws -> String? {
        guard binding == namespace, !incognito, now >= 0, kind != .history || (cacheAllowed && !lookup.isEmpty) else { throw Failure.policy }
        guard let queue else { throw Failure.closed }
        let key = kind == .history ? lookup : ""
        return try await queue.writeWithoutTransaction { [directory, retentionBytes] db in
            try db.inTransaction {
                try Self.prune(db, now: now)
                try db.execute(sql: "UPDATE snapshot SET last_read_ms=? WHERE kind=? AND lookup=?",
                               arguments: [now, kind.rawValue, key])
                return .commit
            }
            try Self.pruneDisk(db, directory: directory, limit: retentionBytes)
            return try String.fetchOne(db, sql: "SELECT body FROM snapshot WHERE kind=? AND lookup=?",
                                       arguments: [kind.rawValue, key])
        }
    }

    func pendingEditTransaction<T: Sendable>(for binding: DesktopCacheNamespace,
        _ body: @escaping @Sendable (Database) throws -> T) async throws -> T {
        guard binding == namespace else { throw Failure.policy }
        guard try await vault.desktopCacheKey(namespace.slot)?.count == 32 else { throw Failure.locked }
        guard let queue else { throw Failure.closed }
        return try await queue.write(body)
    }

    func removeHistory(for binding: DesktopCacheNamespace, session: String) async throws {
        guard binding == namespace, !session.isEmpty else { throw Failure.policy }
        guard let queue else { throw Failure.closed }
        try await queue.write { db in
            try db.execute(sql: "DELETE FROM snapshot WHERE kind='history' AND lookup=?", arguments: [session])
        }
    }

    private static func pruneDisk(_ db: Database, directory: URL, limit: Int64) throws {
        func overBudget() throws -> Bool {
            var bytes: Int64 = 0
            for name in ["cache.db", "cache.db-wal", "cache.db-shm"] {
                do {
                    let attributes = try FileManager.default.attributesOfItem(atPath: directory.appending(path: name).path)
                    bytes += (attributes[.size] as? NSNumber)?.int64Value ?? 0
                } catch let error as NSError where name != "cache.db" && error.domain == NSCocoaErrorDomain &&
                    error.code == NSFileReadNoSuchFileError { continue }
            }
            return bytes > limit
        }
        guard try overBudget() else { return }
        try db.checkpoint(.truncate)
        while try overBudget() {
            try db.execute(sql: "VACUUM")
            try db.checkpoint(.truncate)
            guard try overBudget() else { return }
            try db.execute(sql: "DELETE FROM snapshot WHERE row_id=(SELECT row_id FROM snapshot ORDER BY last_read_ms, row_id LIMIT 1)")
            if db.changesCount == 0 { return }
        }
    }

    private static func prune(_ db: Database, now: Int64) throws {
        try db.execute(sql: """
            DELETE FROM snapshot WHERE last_read_ms <= ?;
            DELETE FROM outbox WHERE state='acknowledged' AND body IS NULL AND updated_ms <= ?;
            """, arguments: [now - 30 * 86_400_000, now - 7 * 86_400_000])
    }
}

private let schema = """
    CREATE TABLE snapshot (
        kind TEXT NOT NULL CHECK(kind IN ('sessions','history','tasks','config','configSchema','agents')),
        lookup TEXT NOT NULL, row_id TEXT NOT NULL PRIMARY KEY, body TEXT NOT NULL CHECK(json_valid(body)),
        fetched_ms INTEGER NOT NULL, last_read_ms INTEGER NOT NULL, UNIQUE(kind,lookup),
        CHECK(COALESCE(json_type(body,'$.source') IS NOT NULL AND json_type(body,'$.projection') IS NOT NULL
          AND CASE kind
            WHEN 'history' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=500
            WHEN 'sessions' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=100
            WHEN 'tasks' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=500
            ELSE 1 END,0)));
    CREATE TABLE outbox (
        ordinal INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT NOT NULL UNIQUE, session_lookup TEXT NOT NULL,
        body TEXT CHECK(body IS NULL OR json_valid(body)),
        state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','sending','acknowledged','failed','ambiguous')),
        created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, receipt TEXT, failure_code TEXT,
        CHECK(body IS NULL AND state='acknowledged' OR COALESCE(
            json_type(body,'$.text')='text' AND length(CAST(json_extract(body,'$.text') AS BLOB))
            BETWEEN 1 AND 16384,0)));
    CREATE TRIGGER unresolved_outbox_limit BEFORE INSERT ON outbox
        WHEN NEW.state!='acknowledged' AND (SELECT count(*) FROM outbox WHERE state!='acknowledged')>=100
        BEGIN SELECT raise(ABORT, 'outbox capacity reached'); END;
    CREATE TABLE pending_edit (
        row_id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('config','task')),
        target_lookup TEXT NOT NULL, body TEXT NOT NULL CHECK(json_valid(body)),
        state TEXT NOT NULL DEFAULT 'draft' CHECK(state IN ('draft','submitting','applied','conflict','failed')),
        created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, failure_code TEXT, UNIQUE(kind,target_lookup));
    CREATE TABLE local_pref (key TEXT NOT NULL PRIMARY KEY, value TEXT NOT NULL);
    PRAGMA user_version=1;
    """
