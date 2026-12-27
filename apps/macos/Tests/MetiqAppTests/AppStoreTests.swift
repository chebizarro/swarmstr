import CryptoKit
import Foundation
import Observation
import Testing
@testable import MetiqApp
@testable import MetiqKit

actor FakeConnection: OperatorConnection {
    nonisolated let generation = UUID()
    nonisolated let grant: GatewayGrant
    nonisolated let pairedDeviceID: String?
    private let sessionGate: AsyncStream<Void>?
    private let stream = AsyncThrowingStream<GatewayEvent, any Error>.makeStream()
    private var subscribedNames: Set<String> = []
    private(set) var subscribeCount = 0
    private(set) var historyCalls = 0
    private(set) var closed = false
    private(set) var writes: [String] = []
    private(set) var lastAgentRequest: JSONValue?
    private let sessionRows: [JSONValue]
    let historyMarker: String?
    var pending: [JSONValue]
    var blockedHistory: CheckedContinuation<Void, Never>?
    private var holdHistory = false
    private var closeGate: AsyncStream<Void>?
    private var holdApprovals = false
    private var blockedApprovals: CheckedContinuation<Void, Never>?
    private let approvalRead = AsyncStream<Void>.makeStream()
    private var questions: [JSONValue] = []
    private let calls = AsyncStream<String>.makeStream()

    init(approvals: [JSONValue] = [], version: String = "0.1.0-alpha.11", scopes: String = "operator.admin", historyMarker: String? = nil, sessionRows: [JSONValue] = [], toolEvents: Bool = false,
         pairedDeviceID: String? = nil, sessionGate: AsyncStream<Void>? = nil, nativeBoard: Bool = false) throws {
        self.pairedDeviceID = pairedDeviceID
        self.sessionGate = sessionGate
        let outboxMethods = pairedDeviceID == nil ? "" : #", "chat.submit", "chat.submitStatus""#
        let boardMethods = nativeBoard ? #", "board.get""# : ""
        let boardEvents = nativeBoard ? #", "board.changed""# : ""
        let boardDescriptor = nativeBoard ? #", {"name":"board.get","scope":"operator.read"}"# : ""
        let toolNames = toolEvents ? #", "tool.start", "tool.progress", "tool.result", "tool.error""# : ""
        self.sessionRows = sessionRows
        pending = approvals
        self.historyMarker = historyMarker
        grant = try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: Data(#"{"type":"hello-ok","protocol":4,"server":{"connId":"fake","version":"\#(version)"},"auth":{"role":"operator","scopes":["\#(scopes)"]},"features":{"methods":["agent","sessions.list","events.subscribe","chat.history","exec.approval.list","exec.approval.resolve","question.get","question.list","question.resolve","chat.abort","tasks.list","tasks.get"\#(outboxMethods)\#(boardMethods)],"events":["sessions.changed","task","chat","exec.approval.requested","exec.approval.resolved","question.requested","question.resolved"\#(toolNames)\#(boardEvents)],"methodDescriptors":[{"name":"agent","scope":"operator.write"},{"name":"question.get","scope":"operator.questions"},{"name":"question.list","scope":"operator.questions"},{"name":"question.resolve","scope":"operator.questions"}\#(boardDescriptor)]}}"#.utf8)))
    }

    func subscribe(_ names: [String], buffer: Int) async throws -> AsyncThrowingStream<GatewayEvent, any Error> {
        subscribeCount += 1
        subscribedNames = Set(names)
        return stream.stream
    }
    func chatHistory(session: String, previous: ChatHistorySnapshot?) async throws -> ChatHistory {
        guard !subscribedNames.isEmpty else { throw GatewayFailure.protocolViolation }
        historyCalls += 1
        if holdHistory {
            holdHistory = false
            await withCheckedContinuation { continuation in
                blockedHistory = continuation
                calls.continuation.yield("history-blocked")
            }
        }
        return try ChatHistory(session: session, payload: .object(["entries": .array([.string(historyMarker ?? session)])]), requestedCursor: false)
    }
    func call(_ method: String, params: JSONValue?) async throws -> JSONValue? {
        guard !subscribedNames.isEmpty else { throw GatewayFailure.protocolViolation }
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
        case "sessions.list":
            if let sessionGate {
                calls.continuation.yield("sessions-blocked")
                for await _ in sessionGate { break }
            }
            return .object(["sessions": .array(sessionRows)])
        case "chat.history" where pairedDeviceID != nil:
            historyCalls += 1
            return .object(["cachePolicy": .string("allowed"), "messages": .array([])])
        case "chat.submit" where pairedDeviceID != nil:
            writes.append(method)
            calls.continuation.yield(method)
            return .object(["clientMessageId": params?["clientMessageId"] ?? .null,
                            "sessionKey": params?["sessionKey"] ?? .null, "state": .string("accepted"), "runId": .string("run")])
        case "agent":
            writes.append(method)
            lastAgentRequest = params
            return .object([:])
        default: writes.append(method); return .object([:])
        }
    }
    func close() async {
        stream.continuation.finish()
        if let gate = closeGate {
            calls.continuation.yield("closing")
            for await _ in gate {}
        }
        closed = true
    }
    func holdClose(on gate: AsyncStream<Void>) { closeGate = gate }
    func loseTransport() { stream.continuation.finish(throwing: GatewayFailure.transport) }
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
        guard subscribedNames.contains(name) else { return }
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

private actor RetryDial {
    let client: FakeConnection
    private(set) var attempts = 0

    init(_ client: FakeConnection) { self.client = client }

    func connect() throws -> FakeConnection {
        attempts += 1
        if attempts <= 8 { throw GatewayFailure.transport }
        if attempts == 9 { return client }
        throw GatewayFailure.permissionDenied
    }
}

@Suite(.timeLimit(.minutes(1))) @MainActor struct AppStoreTests {
    @Test func HistoryCoalescesWhileReadInFlight() async throws {
        let client = try FakeConnection()
        let (app, context, first) = try await makeStore(client)
        let second = WorkspaceState()
        second.bind(context)
        let target = WorkspaceDestination(session: "s")
        await client.blockHistory()
        first.navigate(target)
        #expect(await client.nextCall() == "history-blocked")
        second.navigate(target)
        await client.blockApprovals()
        await client.push("sessions.changed", .object([:]))
        await client.push("sessions.changed", .object([:]))
        await client.push("exec.approval.requested", .object([:]))
        await client.approvalsEntered()
        #expect(await client.historyCalls == 1)
        await client.blockHistory()
        await client.releaseHistory()
        #expect(await client.nextCall() == "history-blocked")
        #expect(await client.historyCalls == 2)
        await client.releaseHistory()
        await client.releaseApprovals(with: [])
        try await until { !first.readingHistory }
        #expect(await client.historyCalls == 2)
        #expect(first.history?.messages == second.history?.messages)
        _ = await app.shutdown()
    }

    private func makeProfile(_ port: Int = 8080) throws -> NativeProfile {
        try NativeProfile(id: UUID(), transport: .local, endpoint: "ws://127.0.0.1:\(port)/ws", credentialRef: UUID())
    }

    private func makeApp(_ rows: [NativeProfile], delay: @escaping DaemonContext.Delay = { try await Task.sleep(for: $0) },
                         connect: @escaping DaemonContext.Dial) async throws -> AppStore {
        let profiles = DaemonProfiles(store: NativeProfileStore()) { _ in MemoryDeviceVault() }
        for profile in rows { try await profiles.store.save(profile) }
        let app = AppStore(profiles: profiles, delay: delay, connect: connect)
        app.start()
        try await until { app.profiles.count == rows.count }
        #expect(app.contexts.isEmpty) // No saved selection in the fixture.
        return app
    }

    private func makeStore(_ client: FakeConnection) async throws -> (AppStore, DaemonContext, WorkspaceState) {
        let profile = try makeProfile()
        let app = try await makeApp([profile]) { _ in client }
        let context = try #require(app.activate(profile.id))
        let window = WorkspaceState()
        window.bind(context)
        try await until { context.phase == .connected }
        return (app, context, window)
    }

    @Test func NativeBoardEventInvalidatesBoardRead() async throws {
        let client = try FakeConnection(version: "v0.1.0-alpha.11.w75n1", nativeBoard: true)
        let (app, context, _) = try await makeStore(client)
        let revision = context.boardRevision
        await client.push("board.changed", .object(["sessionKey": .string("session")]))
        try await until { context.boardRevision > revision }
        _ = await app.shutdown()
    }

    @Test func OutboxLegacyComposerActuallyCallsAgent() async throws {
        let client = try FakeConnection()
        let (app, _, window) = try await makeStore(client)
        window.navigate(.init(session: "legacy"))
        #expect(!window.usesOutbox)
        #expect(window.send("online only", fence: window.fence))
        try await until { !window.sending }
        #expect(await client.writes == ["agent"])
        #expect(await app.shutdown().isEmpty)
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["METIQ_W74_MACOS_FIXTURE"] != nil))
    func DesktopTenancyTwoDaemons() async throws {
        struct Binding: Decodable { let endpoint, token, key, agent: String; let seed: UInt8 }
        let path = try #require(ProcessInfo.processInfo.environment["METIQ_W74_MACOS_FIXTURE"])
        let file = URL(fileURLWithPath: path)
        let bindings = try JSONDecoder().decode([Binding].self, from: Data(contentsOf: file))
        try #require(bindings.count == 2)
        let suite = "metiq-w74-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: suite))
        let root = file.deletingLastPathComponent().appending(path: "native-cache")
        defer { defaults.removePersistentDomain(forName: suite) }
        let cacheVault = CacheVaultFixture()
        let contexts = try bindings.map { fixture in
            let profile = try NativeProfile(id: UUID(), transport: .local, endpoint: fixture.endpoint, credentialRef: UUID())
            var seed = Data(repeating: 0, count: 32)
            seed[0] = fixture.seed
            let vault = MemoryDeviceVault(key: try Curve25519.Signing.PrivateKey(rawRepresentation: seed), token: fixture.token)
            let options = GatewayOptions(endpoint: try #require(URL(string: fixture.endpoint)),
                client: ClientMetadata(id: "contract-live", version: "test", platform: "test", mode: "cli"),
                scopes: ["operator.read", "operator.write"], vault: vault)
            DesktopStorageLifecycle.setChoice(true, for: profile, defaults: defaults)
            let cache = DesktopStorageLifecycle(profile: profile, root: root, defaults: defaults, vault: cacheVault)
            return DaemonContext(profile: profile, delay: { _ in throw CancellationError() },
                                 connect: { _ in try await GatewayConnection.dial(options) }, cache: cache)
        }
        let a = bindings[0], b = bindings[1]
        let window = WorkspaceState()
        do {
            contexts.forEach { $0.start() }
            try await until { contexts[0].sessions.contains { $0.id == a.key } && contexts[1].sessions.contains { $0.id == b.key } }
            window.bind(contexts[0]); window.navigate(.init(session: a.key))
            try await until { window.canQueue }
            let origin = window.presentation
            #expect(await window.enqueue("W74 native alpha canary", presentation: origin))
            window.bind(contexts[1]); window.navigate(.init(session: b.key))
            try await until { window.canQueue }
            #expect(!(await window.enqueue("W74 stale foreign draft", presentation: origin)))
            #expect(window.conversationAgent == b.agent)
            window.selectAgent(a.agent)
            #expect(await window.enqueue("W74 native beta canary", presentation: window.presentation))
            try await until { window.history?.messages.contains { $0["text"]?.string == "W74 native beta canary" } == true }
            window.bind(contexts[0]); window.navigate(.init(session: a.key))
            try await until { window.history?.messages.contains { $0["text"]?.string == "W74 native alpha canary" } == true }
            #expect(window.history?.messages.contains { $0["text"]?.string == "W74 native beta canary" } == false)
        } catch {
            for context in contexts { _ = await context.stop(quitting: true).value }
            throw error
        }
        for context in contexts { #expect(await context.stop(quitting: true).value.isEmpty) }
    }

    @Test func AgentSwitchDoesNotRetargetDraft() async throws {
        let client = try FakeConnection(sessionRows: [.object(["key": .string("bound"), "agentId": .string("alpha")])])
        let (app, context, window) = try await makeStore(client)
        try await until { context.sessions.count == 1 }
        window.navigate(.init(session: "bound"))
        let origin = try #require(window.fence)
        window.selectAgent("beta")
        #expect(window.matches(origin))
        #expect(window.send("bound draft", fence: origin))
        try await until { !window.sending }
        let request = await client.lastAgentRequest
        #expect(request?["session_id"]?.string == "bound")
        #expect(request?["agent_id"]?.string == "alpha")
        #expect(request?["message"]?.string == "bound draft")
        #expect(await app.shutdown().isEmpty)
    }

    @Test func selectionFencesLateHistoryAndChatGeneration() async throws {
        let client = try FakeConnection()
        let (app, _, window) = try await makeStore(client)
        await client.blockHistory()
        window.navigate(.init(session: "old"))
        #expect(await client.nextCall() == "history-blocked")
        window.navigate(.init(session: "current"))
        try await until { window.history?.sessionKey == "current" }
        await client.releaseHistory()
        func chat(_ seq: Int64, _ state: String, _ text: String) -> JSONValue {
            .object(["runId": .string("run"), "sessionKey": .string("current"), "seq": .integer(seq),
                     "state": .string(state), "deltaText": .string(text), "replace": .bool(true)])
        }
        await client.push("chat", chat(10, "delta", "stale"), generation: UUID())
        await client.push("chat", chat(1, "delta", "provisional"))
        try await until { window.previews["run"]?.text == "provisional" }
        await client.push("chat", chat(2, "delta", ""))
        try await until { window.previews["run"]?.text == "" }
        await client.push("chat", chat(3, "final", ""))
        await client.push("chat", chat(4, "delta", "late"))
        try await until { window.previews["run"]?.terminal == true }
        #expect(window.history?.sessionKey == "current")
        #expect(window.previews["run"]?.text == "")
        #expect(await app.shutdown().isEmpty)
        #expect(await client.closed)
        #expect(await client.writes.isEmpty)
    }

    @Test func FinishedSteeringReceiptDoesNotAcceptTheDraft() throws {
        let payload = try JSONDecoder().decode(JSONValue.self, from: Data(#"{"inputId":"send","runId":"old","status":"rejected","reason":"stale_run","receiptPersisted":false}"#.utf8))
        #expect(try WorkspaceState.steeringReceipt(payload, run: "old", input: "send") == false)
        #expect(throws: GatewayFailure.protocolViolation) { try WorkspaceState.steeringReceipt(payload, run: "successor", input: "send") }
    }

    @Test func ToolCardsSeparateTurnsAndKeepTheFirstTerminal() async throws {
        let client = try FakeConnection(toolEvents: true)
        let (app, _, store) = try await makeStore(client)
        store.navigate(WorkspaceDestination(session: "main"))
        func event(_ name: String, turn: String = "turn-1", session: String = "main",
                   generation: UUID? = nil, extra: [String: JSONValue] = [:]) -> GatewayEvent {
            let payload = extra.merging(["session_id": .string(session), "turn_id": .string(turn),
                                          "tool_call_id": .string("call"), "tool_name": .string("Example")]) { _, base in base }
            return GatewayEvent(generation: generation ?? client.generation,
                                push: GatewayPush(name: name, payload: .object(payload), sequence: nil, stateVersion: nil))
        }
        store.receive(event("tool.start", session: "other"))
        store.receive(event("tool.start", generation: UUID()))
        #expect(store.tools.isEmpty)
        store.receive(event("tool.progress", extra: ["data": .object(["message": .string("Preparing")])]))
        store.receive(event("tool.start"))
        store.receive(event("tool.result", extra: ["result": .string("Result")]))
        store.receive(event("tool.error", extra: ["error": .string("Late error")]))
        store.receive(event("tool.error", turn: "turn-2", extra: ["error": .string("Failed")]))
        let one = WorkspaceState.ToolKey(turn: "turn-1", call: "call")
        let two = WorkspaceState.ToolKey(turn: "turn-2", call: "call")
        #expect(store.toolOrder == [one, two])
        #expect(store.tools[one]?.status == .finished)
        #expect(store.tools[one]?.detail == "Result")
        #expect(store.tools[two]?.status == .failed)
        store.navigate(WorkspaceDestination(session: "other"))
        #expect(store.tools.isEmpty && store.toolOrder.isEmpty)
        #expect(await app.shutdown().isEmpty)
    }

    @Test func approvalsSurviveClientRestart() async throws {
        let row: JSONValue = .object(["id": .string("daemon-id"), "status": .string("pending"),
                                      "expiresAtMs": .integer(nowMS() + 60_000),
                                      "command": .string("echo example"), "allowedDecisions": .array([.string("deny")])])
        let first = try FakeConnection(approvals: [row])
        let (beforeApp, before, beforeWindow) = try await makeStore(first)
        try await until { before.approvals.count == 1 }
        let old = try #require(beforeWindow.fence)
        _ = await beforeApp.shutdown()
        let second = try FakeConnection(approvals: [row, row])
        let (afterApp, after, afterWindow) = try await makeStore(second)
        try await until { after.approvals.count == 1 }
        after.decide(try #require(after.approvals.first), decision: "deny", window: afterWindow, fence: old)
        _ = await afterApp.shutdown()
        #expect(await first.writes.isEmpty)
        #expect(await second.writes.isEmpty)
    }

    @Test func overlappingApprovalReadDiscardsSnapshot() async throws {
        func row(_ id: String) -> JSONValue {
            .object(["id": .string(id), "status": .string("pending"), "expiresAtMs": .integer(nowMS() + 60_000),
                     "command": .string("echo example"), "allowedDecisions": .array([.string("deny")])])
        }
        let client = try FakeConnection(approvals: [row("same")])
        let (app, store, window) = try await makeStore(client)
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
        store.decide(oldRow, decision: "deny", window: window, fence: try #require(window.fence))
        window.navigate(.init(session: "test"))
        try await until { store.questions.count == 1 }
        store.answer(try #require(store.questions.first), answers: ["q1": ["Continue"]], window: window, fence: try #require(window.fence))
        #expect(await client.nextCall() == "answer")
        try await until { !store.reading.contains(.questions) && store.questions.isEmpty && store.readErrors[.questions] == nil }
        _ = await app.shutdown()
        #expect(await client.writes == ["question.resolve"])
    }

    @Test func quitDuringCaptureReportsCancelled() async throws {
        let client = try FakeConnection()
        let (app, store, _) = try await makeStore(client)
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
        #expect(await app.shutdown().isEmpty)
        var order = finished.stream.makeAsyncIterator()
        #expect(await order.next() == "adapter released")
        #expect(await order.next() == "cancelled fixture-node/capture")
        #expect(await order.next() == "closed node")
        #expect(await client.closed)
    }

    @Test func MultiDaemonLateReplyFence() async throws {
        let a = try makeProfile(8080), b = try makeProfile(8081)
        let first = try FakeConnection(historyMarker: "A"), second = try FakeConnection(historyMarker: "B")
        let app = try await makeApp([a, b]) { $0.id == a.id ? first : second }
        let one = try #require(app.activate(a.id))
        let window = WorkspaceState(), sibling = WorkspaceState()
        window.bind(one); sibling.bind(one)
        try await until { one.phase == .connected }
        await first.blockHistory()
        window.navigate(.init(session: "shared-key"))
        #expect(await first.nextCall() == "history-blocked")
        let old = try #require(window.fence)
        sibling.navigate(.init(session: "sibling"))
        try await until { sibling.history?.sessionKey == "sibling" }
        let two = try #require(app.activate(b.id))
        window.bind(two)
        window.navigate(.init(session: "shared-key"))
        try await until { window.history?.sessionKey == "shared-key" }
        #expect(window.fence != old)
        #expect(!window.send("stale callback", fence: old))
        #expect(!sibling.send("wrong window", fence: old))
        #expect(one.phase == .connected && two.phase == .connected)
        #expect(await !first.closed)
        #expect(await !second.closed)
        await first.releaseHistory()
        _ = await one.stop().value  // The old read is drained before the assertion.
        #expect(window.context === two && window.history?.sessionKey == "shared-key")
        #expect(window.history?.messages == [.string("B")])
        #expect(await first.writes.isEmpty)
        #expect(await second.writes.isEmpty)
        _ = await app.shutdown()
    }

    @Test func WindowCloseKeepsSubscriptions() async throws {
        let client = try FakeConnection()
        let (app, context, window) = try await makeStore(client)
        let id = context.profile.id
        let second = WorkspaceState()
        second.bind(app.activate(id))
        #expect(second.context === context)
        window.close()
        second.close()
        #expect(await !client.closed)
        let row: JSONValue = .object(["id": .string("background"), "status": .string("pending"),
                                      "expiresAtMs": .integer(nowMS() + 60_000),
                                      "command": .string("echo example"), "allowedDecisions": .array([.string("deny")])])
        await client.releaseApprovals(with: [row])
        await client.push("exec.approval.requested", .null)
        try await until { context.approvals.first?.id == "background" }
        let reopened = WorkspaceState()
        reopened.bind(app.activate(id))
        #expect(reopened.context === context)
        #expect(await client.subscribeCount == 1)
        _ = await app.shutdown()
    }

    @Test func QuitDrainsContexts() async throws {
        let a = try makeProfile(8080), b = try makeProfile(8081)
        let first = try FakeConnection(), second = try FakeConnection()
        let app = try await makeApp([a, b]) { $0.id == a.id ? first : second }
        let one = try #require(app.activate(a.id)), two = try #require(app.activate(b.id))
        try await until { one.phase == .connected && two.phase == .connected }
        let window = WorkspaceState()
        window.bind(two)
        await second.blockHistory()
        window.navigate(.init(session: "pending"))
        #expect(await second.nextCall() == "history-blocked")
        let close = AsyncStream<Void>.makeStream()
        await second.holdClose(on: close.stream)
        var finished = false
        let quit = Task {
            let failures = await app.shutdown()
            finished = true
            return failures
        }
        #expect(await second.nextCall() == "closing")
        #expect(one.phase == .quitting && two.phase == .quitting)
        #expect(window.fence == nil)
        #expect(app.activate(a.id) == nil)
        #expect(!finished)
        await second.releaseHistory()
        close.continuation.finish()
        #expect(await quit.value.isEmpty)
        #expect(await first.closed)
        #expect(await second.closed)
        #expect(window.history == nil)
        #expect(await first.writes.isEmpty)
        #expect(await second.writes.isEmpty)
    }

    @Test func ReconnectResumesAfterNetworkEvent() async throws {
        let client = try FakeConnection()
        let profile = try makeProfile()
        let delays = AsyncStream<(Duration, AsyncStream<Void>.Continuation)>.makeStream()
        let dial = RetryDial(client)
        let app = try await makeApp([profile], delay: { duration in
            let gate = AsyncStream<Void>.makeStream()
            delays.continuation.yield((duration, gate.continuation))
            for await _ in gate.stream {}
        }, connect: { _ in try await dial.connect() })
        let context = try #require(app.activate(profile.id))
        var next = delays.stream.makeAsyncIterator()
        let expected: [Duration] = [.milliseconds(250), .milliseconds(500), .seconds(1), .seconds(2),
                                    .seconds(4), .seconds(8), .seconds(8), .seconds(8)]
        for (index, duration) in expected.enumerated() {
            let wait = try #require(await next.next())
            #expect(wait.0 == duration)
            #expect(context.phase == .reconnecting)
            if index == expected.count - 1 { app.networkChanged() } // Do not release the old timer.
            else { wait.1.finish() }
        }
        try await until { context.phase == .connected }
        #expect(await dial.attempts == 9)
        await client.loseTransport()
        let reset = try #require(await next.next())
        #expect(reset.0 == .milliseconds(250))
        reset.1.finish()
        try await until { context.phase == .denied }
        app.networkChanged()
        _ = await app.shutdown()
        #expect(await dial.attempts == 10)
    }

    @Test func pendingReviewIsClaimedOncePerReadyConnection() async throws {
        let firstGate = AsyncStream<Void>.makeStream()
        let secondGate = AsyncStream<Void>.makeStream()
        let first = try FakeConnection(sessionGate: firstGate.stream)
        let second = try FakeConnection(sessionGate: secondGate.stream)
        let peers = AsyncStream<FakeConnection>.makeStream()
        peers.continuation.yield(first)
        peers.continuation.yield(second)
        peers.continuation.finish()
        let delay = AsyncStream<AsyncStream<Void>.Continuation>.makeStream()
        let context = DaemonContext(profile: try makeProfile(), delay: { _ in
            let gate = AsyncStream<Void>.makeStream()
            delay.continuation.yield(gate.continuation)
            for await _ in gate.stream {}
        }, connect: { _ in
            var next = peers.stream.makeAsyncIterator()
            guard let peer = await next.next() else { throw GatewayFailure.permissionDenied }
            return peer
        })
        context.start()
        #expect(await first.nextCall() == "sessions-blocked")
        let original = try #require(context.fence)
        #expect(!context.claimPendingReview(fence: original, hasRows: false))
        #expect(context.claimPendingReview(fence: original, hasRows: true))
        #expect(!context.claimPendingReview(fence: original, hasRows: true))
        firstGate.continuation.finish()
        await first.loseTransport()
        var backoffs = delay.stream.makeAsyncIterator()
        let retry = try #require(await backoffs.next())
        #expect(!context.claimPendingReview(fence: original, hasRows: true))
        retry.finish()
        #expect(await second.nextCall() == "sessions-blocked")
        let reconnected = try #require(context.fence)
        #expect(!context.claimPendingReview(fence: original, hasRows: true))
        #expect(context.claimPendingReview(fence: reconnected, hasRows: true))
        #expect(!context.claimPendingReview(fence: reconnected, hasRows: true))
        secondGate.continuation.finish()
        _ = await context.stop(quitting: true).value
        #expect(await first.writes.isEmpty)
        #expect(await second.writes.isEmpty)
    }

    @Test func generatedRoutesAndBuildGates() throws {
        #expect(DesktopContract.Route.allCases.count == 10)
        let current = try FakeConnection()
        #expect(FeatureAvailability(.feature_history, grant: current.grant) == .available)
        #expect(FeatureAvailability(.feature_task_edit, grant: current.grant) == .unsupported)
        let newer = try FakeConnection(version: "v0.1.0-alpha.12+test")
        let old = try FakeConnection(version: "0.1.0-alpha.9")
        let unversioned = try FakeConnection(version: "dev")
        let readOnly = try FakeConnection(scopes: "operator.read")
        #expect(FeatureAvailability(.feature_history, grant: newer.grant) == .available)
        #expect(FeatureAvailability(.feature_history, grant: old.grant) == .unsupported)
        #expect(FeatureAvailability(.feature_history, grant: unversioned.grant) == .unsupported)
        #expect(FeatureAvailability(.feature_legacy_composer, grant: readOnly.grant) == .denied)
    }

    @Test func PaletteDestinationsNeverWrite() async throws {
        let client = try FakeConnection(sessionRows: [.object(["key": .string("bound"), "agentId": .string("alpha")])])
        let (app, context, workspace) = try await makeStore(client)
        try await until { context.sessionsReconciled }
        let routes = DesktopContract.Route.allCases.map { PaletteRow(label: $0.rawValue, profile: nil, destination: .init($0)) }
        let rows = routes + [
            .init(label: "Daemon", profile: context.profile.id, destination: .init(.route_overview)),
            .init(label: "Agent", profile: context.profile.id, destination: .init(session: "bound")),
            .init(label: "Session", profile: context.profile.id, destination: .init(session: "bound"))
        ]
        for row in rows {
            row.select(in: workspace, context: app.navigationContext)
            #expect(workspace.destination == row.destination)
        }
        try await until { workspace.history != nil }
        #expect(await client.writes.isEmpty)
        _ = await app.shutdown()
    }

    @Test func TerminalFloodDoesNotDropChat() async throws {
        let peer = try FixturePeer(tls: false, terminalFlood: true)
        defer { peer.close() }
        let profile = try peer.profile(.local)
        let vault = MemoryDeviceVault()
        _ = await vault.createKey()
        await vault.storeDeviceToken("fixture-device-token")
        let profiles = DaemonProfiles(store: NativeProfileStore(), bootstrapReader: { _ in
            Issue.record("Terminal fixture must not use the bootstrap file")
            return nil
        }) { _ in vault }
        let retry = AsyncStream<Void>.makeStream()
        let context = DaemonContext(profile: profile, delay: { _ in
            // Hold reconnect until teardown; this test checks the original sockets.
            for await _ in retry.stream {}
            throw CancellationError()
        }, connect: { try await profiles.connect($0) })
        context.start()
        do {
            try await until { context.phase == .connected }
            let original = try #require(context.fence)
            let terminal = context.terminal
            terminal.start()
            try await until { terminal.ready }
            let open = Task { await terminal.open(agent: "") }
            context.refreshHistory("shared")
            try await until {
                context.historyQuery("shared")?.display?.messages.first?["text"]?.string == "Chat during terminal stream"
            }
            #expect(terminal.opening)
            #expect(context.fence == original)

            // The second history RPC releases the rest of the flood. The peer
            // only answers after the native client closes the terminal socket.
            context.refreshHistory("after-overflow")
            try await until {
                context.historyQuery("after-overflow")?.display?.messages.first?["text"]?.string == "Chat after terminal overflow"
                    && !terminal.ready
            }
            #expect(await open.value == nil)
            #expect(context.fence == original)
        } catch {
            Issue.record("""
                Terminal flood stalled: \(error); operator=\(context.phase) \(context.notice ?? ""), \
                terminal=\(context.terminal.message), history=\(context.historyQuery("shared")?.error ?? ""), \
                post-flood=\(context.historyQuery("after-overflow")?.error ?? "")
                """)
            _ = await context.stop().value
            return
        }
        #expect(await context.stop().value.isEmpty)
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
