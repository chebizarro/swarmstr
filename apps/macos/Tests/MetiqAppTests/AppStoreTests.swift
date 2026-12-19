import Foundation
import Observation
import Testing
@testable import MetiqApp
@testable import MetiqKit

actor FakeConnection: OperatorConnection {
    nonisolated let generation = UUID()
    nonisolated let grant: GatewayGrant
    private let stream = AsyncThrowingStream<GatewayEvent, any Error>.makeStream()
    private var subscribed = false
    private(set) var closed = false
    private(set) var writes: [String] = []
    var pending: [JSONValue]
    var blockedHistory: CheckedContinuation<Void, Never>?
    private var holdHistory = false
    private var holdApprovals = false
    private var blockedApprovals: CheckedContinuation<Void, Never>?
    private let approvalRead = AsyncStream<Void>.makeStream()
    private var questions: [JSONValue] = []
    private let calls = AsyncStream<String>.makeStream()

    init(approvals: [JSONValue] = []) throws {
        pending = approvals
        grant = try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: Data(#"{"type":"hello-ok","protocol":4,"server":{"connId":"fake"},"auth":{"role":"operator","scopes":["operator.admin"]},"features":{"methods":["agent","sessions.list","events.subscribe","chat.history","exec.approval.list","exec.approval.resolve","question.list","question.resolve"],"events":["chat","exec.approval.requested","exec.approval.resolved","question.requested","question.resolved"],"methodDescriptors":[{"name":"agent","scope":"operator.write"},{"name":"question.list","scope":"operator.read"},{"name":"question.resolve","scope":"operator.write"}]}}"#.utf8)))
    }

    func subscribe(_ names: [String], buffer: Int) async throws -> AsyncThrowingStream<GatewayEvent, any Error> {
        subscribed = true
        return stream.stream
    }
    func chatHistory(session: String, previous: ChatHistorySnapshot?) async throws -> ChatHistory {
        guard subscribed else { throw GatewayFailure.protocolViolation }
        if holdHistory {
            holdHistory = false
            await withCheckedContinuation { continuation in
                blockedHistory = continuation
                calls.continuation.yield("history-blocked")
            }
        }
        return try ChatHistory(session: session, payload: .object(["entries": .array([.string(session)])]), requestedCursor: false)
    }
    func call(_ method: String, params: JSONValue?) async throws -> JSONValue? {
        guard subscribed else { throw GatewayFailure.protocolViolation }
        switch method {
        case "exec.approval.list":
            let snapshot = pending
            if holdApprovals {
                holdApprovals = false
                await withCheckedContinuation { continuation in
                    blockedApprovals = continuation
                    approvalRead.continuation.yield(())
                }
            }
            return .array(snapshot)
        case "question.list": return .object(["questions": .array(questions)])
        case "question.resolve":
            guard params?["answers"]?["answers"]?["q1"]?.array == [.string("Continue")] else {
                throw GatewayFailure.invalidRequest
            }
            writes.append(method)
            questions = []
            calls.continuation.yield("answer")
            return .object(["status": .string("answered")])
        case "sessions.list": return .object(["sessions": .array([])])
        default: writes.append(method); return .object([:])
        }
    }
    func close() { closed = true; stream.continuation.finish() }
    func blockHistory() { holdHistory = true }
    func blockApprovals() { holdApprovals = true }
    func approvalsEntered() async {
        var iterator = approvalRead.stream.makeAsyncIterator()
        _ = await iterator.next()
    }
    func releaseApprovals(with rows: [JSONValue]) {
        pending = rows
        blockedApprovals?.resume()
        blockedApprovals = nil
    }
    func setQuestions(_ rows: [JSONValue]) { questions = rows }
    func nextCall() async -> String? {
        var iterator = calls.stream.makeAsyncIterator()
        return await iterator.next()
    }
    func releaseHistory() { blockedHistory?.resume(); blockedHistory = nil }
    func push(_ name: String, _ payload: JSONValue, generation: UUID? = nil) {
        stream.continuation.yield(GatewayEvent(generation: generation ?? self.generation,
                                             push: GatewayPush(name: name, payload: payload, sequence: nil, stateVersion: nil)))
    }
}

private actor FakeNode: NodeConnection {
    nonisolated let grant: GatewayGrant
    private let record: AsyncStream<String>.Continuation
    private let operatorClient: FakeConnection

    init(record: AsyncStream<String>.Continuation, operatorClient: FakeConnection) throws {
        self.record = record
        self.operatorClient = operatorClient
        grant = try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: Data(#"{"type":"hello-ok","protocol":4,"server":{"connId":"node"},"features":{},"auth":{"role":"node"}}"#.utf8)))
    }

    func reportCancelledCapture(nodeID: String, runID: String) async throws {
        #expect(await !operatorClient.closed)
        record.yield("cancelled \(nodeID)/\(runID)")
    }
    func close() { record.yield("closed node") }
}

@MainActor struct AppStoreTests {
    private func makeStore(_ client: FakeConnection) async throws -> AppStore {
        let profiles = DaemonProfiles(store: NativeProfileStore()) { _ in MemoryDeviceVault() }
        try await profiles.store.save(NativeProfile(id: UUID(), transport: .local, endpoint: "ws://127.0.0.1/ws", credentialRef: UUID()))
        let store = AppStore(profiles: profiles) { _, _ in client }
        store.start()
        try await until { store.phase == .connected }
        return store
    }

    @Test func selectionFencesLateHistoryAndChatGeneration() async throws {
        let client = try FakeConnection()
        let store = try await makeStore(client)
        await client.blockHistory()
        store.select("old")
        #expect(await client.nextCall() == "history-blocked")
        store.select("current")
        try await until { store.history?.sessionKey == "current" }
        await client.releaseHistory()
        func chat(_ seq: Int64, _ state: String, _ text: String) -> JSONValue {
            .object(["runId": .string("run"), "sessionKey": .string("current"), "seq": .integer(seq),
                     "state": .string(state), "deltaText": .string(text), "replace": .bool(true)])
        }
        await client.push("chat", chat(10, "delta", "stale"), generation: UUID())
        await client.push("chat", chat(1, "delta", "provisional"))
        try await until { store.previews["run"]?.text == "provisional" }
        await client.push("chat", chat(2, "delta", ""))
        try await until { store.previews["run"]?.text == "" }
        await client.push("chat", chat(3, "final", ""))
        await client.push("chat", chat(4, "delta", "late"))
        try await until { store.previews["run"]?.terminal == true }
        #expect(await store.shutdown().isEmpty)
        #expect(await client.closed)
        #expect(store.history?.sessionKey == "current")
        #expect(store.previews["run"]?.text == "")
        #expect(await client.writes.isEmpty)
    }

    @Test func approvalsSurviveClientRestart() async throws {
        let row: JSONValue = .object(["id": .string("daemon-id"), "status": .string("pending"),
                                      "expiresAtMs": .integer(nowMS() + 60_000),
                                      "command": .string("echo example"), "allowedDecisions": .array([.string("deny")])])
        let first = try FakeConnection(approvals: [row])
        let before = try await makeStore(first)
        try await until { before.approvals.count == 1 }
        let old = before.fence
        _ = await before.shutdown()
        let second = try FakeConnection(approvals: [row, row])
        let after = try await makeStore(second)
        try await until { after.approvals.count == 1 }
        after.decide(try #require(after.approvals.first), decision: "deny", fence: old)
        _ = await after.shutdown()
        #expect(await first.writes.isEmpty)
        #expect(await second.writes.isEmpty)
    }

    @Test func overlappingApprovalReadDiscardsSnapshot() async throws {
        func row(_ id: String) -> JSONValue {
            .object(["id": .string(id), "status": .string("pending"), "expiresAtMs": .integer(nowMS() + 60_000),
                     "command": .string("echo example"), "allowedDecisions": .array([.string("deny")])])
        }
        let client = try FakeConnection(approvals: [row("same")])
        let store = try await makeStore(client)
        try await until { store.approvals.count == 1 }
        let oldRow = try #require(store.approvals.first)
        await client.blockApprovals()
        store.refresh(.approvals)
        await client.approvalsEntered()
        await client.push("exec.approval.resolved", .object(["id": .string("same")]))
        // Event order on the single stream: once this question is visible, the
        // earlier approval invalidation was handled while its read was blocked.
        await client.setQuestions([try JSONValue.encode([
            "id": JSONValue.string("request"), "status": .string("pending"), "sessionKey": .string("test"),
            "expiresAtMs": .integer(nowMS() + 60_000), "questions": .array([.object([
                "questionId": .string("q1"), "header": .string("Plan"), "question": .string("Continue?"),
                "options": .array([.object(["label": .string("Continue")])]),
            ])]),
        ])])
        await client.push("question.requested", .null)
        try await until { store.questions.count == 1 }
        await client.releaseApprovals(with: [row("new")])
        try await until { store.approvals.map(\.id) == ["new"] }
        store.decide(oldRow, decision: "deny", fence: store.fence)
        store.select("test")
        try await until { store.questions.count == 1 }
        store.answer(try #require(store.questions.first), answers: ["q1": ["Continue"]], fence: store.fence)
        #expect(await client.nextCall() == "answer")
        try await until { !store.reading.contains(.questions) && store.questions.isEmpty && store.readErrors[.questions] == nil }
        _ = await store.shutdown()
        #expect(await client.writes == ["question.resolve"])
    }

    @Test func quitDuringCaptureReportsCancelled() async throws {
        let client = try FakeConnection()
        let store = try await makeStore(client)
        let entered = AsyncStream<Void>.makeStream()
        let finished = AsyncStream<String>.makeStream()
        let node = try FakeNode(record: finished.continuation, operatorClient: client)
        try store.node.attach(node)
        let admitted = store.node.admit(nodeID: "fixture-node", runID: "capture") {
            let cancellation = AsyncStream<Void>.makeStream()
            await withTaskCancellationHandler {
                entered.continuation.yield(())
                for await _ in cancellation.stream {}
            } onCancel: { cancellation.continuation.finish() }
            finished.continuation.yield("adapter released")
        }
        #expect(admitted)
        var ready = entered.stream.makeAsyncIterator()
        _ = await ready.next()
        #expect(await store.shutdown().isEmpty)
        var order = finished.stream.makeAsyncIterator()
        #expect(await order.next() == "adapter released")
        #expect(await order.next() == "cancelled fixture-node/capture")
        #expect(await order.next() == "closed node")
        #expect(await client.closed)
    }

    private static func watch(_ check: @MainActor @Sendable () -> Bool) async {
        while !Task.isCancelled {
            let change = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
            if withObservationTracking({ check() }, onChange: { change.continuation.yield(()) }) { return }
            var iterator = change.stream.makeAsyncIterator()
            _ = await iterator.next()
        }
    }

    private func until(_ check: @escaping @MainActor @Sendable () -> Bool) async throws {
        try await withThrowingTaskGroup(of: Void.self) { group in
            group.addTask { await Self.watch(check) }
            group.addTask {
                try await Task.sleep(for: .seconds(5)) // Failure watchdog, not a completion signal.
                throw GatewayFailure.deadline
            }
            defer { group.cancelAll() }
            _ = try await group.next()
        }
    }
}
