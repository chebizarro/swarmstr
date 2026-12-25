import Foundation
import GRDB
import Observation
import MetiqKit
import Testing
@testable import MetiqApp

actor CacheVaultFixture: DesktopCacheVault {
    var locked = false
    var keys: [String: Data] = [:]
    func lock() { locked = true }
    func desktopCacheKey(_ namespace: String) throws -> Data? {
        if locked { throw DesktopStore.Failure.locked }
        return keys[namespace]
    }
    func createDesktopCacheKey(_ namespace: String, key: Data) { keys[namespace] = key }
    func deleteDesktopCacheKey(_ namespace: String) { keys.removeValue(forKey: namespace) }
}

private struct CacheFixture {
    let root = FileManager.default.temporaryDirectory.appending(path: "metiq-cache-" + UUID().uuidString)
    let binding = DesktopCacheNamespace(profile: UUID(), credential: UUID(), device: "authenticated-device", role: "operator")
    let vault = CacheVaultFixture()

    func open(authenticated: Bool = true, maxPages: Int? = nil, retentionBytes: Int64 = 100 * 1024 * 1024) async throws -> DesktopStore {
        try await DesktopStore.open(root: root, namespace: binding,
                                    authenticated: authenticated ? binding : nil, enabled: true,
                                    vault: vault, maxPages: maxPages, retentionBytes: retentionBytes)
    }

    func cleanup() { try? FileManager.default.removeItem(at: root) }
}

@Test @MainActor func OutboxStorageEnablementAndPurge() async throws {
    let suite = "metiq-outbox-test-" + UUID().uuidString
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite) }
    let f = CacheFixture()
    defer { f.cleanup() }
    let local = try NativeProfile(id: f.binding.profile, transport: .local, endpoint: "ws://127.0.0.1:3210/ws",
                                  credentialRef: f.binding.credential)
    let remote = try NativeProfile(id: UUID(), transport: .wss, endpoint: "wss://example.test/ws", credentialRef: UUID())
    #expect(!DesktopStorageLifecycle.enabled(for: local, defaults: defaults))
    DesktopStorageLifecycle.recordManagedServiceAssociation("managed-demo", for: remote, defaults: defaults)
    #expect(!DesktopStorageLifecycle.enabled(for: remote, defaults: defaults))
    DesktopStorageLifecycle.setChoice(true, for: remote, defaults: defaults)
    #expect(DesktopStorageLifecycle.enabled(for: remote, defaults: defaults))
    DesktopStorageLifecycle.recordManagedServiceAssociation("managed-demo", for: local, defaults: defaults)
    #expect(DesktopStorageLifecycle.enabled(for: local, defaults: defaults))
    let cache = DesktopStorageLifecycle(profile: local, root: f.root, defaults: defaults, vault: f.vault)
    try await cache.authenticate(device: f.binding.device, role: .operator)
    #expect(cache.outbox != nil)
    try await cache.disable()
    #expect(!DesktopStorageLifecycle.enabled(for: local, defaults: defaults))
    #expect(cache.outbox == nil)
    #expect(!FileManager.default.fileExists(atPath: f.root.appending(path: f.binding.slot).path))
    let key = try await f.vault.desktopCacheKey(f.binding.slot)
    #expect(key == nil)
}

@Test @MainActor func SavedProjectionOpensBeforeDial() async throws {
    let f = CacheFixture()
    let suite = "metiq-snapshot-test-" + UUID().uuidString
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite); f.cleanup() }
    let profile = try NativeProfile(id: f.binding.profile, transport: .local, endpoint: "ws://127.0.0.1:3210/ws",
                                    credentialRef: f.binding.credential)
    DesktopStorageLifecycle.setChoice(true, for: profile, defaults: defaults)
    let cache = DesktopStorageLifecycle(profile: profile, root: f.root, defaults: defaults, vault: f.vault)
    try await cache.authenticate(device: f.binding.device, role: .operator)
    try await cache.save(.sessions, projection: .array([.object(["key": .string("s"), "label": .string("Saved session")])]))
    try await cache.save(.history, session: "s", projection: .array([
        .object(["role": .string("user"), "text": .string("already saved")])]))
    try await cache.close()
    let dial = AsyncStream<Void>.makeStream()
    let reached = AsyncStream<Void>.makeStream()
    let probe = DaemonContext(profile: profile, delay: { _ in throw CancellationError() }, connect: { _ in
        reached.continuation.yield(())
        for await _ in dial.stream { }
        throw CancellationError()
    }, cache: cache)
    let window = WorkspaceState()
    window.bind(probe)
    probe.start()
    var iterator = reached.stream.makeAsyncIterator()
    _ = await iterator.next()
    #expect(probe.sessionsSaved)
    #expect(probe.sessions.first?.id == "s")
    window.navigate(WorkspaceDestination(session: "s"))
    let settled = AsyncStream<Void>.makeStream()
    withObservationTracking { _ = window.readingHistory } onChange: { settled.continuation.yield(()) }
    var reading = settled.stream.makeAsyncIterator()
    _ = await reading.next()
    #expect(window.historySaved)
    #expect(window.canQueue)
    dial.continuation.finish()
    _ = await probe.stop(quitting: true).value
}

@Test @MainActor func OutboxWaitsForInitialSessions() async throws {
    let f = CacheFixture()
    let suite = "metiq-gated-outbox-" + UUID().uuidString
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite); f.cleanup() }
    let profile = try NativeProfile(id: f.binding.profile, transport: .local, endpoint: "ws://127.0.0.1:3210/ws",
                                    credentialRef: f.binding.credential)
    DesktopStorageLifecycle.setChoice(true, for: profile, defaults: defaults)
    let cache = DesktopStorageLifecycle(profile: profile, root: f.root, defaults: defaults, vault: f.vault)
    try await cache.authenticate(device: f.binding.device, role: .operator)
    _ = try await cache.outbox?.enqueue(session: "s", text: "wait", agent: nil, cacheAllowed: true)
    let gate = AsyncStream<Void>.makeStream()
    let client = try FakeConnection(sessionRows: [.object(["key": .string("s"), "cachePolicy": .string("allowed")])],
                                    pairedDeviceID: f.binding.device, sessionGate: gate.stream)
    let context = DaemonContext(profile: profile, delay: { _ in throw CancellationError() }, connect: { _ in client }, cache: cache)
    context.start()
    #expect(await client.nextCall() == "sessions-blocked")
    #expect(!context.sessionsReconciled)
    await context.outboxChanged(explicitSend: true)
    #expect(context.outboxRows.map(\.state) == [.queued])
    #expect(await client.historyCalls == 0)
    gate.continuation.finish()
    #expect(await client.nextCall() == "chat.submit")
    #expect(context.sessionsReconciled)
    _ = await context.stop(quitting: true).value
}

@Test @MainActor func OutboxOlderDaemonUsesLegacyComposer() {
    #expect(!DaemonContext.usesOutbox(storageEnabled: true, methods: ["agent", "chat.submitStatus"]))
    #expect(!DaemonContext.usesOutbox(storageEnabled: false, methods: ["agent", "chat.submit", "chat.submitStatus"]))
    #expect(DaemonContext.usesOutbox(storageEnabled: true, methods: ["agent", "chat.submit", "chat.submitStatus"]))
}

@Test func OutboxCommitBeforeSend() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let store = try await f.open()
    let outbox = DesktopOutbox(binding: f.binding, store: store)
    let id = try await outbox.enqueue(session: "s", text: "hello", agent: nil, cacheAllowed: true)
    let initial = try await store.outboxRows()
    #expect(initial.map(\.state) == [.queued])
    try await outbox.drain(for: f.binding, idleSessions: ["s"], reconcile: false) { method, params in
        #expect(method == .method_chat_submit)
        let inFlight = try await store.outboxRows()
        #expect(inFlight.map(\.state) == [.sending])
        #expect(params["clientMessageId"]?.string == id.uuidString.lowercased())
        return .result(.object(["clientMessageId": .string(id.uuidString.lowercased()), "sessionKey": .string("s"),
                                "state": .string("accepted"), "runId": .string("run")]))
    }
    let outstanding = try await store.outboxRows()
    #expect(outstanding.isEmpty)
    try await store.close()
}

@Test(arguments: ["INVALID_REQUEST", "NOT_LINKED", "UNAVAILABLE", "deadline"])
func OutboxClassifiesRejection(code: String) async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let store = try await f.open()
    let outbox = DesktopOutbox(binding: f.binding, store: store)
    _ = try await outbox.enqueue(session: "s", text: "hello", agent: nil, cacheAllowed: true)
    try await outbox.drain(for: f.binding, idleSessions: ["s"], reconcile: false) { method, _ in
        #expect(method == .method_chat_submit)
        if code == "deadline" { throw GatewayFailure.deadline }
        throw try JSONDecoder().decode(GatewayRejection.self, from: Data(#"{"code":"\#(code)","message":"fixture"}"#.utf8))
    }
    let failed = code == "INVALID_REQUEST" || code == "NOT_LINKED"
    let rows = try await store.outboxRows()
    #expect(rows.map(\.state) == [failed ? .failed : .ambiguous])
    let reason = try await store.pendingEditTransaction(for: f.binding) { db in
        try String.fetchOne(db, sql: "SELECT failure_code FROM outbox WHERE receipt IS NULL")
    }
    #expect(reason == (failed ? code : nil))
    try await store.close()
}

@Test func OutboxAmbiguousNeverReplays() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let store = try await f.open()
    let outbox = DesktopOutbox(binding: f.binding, store: store)
    let id = try await outbox.enqueue(session: "s", text: "hello", agent: nil, cacheAllowed: true)
    let rows = try await store.outboxRows()
    let queued = try #require(rows.first)
    let dispatched = try await store.advanceOutbox(queued, to: .sending, now: 1)
    #expect(dispatched)
    try await store.close()
    let reopened = try await f.open(authenticated: false)
    let recovered = DesktopOutbox(binding: f.binding, store: reopened)
    for _ in 0..<2 {
        try await recovered.drain(for: f.binding, idleSessions: ["s"], reconcile: true) { method, params in
            #expect(method == .method_chat_submitStatus)
            #expect(params["clientMessageId"]?.string == id.uuidString.lowercased())
            return .result(.object(["state": .string("notFound")]))
        }
        let outstanding = try await reopened.outboxRows()
        #expect(outstanding.map(\.state) == [.ambiguous])
    }
    try await reopened.close()
}

@Test func OutboxProfileSwitchDoesNotRetarget() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let store = try await f.open()
    let outbox = DesktopOutbox(binding: f.binding, store: store)
    _ = try await outbox.enqueue(session: "s", text: "hello", agent: nil, cacheAllowed: true)
    let other = DesktopCacheNamespace(profile: UUID(), credential: f.binding.credential,
                                      device: f.binding.device, role: f.binding.role)
    try await outbox.drain(for: other, idleSessions: ["s"], reconcile: true) { _, _ in
        Issue.record("Different profile must not send or reconcile the row")
        return .frameNotWritten
    }
    let initial = try await store.outboxRows()
    #expect(initial.map(\.state) == [.queued])
    try await store.close()
}

@Test func OutboxActionsRespectDispatchBoundary() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let store = try await f.open()
    let outbox = DesktopOutbox(binding: f.binding, store: store)
    let id = try await outbox.enqueue(session: "s", text: "first", agent: nil, cacheAllowed: true).uuidString
    let rows = try await store.outboxRows()
    let stale = try #require(rows.first)
    let edited = try await outbox.editQueued(id: id, text: "edited")
    #expect(edited)
    let staleDispatch = try await store.advanceOutbox(stale, to: .sending, now: 1)
    #expect(!staleDispatch)
    try await outbox.drain(for: f.binding, idleSessions: ["s"], reconcile: false) { method, params in
        #expect(method == .method_chat_submit)
        #expect(params["text"]?.string == "edited")
        let edited = try await outbox.editQueued(id: id, text: "too late")
        let discarded = try await outbox.discard(id: id)
        #expect(!edited && !discarded)
        return .frameNotWritten
    }
    let retryable = try await store.outboxRows()
    #expect(retryable.map(\.state) == [.queued])
    try await outbox.drain(for: f.binding, idleSessions: ["s"], reconcile: false) { method, params in
        #expect(method == .method_chat_submit)
        #expect(params["clientMessageId"]?.string == id.lowercased())
        return .result(nil)
    }
    let copy = try await outbox.copyToDraft(id: id)
    #expect(copy?.text == "edited")
    #expect(copy?.warning == DesktopOutbox.duplicateWarning)
    let discarded = try await outbox.discard(id: id)
    #expect(discarded)
    let remaining = try await store.outboxRows()
    #expect(remaining.isEmpty)
    try await store.close()
}

@Test func OutboxTransitionTable() {
    let expected: [DesktopOutbox.State: Set<DesktopOutbox.State>] = [
        .queued: [.sending], .sending: [.queued, .acknowledged, .failed, .ambiguous],
        .ambiguous: [.acknowledged, .failed], .acknowledged: [], .failed: []
    ]
    for from in DesktopOutbox.State.allCases {
        #expect(Set(DesktopOutbox.State.allCases.filter { from.permits($0) }) == expected[from])
    }
}

private let configBase = JSONValue.string(String(repeating: "a", count: 64))
private let editSchema: JSONValue = .object(["schemaVersion": .integer(1), "fields": .array([
    .object(["path": .string("storage.encrypt"), "type": .string("bool"), "editable": .bool(true), "sensitive": .bool(false)]),
    .object(["path": .string("agent.default_model"), "type": .string("string"), "editable": .bool(true), "sensitive": .bool(false)]),
    .object(["path": .string("providers.openai.api_key"), "type": .string("string"), "editable": .bool(false), "sensitive": .bool(true)]),
])])

@Test @MainActor func PendingEditorsAreOnlineOnlyWhenStorageIsDisabled() async throws {
    let suite = "metiq-pending-test-" + UUID().uuidString
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite) }
    let fixture = CacheFixture()
    defer { fixture.cleanup() }
    let profile = try NativeProfile(id: fixture.binding.profile, transport: .local,
        endpoint: "ws://127.0.0.1:3210/ws", credentialRef: fixture.binding.credential)
    let cache = DesktopStorageLifecycle(profile: profile, root: fixture.root, defaults: defaults, vault: fixture.vault)
    try await cache.authenticate(device: fixture.binding.device, role: .operator)
    try await cache.reopenSaved()
    #expect(cache.pendingEdits == nil)
    #expect(try await cache.saved(.configSchema) == nil)
    #expect(try await cache.saved(.tasks) == nil)
}

@Test func PendingEditNeverAutoApplies() async throws {
    let fixture = CacheFixture()
    defer { fixture.cleanup() }
    let db = try await fixture.open()
    let edits = DesktopPendingEdits(binding: fixture.binding, store: db)
    let row = try await edits.save(target: .task("task"), base: .integer(1), originals: ["title": .string("base")], changes: ["title": .string("mine")], now: 1)
    let review = try await edits.reviewOnConnect(now: 2) { method, _ in
        #expect(method == "tasks.get")
        return .object(["task": .object(["task_id": .string("task"), "revision": .integer(2), "title": .string("theirs")])])
    }
    #expect(review.count == 1)
    let conflict = try #require(review.first)
    #expect(conflict.id == row.id && conflict.state == .conflict)
    try await edits.revise(conflict, base: .integer(2), current: ["title": .string("theirs")], keep: ["title"], now: 3)
    let draft = try #require(try await edits.list().first)
    #expect(draft.state == .draft)
    let applied = try await edits.submit(draft.target, reviewed: draft, now: 4) { method, params in
        #expect(method == "tasks.update")
        #expect(params["expected_revision"] == .integer(2))
        return .object(["task": .object(["task_id": .string("task"), "revision": .integer(3)])])
    }
    #expect(applied.state == .applied)
    try await db.close()
}

@Test func PendingEditMergesPerTarget() async throws {
    let fixture = CacheFixture()
    defer { fixture.cleanup() }
    let db = try await fixture.open()
    let edits = DesktopPendingEdits(binding: fixture.binding, store: db)
    let row = try await edits.save(target: .config, base: configBase, originals: ["storage.encrypt": .bool(true)],
                                   changes: ["storage.encrypt": .bool(false)], schema: editSchema, now: 1)
    let merged = try await edits.save(target: .config, base: configBase,
        originals: ["storage.encrypt": .bool(false), "agent.default_model": .string("old")],
        changes: ["storage.encrypt": .bool(true), "agent.default_model": .string("new")], schema: editSchema, now: 2)
    let task = try await edits.save(target: .task("one"), base: .integer(7), originals: ["title": .string("old")],
                                   changes: ["title": .string("new")], now: 3)
    _ = try await edits.save(target: .task("two"), base: .integer(2), originals: [:], changes: ["title": .string("two")], now: 4)
    #expect(row.id == merged.id)
    #expect(merged.body["originals"]?["storage.encrypt"] == .bool(true))
    #expect(try await edits.list().count == 3)
    await #expect(throws: DesktopPendingEdits.Failure.invalidEdit) {
        _ = try await edits.save(target: .config, base: configBase, originals: [:],
            changes: ["providers.openai.api_key": .string("canary")], schema: editSchema, now: 5)
    }
    let result = try await edits.submit(.config, reviewed: merged, now: 6) { method, params in
        if method == "config.desktopSchema" { return editSchema }
        #expect(method == "config.desktopPatch")
        #expect(params["baseHash"] == configBase)
        #expect(params["restart"] == .string("defer"))
        #expect(params["originals"] == nil)
        #expect(params["changes"]?.array?.count == 2)
        let rows = try await edits.list()
        #expect(rows.first?.state == .submitting)
        return .object(["ok": .bool(true), "hash": configBase, "restart_pending": .bool(true)])
    }
    #expect(result.state == .applied && result.restartPending)
    let rejected = try JSONDecoder().decode(GatewayRejection.self, from: Data(#"{"code":"INVALID_REQUEST","message":"conflict","details":{"resource":"task:one","expected_version":7,"current_version":8}}"#.utf8))
    let conflict = try await edits.submit(.task("one"), reviewed: task, now: 7) { method, params in
        #expect(method == "tasks.update")
        #expect(params["expected_revision"] == .integer(7))
        #expect(params["task_id"] == .string("one"))
        throw rejected
    }
    #expect(conflict.state == .conflict)
    try await edits.discard(merged.id)
    let stale = try await edits.save(target: .config, base: configBase, originals: ["storage.encrypt": .bool(true)],
                                     changes: ["storage.encrypt": .bool(false)], schema: editSchema, now: 8)
    let staleConfig = try JSONDecoder().decode(GatewayRejection.self, from: Data(#"{"code":"INVALID_REQUEST","message":"conflict","details":{"resource":"config"}}"#.utf8))
    let configConflict = try await edits.submit(.config, reviewed: stale, now: 9) { method, _ in
        if method == "config.desktopSchema" { return editSchema }
        #expect(method == "config.desktopPatch")
        throw staleConfig
    }
    #expect(configConflict.state == .conflict)
    try await db.close()
}

@Test func PendingEditIndeterminateReconcilesByValue() async throws {
    for matches in [true, false] {
        let fixture = CacheFixture()
        defer { fixture.cleanup() }
        let db = try await fixture.open()
        let edits = DesktopPendingEdits(binding: fixture.binding, store: db)
        let edit = try await edits.save(target: .config, base: configBase, originals: ["storage.encrypt": .bool(true)],
                                        changes: ["storage.encrypt": .bool(false)], schema: editSchema, now: 1)
        let submitted = try await edits.submit(.config, reviewed: edit, now: 2) { method, _ in
            if method == "config.desktopSchema" { return editSchema }
            #expect(method == "config.desktopPatch")
            throw GatewayFailure.indeterminate
        }
        #expect(submitted.state == .submitting)
        try await db.close()
        let reopened = try await fixture.open(authenticated: false)
        let recovered = DesktopPendingEdits(binding: fixture.binding, store: reopened)
        let result = try await recovered.reconcile(.config, now: 3) { method, _ in
            #expect(method == "config.desktopGet")
            return .object(["values": .object(["storage.encrypt": .bool(!matches)])])
        }
        #expect(result.state == (matches ? .applied : .conflict))
        #expect(try await recovered.list().first?.state == result.state)
        try await reopened.close()
    }
}

@Test func PendingEditSchemaChangedDoesNotWrite() async throws {
    let fixture = CacheFixture()
    defer { fixture.cleanup() }
    let db = try await fixture.open()
    let edits = DesktopPendingEdits(binding: fixture.binding, store: db)
    let edit = try await edits.save(target: .config, base: configBase, originals: ["agent.default_model": .string("old")],
                                    changes: ["agent.default_model": .string("canary")], schema: editSchema, now: 1)
    let result = try await edits.submit(.config, reviewed: edit, now: 2) { method, _ in
        #expect(method == "config.desktopSchema")
        return .object(["schemaVersion": .integer(1), "fields": .array([])])
    }
    #expect(result.state == .failed)
    let row = try #require(await edits.list().first)
    #expect(row.failureCode == "schema_changed")
    #expect(row.body["invalid_fields"] == .array([.string("agent.default_model")]))
    #expect(row.body["changes"] == .array([]))
    try await db.close()
}

@Test func CacheRetentionCountsDiskFiles() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let cap: Int64 = 176 * 1024
    let db = try await f.open(retentionBytes: cap)
    try await db.pendingEditTransaction(for: f.binding) { db in
        try db.execute(sql: "INSERT INTO local_pref VALUES ('draft','keep'); INSERT INTO pending_edit VALUES ('id','task','target','{}','draft',1,1,NULL)")
    }
    _ = try await db.enqueueText(for: f.binding, sessionLookup: "old", bodyJSON: #"{"sessionKey":"old","text":"keep"}"#,
                                 incognito: false, cacheAllowed: true, now: 1)
    let text = String(repeating: "x", count: 64 * 1024)
    let body = #"{"source":"session","projection":["\#(text)"]}"#
    for (time, key) in ["old", "new"].enumerated() {
        try await db.saveSnapshot(for: f.binding, kind: .history, lookup: key, displayJSON: body,
                                 incognito: false, cacheAllowed: true, now: Int64(time + 1))
    }
    let directory = f.root.appending(path: f.binding.slot)
    let sizes = try ["cache.db", "cache.db-wal", "cache.db-shm"].map {
        try #require(FileManager.default.attributesOfItem(atPath: directory.appending(path: $0).path)[.size] as? NSNumber).int64Value
    }
    #expect(sizes.reduce(0, +) <= cap)
    #expect(sizes[1] == 0)
    for (key, expected) in [("old", nil), ("new", body)] {
        #expect(try await db.snapshot(for: f.binding, kind: .history, lookup: key, incognito: false, cacheAllowed: true, now: 3) == expected)
    }
    let preserved = try await db.pendingEditTransaction(for: f.binding) { db in
        try Int.fetchOne(db, sql: "SELECT (SELECT count(*) FROM local_pref)+(SELECT count(*) FROM pending_edit)+(SELECT count(*) FROM outbox)")
    }
    #expect(preserved == 3)
    try await db.close()
}

@Test func CacheLockedAndDiskFullPreserveDraft() async throws {
    let fixture = CacheFixture()
    defer { fixture.cleanup() }
    let original = String(repeating: "d", count: 16_384)
    var draft = original
    let db = try await fixture.open(maxPages: 1)
    do {
        _ = try await db.enqueueText(for: fixture.binding, sessionLookup: "s",
                                     bodyJSON: #"{"sessionKey":"s","text":"\#(draft)"}"#,
                                     incognito: false, cacheAllowed: true, now: 1)
        draft = ""
        Issue.record("Expected SQLITE_FULL")
    } catch let error as DatabaseError {
        #expect(error.resultCode == .SQLITE_FULL)
    }
    let saved = try await db.snapshot(for: fixture.binding, kind: .history, lookup: "s",
                                      incognito: false, cacheAllowed: true, now: 2)
    #expect(saved == nil)
    await fixture.vault.lock()
    await #expect(throws: DesktopStore.Failure.locked) {
        _ = try await db.enqueueText(for: fixture.binding, sessionLookup: "s", bodyJSON: "{}",
                                     incognito: false, cacheAllowed: true, now: 3)
    }
    try await db.close()
    await #expect(throws: DesktopStore.Failure.locked) { _ = try await fixture.open(authenticated: false) }
    #expect(draft == original)
}

@Test func CacheRejectsIncognitoAndOtherPrincipal() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let db = try await f.open()
    let other = DesktopCacheNamespace(profile: f.binding.profile, credential: f.binding.credential,
                                      device: "other-device", role: f.binding.role)
    for (principal, incognito, allowed) in [(other, false, true), (f.binding, true, true), (f.binding, false, false)] {
        await #expect(throws: DesktopStore.Failure.policy) {
            try await db.saveSnapshot(for: principal, kind: .history, lookup: "s", displayJSON: "[]",
                                      incognito: incognito, cacheAllowed: allowed, now: 1)
        }
        await #expect(throws: DesktopStore.Failure.policy) {
            _ = try await db.snapshot(for: principal, kind: .history, lookup: "s",
                                      incognito: incognito, cacheAllowed: allowed, now: 2)
        }
    }
    await #expect(throws: DesktopStore.Failure.policy) {
        _ = try await DesktopStore.open(root: f.root, namespace: f.binding, authenticated: other,
                                        enabled: true, vault: f.vault)
    }
    try await db.purge(.revocation)
    await #expect(throws: DesktopStore.Failure.locked) { _ = try await f.open(authenticated: false) }
}

@Test func CacheDatabaseAndWALCanaries() async throws {
    let f = CacheFixture()
    defer { f.cleanup() }
    let first = "METIQ_PLAINTEXT_DATABASE_CANARY_" + UUID().uuidString
    let second = "METIQ_PLAINTEXT_WAL_CANARY_" + UUID().uuidString
    let firstBody = #"{"source":"one","projection":["\#(first)"]}"#
    let secondBody = #"{"source":"two","projection":["\#(second)"]}"#
    let db = try await f.open()
    try await db.saveSnapshot(for: f.binding, kind: .history, lookup: "one", displayJSON: firstBody,
                              incognito: false, cacheAllowed: true, now: 1)
    try await db.close()

    let reopened = try await f.open(authenticated: false)
    let body = try await reopened.snapshot(for: f.binding, kind: .history, lookup: "one",
                                           incognito: false, cacheAllowed: true, now: 2)
    #expect(body == firstBody)
    try await reopened.saveSnapshot(for: f.binding, kind: .history, lookup: "two", displayJSON: secondBody,
                                    incognito: false, cacheAllowed: true, now: 3)
    let dir = f.root.appending(path: f.binding.slot)
    for file in ["cache.db", "cache.db-wal"] {
        let bytes = try Data(contentsOf: dir.appending(path: file))
        #expect(bytes.count > 4096)
        for canary in [first, second, "SQLite format 3", "CREATE TABLE snapshot"] {
            #expect(bytes.range(of: Data(canary.utf8)) == nil)
        }
    }
    try await reopened.close()
}
