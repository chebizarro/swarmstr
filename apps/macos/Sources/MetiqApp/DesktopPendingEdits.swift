import Foundation
import GRDB
import MetiqKit

/// Owned by one offline-storage lifecycle. Reads and edits never dispatch RPCs.
actor DesktopPendingEdits {
    enum Target: Hashable, Sendable {
        case config, task(String)
        var kind: String { self == .config ? "config" : "task" }
        var lookup: String { if case .task(let id) = self { id } else { "config" } }
        var baseKey: String { self == .config ? "baseHash" : "expected_revision" }
        var resource: String { self == .config ? "config" : "task:" + lookup }
    }
    enum State: String, Sendable { case draft, submitting, applied, conflict, failed }
    enum Failure: Error { case invalidEdit, staleDraft, busy, missing, invalidReply }
    struct Edit: Identifiable, Sendable {
        var assignments: [String: JSONValue] { DesktopPendingEdits.assignments(self) }
        let id: String
        let target: Target
        let body: JSONValue
        let state: State
        let failureCode: String?
    }
    struct Outcome: Sendable {
        let state: State
        var restartPending = false
    }
    typealias RPC = @Sendable (String, JSONValue) async throws -> JSONValue?

    private let binding: DesktopCacheNamespace
    private let store: DesktopStore
    private var active: Set<Target> = []

    init(binding: DesktopCacheNamespace, store: DesktopStore) {
        self.binding = binding
        self.store = store
    }

    func list() async throws -> [Edit] {
        try await store.pendingEditTransaction(for: binding) { db in
            try Row.fetchAll(db, sql: "SELECT * FROM pending_edit ORDER BY created_ms, row_id").map(Self.decode)
        }
    }

    static func current(_ target: Target, rpc: RPC) async throws -> (JSONValue, [String: JSONValue]) {
        switch target {
        case .config:
            let reply = try await rpc("config.desktopGet", .object([:]))
            guard let base = reply?["baseHash"], base.string != nil, let values = reply?["values"]?.object else { throw Failure.invalidReply }
            return (base, values)
        case .task(let id):
            let reply = try await rpc("tasks.get", .object(["task_id": .string(id)]))
            guard let task = reply?["task"]?.object, task["task_id"]?.string == id,
                  let base = task["revision"], base.integer != nil else { throw Failure.invalidReply }
            return (base, task)
        }
    }

    /// Reconnect comes here, never through submit. It can only read the daemon.
    func reviewOnConnect(now: Int64, rpc: RPC) async throws -> [Edit] {
        for row in try await list() {
            if row.state == .submitting {
                _ = try? await reconcile(row.target, now: now, rpc: rpc)
            } else if row.state == .draft {
                if row.target == .config,
                   let invalid = try? await Self.checkSchema(row.assignments, rpc: rpc), !invalid.isEmpty {
                    try await store.pendingEditTransaction(for: binding) { db in
                        guard let stored = try Self.read(db, row.target), stored.id == row.id,
                              stored.body == row.body, stored.state == .draft else { return }
                        try Self.transition(db, stored, .failed, code: "schema_changed", body: Self.schemaFailureBody(row, invalid), now: now)
                    }
                    continue
                }
                guard let (latest, _) = try? await Self.current(row.target, rpc: rpc) else { continue }
                if row.body[row.target.baseKey] != latest {
                    try await store.pendingEditTransaction(for: binding) { db in
                        guard let stored = try Self.read(db, row.target), stored.id == row.id,
                              stored.body == row.body, stored.state == .draft else { return }
                        try Self.transition(db, stored, .conflict, now: now)
                    }
                }
            }
        }
        return try await list().filter { $0.state != .applied }
    }

    func discardFields(_ fields: Set<String>, from reviewed: Edit, now: Int64) async throws {
        try await store.pendingEditTransaction(for: binding) { db in
            guard let row = try Self.read(db, reviewed.target), row.id == reviewed.id, row.body == reviewed.body,
                  row.state == reviewed.state, row.state != .submitting else { throw Failure.staleDraft }
            let changes = row.assignments.filter { !fields.contains($0.key) }
            if changes.isEmpty {
                try db.execute(sql: "DELETE FROM pending_edit WHERE row_id=?", arguments: [row.id])
            } else {
                var body = row.body.object ?? [:]
                body["changes"] = Self.wireChanges(row.target, changes)
                body["originals"] = .object((row.body["originals"]?.object ?? [:]).filter { changes[$0.key] != nil })
                try Self.transition(db, row, row.state, code: row.failureCode, body: Self.encode(.object(body)), now: now, from: row.state)
            }
        }
    }

    /// The caller supplies the cached, display-safe schema and field originals.
    func save(target: Target, base: JSONValue, originals: [String: JSONValue], changes: [String: JSONValue],
              schema: JSONValue? = nil, now: Int64) async throws -> Edit {
        guard !changes.isEmpty, now >= 0 else { throw Failure.invalidEdit }
        var normalized = changes
        switch target {
        case .config:
            guard let hash = base.string, hash.utf8.count == 64,
                  hash.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }),
                  let schema, try Self.invalidFields(changes, in: schema).isEmpty else { throw Failure.invalidEdit }
            for key in changes.keys {
                guard let original = originals[key], Self.safeValue(original) else { throw Failure.invalidEdit }
            }
        case .task(let id):
            guard !id.isEmpty, id == Self.trim(id), id.utf8.count <= 256,
                  let rev = base.integer, (1...9_007_199_254_740_991).contains(rev) else { throw Failure.invalidEdit }
            for (key, value) in changes {
                normalized[key] = try Self.taskValue(key, value)
                if let original = originals[key], !Self.safeValue(original) { throw Failure.invalidEdit }
            }
        }
        let assignments = normalized
        return try await store.pendingEditTransaction(for: binding) { db in
            let existing = try Self.read(db, target)
            if let existing, existing.state == .applied {
                try db.execute(sql: "DELETE FROM pending_edit WHERE row_id=?", arguments: [existing.id])
            }
            let previous = existing?.state == .applied ? nil : existing
            if let previous, previous.state != .draft || previous.body[target.baseKey] != base { throw Failure.staleDraft }
            var merged = previous.map(Self.assignments) ?? [:]
            var first = previous?.body["originals"]?.object ?? [:]
            for (key, value) in assignments {
                if merged[key] == nil { first[key] = originals[key] ?? .null }
                merged[key] = value
            }
            if target == .config {
                guard merged.count <= 32, let schema, try Self.invalidFields(merged, in: schema).isEmpty else { throw Failure.invalidEdit }
            }
            var body: [String: JSONValue] = [target.baseKey: base, "originals": .object(first),
                "changes": Self.wireChanges(target, merged)]
            if case .task(let id) = target { body["task_id"] = .string(id) }
            let id = previous?.id ?? UUID().uuidString.lowercased()
            let encoded = try Self.encode(.object(body))
            if target.kind == "task", encoded.utf8.count > 64 * 1024 { throw Failure.invalidEdit }
            try db.execute(sql: """
                INSERT INTO pending_edit(row_id,kind,target_lookup,body,created_ms,updated_ms) VALUES (?,?,?,?,?,?)
                ON CONFLICT(kind,target_lookup) DO UPDATE SET body=excluded.body,updated_ms=excluded.updated_ms
                """, arguments: [id, target.kind, target.lookup, encoded, now, now])
            // Use the same number representation as a subsequent database read.
            let persisted = try JSONDecoder().decode(JSONValue.self, from: Data(encoded.utf8))
            return Edit(id: id, target: target, body: persisted, state: .draft, failureCode: nil)
        }
    }

    /// Replace only the exact row the user reviewed, without crossing the wire.
    func revise(_ reviewed: Edit, base: JSONValue, current: [String: JSONValue],
                keep: Set<String>, now: Int64) async throws {
        guard reviewed.state == .conflict || reviewed.state == .failed,
              keep.isSubset(of: Set(reviewed.assignments.keys)) else { throw Failure.staleDraft }
        try await store.pendingEditTransaction(for: binding) { db in
            guard let row = try Self.read(db, reviewed.target), row.id == reviewed.id,
                  row.body == reviewed.body, row.state == reviewed.state else { throw Failure.staleDraft }
            if keep.isEmpty {
                try db.execute(sql: "DELETE FROM pending_edit WHERE row_id=?", arguments: [row.id])
                return
            }
            var body = row.body.object ?? [:]
            body[row.target.baseKey] = base
            body["originals"] = .object(Dictionary(uniqueKeysWithValues: keep.map { ($0, current[$0] ?? .null) }))
            body["changes"] = Self.wireChanges(row.target, row.assignments.filter { keep.contains($0.key) })
            body["invalid_fields"] = nil
            try Self.transition(db, row, .draft, body: Self.encode(.object(body)), now: now, from: row.state)
        }
    }

    /// Explicit dismissal. A submitting row must be reconciled first.
    func discard(_ id: String) async throws {
        try await store.pendingEditTransaction(for: binding) { db in
            try db.execute(sql: "DELETE FROM pending_edit WHERE row_id=? AND state!='submitting'", arguments: [id])
            guard db.changesCount == 1 else { throw Failure.staleDraft }
        }
    }

    /// Only the user's reviewed row may submit. `rpc` is bound to the authenticated
    /// connection generation for this store; callers must not redirect it on reconnect.
    func submit(_ target: Target, reviewed: Edit, now: Int64, rpc: RPC) async throws -> Outcome {
        guard now >= 0 else { throw Failure.invalidEdit }
        guard active.insert(target).inserted else { throw Failure.busy }
        defer { active.remove(target) }
        let edit = try await store.pendingEditTransaction(for: binding) { db in
            guard let row = try Self.read(db, target), row.state == .draft,
                  row.id == reviewed.id, row.body == reviewed.body else { throw Failure.staleDraft }
            try Self.transition(db, row, .submitting, now: now)
            return row
        }
        let changes = Self.assignments(edit)
        if target == .config {
            let invalid: [String]
            do { invalid = try await Self.checkSchema(changes, rpc: rpc) }
            catch {
                try await finish(edit, .draft, now: now)
                throw error // No mutation sent.
            }
            if !invalid.isEmpty { return try await schemaFailed(edit, invalid, now: now) }
        }
        var params = edit.body.object ?? [:]
        params.removeValue(forKey: "originals")
        if target == .config { params["restart"] = .string("defer") }
        let reply: JSONValue?
        do {
            reply = try await rpc(target == .config ? "config.desktopPatch" : "tasks.update", .object(params))
        } catch let error as GatewayRejection {
            // The schema can change between our schema read and the daemon's CAS.
            if target == .config, let invalid = try? await Self.checkSchema(changes, rpc: rpc), !invalid.isEmpty {
                return try await schemaFailed(edit, invalid, now: now)
            }
            if error.code == "INVALID_REQUEST", error.details?["resource"]?.string == target.resource {
                return try await finish(edit, .conflict, now: now)
            }
            return try await finish(edit, .failed, code: "rejected", now: now)
        } catch {
            // Cancellation/connection loss is not evidence the daemon did not write.
            return Outcome(state: .submitting)
        }
        if target == .config {
            guard reply?["ok"]?.bool == true, reply?["hash"]?.string != nil,
                  let restart = reply?["restart_pending"]?.bool else { return Outcome(state: .submitting) }
            _ = try await finish(edit, .applied, now: now)
            return Outcome(state: .applied, restartPending: restart)
        }
        guard reply?["task"]?["task_id"]?.string == target.lookup,
              reply?["task"]?["revision"]?.integer != nil else { return Outcome(state: .submitting) }
        return try await finish(edit, .applied, now: now)
    }

    /// Includes interrupted submits loaded after process restart. No write RPC.
    func reconcile(_ target: Target, now: Int64, rpc: RPC) async throws -> Outcome {
        guard now >= 0 else { throw Failure.invalidEdit }
        guard active.insert(target).inserted else { throw Failure.busy }
        defer { active.remove(target) }
        let edit = try await store.pendingEditTransaction(for: binding) { db in
            guard let row = try Self.read(db, target) else { throw Failure.missing }
            return row
        }
        guard edit.state == .submitting else { return Outcome(state: edit.state) }
        let values: [String: JSONValue]
        switch target {
        case .config:
            guard let projection = try await rpc("config.desktopGet", .object([:]))?["values"]?.object else {
                throw Failure.invalidReply
            }
            values = projection
        case .task(let id):
            guard let task = try await rpc("tasks.get", .object(["task_id": .string(id)]))?["task"]?.object,
                  task["task_id"]?.string == id else { throw Failure.invalidReply }
            values = task
        }
        let matches = Self.assignments(edit).allSatisfy { key, value in
            let current = values[key] ?? (target.kind == "task" && key == "dependencies" ? .array([]) : nil)
            return current == value
        }
        return try await finish(edit, matches ? .applied : .conflict, now: now)
    }

    @discardableResult private func finish(_ edit: Edit, _ state: State, code: String? = nil,
                                            body: String? = nil, now: Int64) async throws -> Outcome {
        try await store.pendingEditTransaction(for: binding) { db in
            try Self.transition(db, edit, state, code: code, body: body, now: now, from: .submitting)
        }
        return Outcome(state: state)
    }

    private func schemaFailed(_ edit: Edit, _ fields: [String], now: Int64) async throws -> Outcome {
        try await finish(edit, .failed, code: "schema_changed", body: Self.schemaFailureBody(edit, fields), now: now)
    }

    private static func schemaFailureBody(_ edit: Edit, _ fields: [String]) throws -> String {
        var body = edit.body.object ?? [:]
        var originals = body["originals"]?.object ?? [:], changes = Self.assignments(edit)
        for field in fields { originals.removeValue(forKey: field); changes.removeValue(forKey: field) }
        body["originals"] = .object(originals)
        body["changes"] = Self.wireChanges(edit.target, changes)
        body["invalid_fields"] = .array(fields.map(JSONValue.string))
        return try Self.encode(.object(body))
    }

    private static func transition(_ db: Database, _ edit: Edit, _ state: State, code: String? = nil,
                                   body: String? = nil, now: Int64, from: State = .draft) throws {
        try db.execute(sql: "UPDATE pending_edit SET state=?,failure_code=?,body=COALESCE(?,body),updated_ms=? WHERE row_id=? AND state=?",
                       arguments: [state.rawValue, code, body, now, edit.id, from.rawValue])
        guard db.changesCount == 1 else { throw Failure.staleDraft }
    }

    private static func read(_ db: Database, _ target: Target) throws -> Edit? {
        try Row.fetchOne(db, sql: "SELECT * FROM pending_edit WHERE kind=? AND target_lookup=?",
                         arguments: [target.kind, target.lookup]).map(decode)
    }

    private static func decode(_ row: Row) throws -> Edit {
        let raw: String = row["body"], kind: String = row["kind"], lookup: String = row["target_lookup"]
        guard let state = State(rawValue: row["state"]) else { throw Failure.invalidReply }
        return Edit(id: row["row_id"], target: kind == "config" ? .config : .task(lookup),
                    body: try JSONDecoder().decode(JSONValue.self, from: Data(raw.utf8)),
                    state: state, failureCode: row["failure_code"])
    }

    private static func encode(_ body: JSONValue) throws -> String {
        String(decoding: try JSONEncoder().encode(body), as: UTF8.self)
    }

    private static func assignments(_ edit: Edit) -> [String: JSONValue] {
        let changes = edit.body["changes"]
        if edit.target != .config { return changes?.object ?? [:] }
        var fields: [String: JSONValue] = [:]
        for item in changes?.array ?? [] { if let name = item["path"]?.string { fields[name] = item["value"] } }
        return fields
    }

    private static func wireChanges(_ target: Target, _ changes: [String: JSONValue]) -> JSONValue {
        if target != .config { return .object(changes) }
        return .array(changes.keys.sorted().map { .object(["path": .string($0), "value": changes[$0]!]) })
    }

    private static func checkSchema(_ changes: [String: JSONValue], rpc: RPC) async throws -> [String] {
        guard let schema = try await rpc("config.desktopSchema", .object([:])) else { throw Failure.invalidReply }
        return try invalidFields(changes, in: schema)
    }

    private static func invalidFields(_ changes: [String: JSONValue], in schema: JSONValue) throws -> [String] {
        guard schema["schemaVersion"]?.integer == 1, let fields = schema["fields"]?.array else { throw Failure.invalidReply }
        return changes.keys.sorted().filter { path in
            let entries = fields.filter { $0["path"]?.string == path }
            guard entries.count == 1, let field = entries.first, field["editable"]?.bool == true,
                  field["sensitive"]?.bool == false, let value = changes[path], safeValue(value) else { return true }
            if value == .null { return field["nullable"]?.bool != true }
            switch field["type"]?.string {
            case "bool": return value.bool == nil
            case "string": return value.string == nil
            case "enum": return field["enum"]?.array?.contains(value) != true
            case "integer": return value.integer == nil
            case "number":
                switch value { case .integer, .unsigned, .number, .floating: return false; default: return true }
            case "stringList": return value.array == nil
            default: return true
            }
        }
    }

    private static func safeValue(_ value: JSONValue) -> Bool {
        switch value {
        case .object: return false
        case .string(let text): return !text.contains("[REDACTED]")
        case .array(let list): return list.allSatisfy { $0.string != nil && safeValue($0) }
        default: return true
        }
    }

    private static func trim(_ text: String) -> String { text.trimmingCharacters(in: .whitespacesAndNewlines) }

    private static func taskValue(_ key: String, _ value: JSONValue) throws -> JSONValue {
        switch key {
        case "title":
            if let t = value.string.map(trim), !t.isEmpty, t.utf8.count <= 512 { return .string(t) }
        case "instructions":
            if let t = value.string, !trim(t).isEmpty, t.utf8.count <= 16_384 { return value }
        case "priority":
            if let t = value.string, ["low", "medium", "high"].contains(t) { return value }
        case "assigned_agent":
            if let t = value.string.map({ trim($0).lowercased() }), !t.isEmpty, t.utf8.count <= 64 { return .string(t) }
        case "dependencies":
            if let list = value.array, list.count <= 64 {
                let ids = list.compactMap { $0.string.map(trim) }
                if ids.count == list.count, Set(ids).count == ids.count,
                   ids.allSatisfy({ !$0.isEmpty && $0.utf8.count <= 256 }) { return .array(ids.map(JSONValue.string)) }
            }
        default: break
        }
        throw Failure.invalidEdit
    }
}
