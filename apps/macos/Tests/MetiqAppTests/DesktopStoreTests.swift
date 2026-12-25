import Foundation
import GRDB
import MetiqKit
import Testing
@testable import MetiqApp

private actor CacheVaultFixture: DesktopCacheVault {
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

    func open(authenticated: Bool = true, maxPages: Int? = nil) async throws -> DesktopStore {
        try await DesktopStore.open(root: root, namespace: binding,
                                    authenticated: authenticated ? binding : nil, enabled: true,
                                    vault: vault, maxPages: maxPages)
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
