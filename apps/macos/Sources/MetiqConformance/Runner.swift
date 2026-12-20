import CryptoKit
import Foundation
import MetiqKit

struct CheckFailure: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) { self.description = description }
}

func check(_ ok: Bool, _ context: String) throws {
    if !ok { throw CheckFailure(context) }
}

@main struct Runner {
    static func main() async throws {
        let args = Array(CommandLine.arguments.dropFirst())
        guard args.count >= 3, let endpoint = URL(string: args[1]), endpoint.scheme == "ws",
              endpoint.host() == "127.0.0.1" else { throw CheckFailure("expected a loopback fixture endpoint") }
        switch args[0] {
        case "trace":
            guard args.count == 5, let start = Int(args[3]), let end = Int(args[4]) else {
                throw CheckFailure("expected a trace client-step range")
            }
            try await runTrace(endpoint: endpoint, path: args[2], start: start, end: end)
        case "node-test":
            try await runNodeFixture(endpoint: endpoint, token: args[2])
        case "live":
            guard args.count == 3, let control = URL(string: args[2]), control.scheme == "http", control.host() == "127.0.0.1" else {
                throw CheckFailure("expected a loopback model control endpoint")
            }
            try await runLive(endpoint: endpoint, releaseModel: control)
        default: throw CheckFailure("unknown fixture mode")
        }
    }
}

// The Go harness owns both HTTP fixtures. Never follow a redirect, even in tests.
private final class NoFixtureRedirect: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

func fixtureBarrier(_ url: URL) async throws {
    let cfg = URLSessionConfiguration.ephemeral
    cfg.connectionProxyDictionary = [:]
    cfg.httpCookieStorage = nil
    cfg.urlCredentialStorage = nil
    let session = URLSession(configuration: cfg, delegate: NoFixtureRedirect(), delegateQueue: nil)
    defer { session.invalidateAndCancel() }
    let (_, response) = try await session.data(from: url)
    try check((response as? HTTPURLResponse)?.statusCode == 204, "fixture barrier rejected")
}

struct TraceStep: Decodable, Sendable {
    let side: String
    let op: String
    let id, method, event, error, session, kind, text, state: String?
    let generation, min, max, buffer, count: Int?
    let scopes, events: [String]?
    let role: GatewayRole?
    let params, payload: JSONValue?
    let binary: String?
    let terminal, interrupted: Bool?
}

func expect<T>(_ errorName: String?, operation: () async throws -> T) async throws -> T? {
    do {
        let value = try await operation()
        try check(errorName == nil, "expected \(errorName ?? "") but succeeded")
        return value
    } catch {
        if let expected = errorName {
            let reason = error as? GatewayFailure
            if (expected == "cancelled" && error is CancellationError) ||
                (expected == "indeterminate" && reason == .indeterminate) ||
                (expected == "read-limit" && reason == .readLimit) ||
                (expected == "protocol" && reason == .protocolViolation) ||
                (error as? GatewayRejection)?.code == expected { return nil }
        }
        throw error
    }
}

func runTrace(endpoint: URL, path: String, start: Int, end: Int) async throws {
    let lines = try String(contentsOfFile: path, encoding: .utf8).split(separator: "\n")
    let steps = try lines.map { try JSONDecoder().decode(TraceStep.self, from: Data($0.utf8)) }.filter { $0.side == "client" }
    var connection: GatewayConnection?
    var first: GatewayConnection?
    var events: AsyncThrowingStream<GatewayEvent, any Error>.Iterator?
    var preview: ChatPreview?
    var history: ChatHistorySnapshot?
    try check(start >= 0 && end >= start && end <= steps.count, "invalid trace range")
    var dialNumber = steps.prefix(start).filter { $0.op == "dial" }.count
    var calls: [String: Task<JSONValue?, any Error>] = [:]
    let profiles = NativeProfileStore()
    var capture: (node: String, run: String, generation: UUID, task: Task<Bool, Never>,
                  source: AsyncStream<Void>.Continuation)?
    do {
        for i in start..<end {
            let step = steps[i]
            do {
                if step.op == "profileSave" {
                    guard let record = step.params else { throw CheckFailure("missing profile") }
                    do {
                        let profile = try JSONDecoder().decode(NativeProfile.self, from: JSONEncoder().encode(record))
                        try await profiles.save(profile)
                    } catch {
                        if step.error == "profile", error is NativeProfileError || error is DecodingError { continue }
                        throw error
                    }
                    try check(step.error == nil, "invalid profile was accepted")
                    continue
                }
                if step.op == "profileLoad" || step.op == "profileRemove" {
                    guard let id = step.id.flatMap(UUID.init(uuidString:)) else { throw CheckFailure("missing profile ID") }
                    if step.op == "profileRemove" { try await profiles.remove(id); continue }
                    if let profile = try await profiles.load(id) {
                        let row = try JSONDecoder().decode(JSONValue.self, from: JSONEncoder().encode(profile))
                        try check(step.error == nil && row == step.payload, "unexpected stored profile")
                    } else {
                        try check(step.error == "profile-not-found", "missing profile")
                    }
                    continue
                }
                if step.op == "dial" {
                    dialNumber += 1
                    let role = step.role ?? .operator
                    let key = try Curve25519.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 32))
                    let vault = role == .node ? MemoryDeviceVault(key: key) : nil
                    let options = GatewayOptions(endpoint: endpoint, client: .init(id: "contract", version: "test", platform: "test", mode: "cli"),
                                                 role: role, scopes: role == .node ? [] : ["operator.read", "operator.admin"], vault: vault) {
                        GatewayCredentials(token: "trace")
                    }
                    // Legacy range success is Go-only. Swift sends [4,4] on
                    // both sockets in version-skew.jsonl and rejects both v3 hellos.
                    let wanted = step.min != nil || step.max != nil ? "protocol" : step.error
                    if let next = try await expect(wanted, operation: {
                        if let previous = connection {
                            try check(await previous.closeReason == .transport, "trace expected a transient disconnect")
                            return try await GatewayConnection.reconnect(options, after: .transport)
                        }
                        return try await GatewayConnection.dial(options)
                    }) {
                        connection = next
                        first = first ?? next
                        preview = ChatPreview(generation: next.generation)
                        try check(next.grant.role == role && next.grant.scopes == (step.scopes ?? []), "wrong grants")
                    }
                    continue
                }
                if step.op == "close", connection == nil { continue } // Legacy half of the skew trace.
                guard let c = connection else { throw CheckFailure("step needs a live connection") }
                switch step.op {
                case "capture":
                    guard capture == nil, c.grant.role == .node, let node = step.params?["node_id"]?.string,
                          let run = step.params?["run_id"]?.string else { throw CheckFailure("invalid fixture capture") }
                    let (stream, source) = AsyncStream.makeStream(of: Void.self)
                    let task = Task {
                        var frames = stream.makeAsyncIterator()
                        _ = await frames.next()
                        return Task.isCancelled
                    }
                    capture = (node, run, c.generation, task, source)
                case "quitCapture":
                    guard let active = capture, active.generation == c.generation else {
                        throw CheckFailure("no active capture at Quit")
                    }
                    active.task.cancel()
                    let cancelled = await active.task.value
                    try check(cancelled, "capture did not finish as cancelled")
                    capture = nil
                    try await c.reportCancelledCapture(nodeID: active.node, runID: active.run)
                    await c.close()
                case "subscribe":
                    events = try await c.subscribe(step.events ?? [], buffer: step.buffer ?? 32, checkAdmission: false).makeAsyncIterator()
                case "start":
                    guard let id = step.id, let method = step.method, calls[id] == nil else { throw CheckFailure("invalid start") }
                    calls[id] = Task { try await c.request(method, params: step.params) }
                case "seen":
                    guard let id = step.id, var url = URLComponents(url: endpoint, resolvingAgainstBaseURL: false) else {
                        throw CheckFailure("invalid seen step")
                    }
                    url.scheme = "http"
                    url.path = "/seen"
                    url.queryItems = [URLQueryItem(name: "generation", value: String(step.generation ?? dialNumber)), URLQueryItem(name: "id", value: id)]
                    guard let barrier = url.url else { throw CheckFailure("invalid seen URL") }
                    try await fixtureBarrier(barrier)
                case "cancel":
                    guard let id = step.id, let task = calls[id] else { throw CheckFailure("unknown call") }
                    task.cancel()
                case "await":
                    guard let id = step.id, let task = calls.removeValue(forKey: id) else { throw CheckFailure("unknown call") }
                    let got = try await expect(step.error) { try await task.value }
                    try check(step.payload == nil || got == step.payload, "wrong response payload")
                case "call":
                    guard let method = step.method else { throw CheckFailure("missing method") }
                    let got = try await expect(step.error) { try await c.request(method, params: step.params, artifact: step.binary.map { Data($0.utf8) }) }
                    try check(step.payload == nil || got == step.payload, "wrong response payload")
                case "event":
                    guard let event = try await events?.next() else { throw CheckFailure("missing event") }
                    try check(event.generation == c.generation && event.push.name == step.event, "wrong event generation/name")
                    try check(step.payload == nil || event.push.payload == step.payload, "wrong event payload")
                    if step.event == "chat" {
                        _ = try preview?.apply(event)
                        try check(preview?.text == (step.text ?? "") && preview?.last?.state.rawValue == step.state &&
                                  preview?.terminal == (step.terminal ?? false), "wrong chat preview")
                    }
                case "history":
                    guard let session = step.session else { throw CheckFailure("missing session") }
                    let params = try ChatHistory.params(session: session, previous: history, useDelta: c.grant.chatHistoryDelta)
                    let result = try ChatHistory(session: session, payload: try await c.request("chat.history", params: params), requestedCursor: params["cursor"] != nil)
                    try check(result.kind.rawValue == step.kind && result.messages.count == step.count, "wrong history")
                    history = try result.reconciling(history)
                case "interrupt":
                    preview?.interrupt()
                    try check(preview?.interrupted == step.interrupted, "wrong interrupt state")
                case "closed":
                    let reason = await c.waitForClose()
                    if step.error == "closed" { try check(reason == .closed, "wrong local close reason") }
                    if step.error == "overflow" || step.error == "resync" { try check(reason == .overflow, "wrong resync reason: \(reason)") }
                case "stale":
                    guard let first else { throw CheckFailure("no old generation") }
                    try check(first.generation != c.generation, "reused generation")
                    do {
                        _ = try await first.request("sessions.list")
                        throw CheckFailure("stale generation accepted a request")
                    } catch is GatewayFailure { }
                case "close": await c.close(); await c.close()
                default: throw CheckFailure("unknown trace operation \(step.op)")
                }
            } catch { throw CheckFailure("trace step \(i + 1) \(step.op): \(error)") }
        }
        try check(calls.isEmpty, "trace left unawaited calls")
        try check(capture == nil, "trace left an active capture")
        await connection?.close()
    } catch {
        capture?.task.cancel()
        _ = await capture?.task.value
        for task in calls.values { task.cancel() }
        await connection?.close()
        for task in calls.values { _ = await task.result }
        throw error
    }
}
