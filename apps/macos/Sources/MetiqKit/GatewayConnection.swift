import CryptoKit
import Foundation

public struct GatewayOptions: Sendable {
    public let endpoint: URL
    public let client: ClientMetadata
    public let role: GatewayRole
    public let scopes: [String]
    public let caps, commands: [String]
    public let vault: (any DeviceVault)?
    public let credentials: @Sendable () async throws -> GatewayCredentials

    /// If no credential callback is supplied, dial with the vault's device token.
    /// A callback must return a fresh credential selection for every dial.
    public init(endpoint: URL, client: ClientMetadata, role: GatewayRole = .operator, scopes: [String],
                vault: (any DeviceVault)? = nil, caps: [String] = [], commands: [String] = [], credentials: (@Sendable () async throws -> GatewayCredentials)? = nil) {
        self.endpoint = endpoint
        self.client = client
        self.role = role
        self.scopes = scopes
        self.caps = caps
        self.commands = commands
        self.vault = vault
        self.credentials = credentials ?? { GatewayCredentials(deviceToken: try await vault?.loadDeviceToken()) }
    }
}

public struct GatewayEvent: Sendable {
    public let generation: UUID
    public let push: GatewayPush
}

/// One admitted socket generation. Close it explicitly (or use `withConnection`).
/// All responses and events belong to this instance; a fresh dial never reuses
/// its waiters, subscriptions, request IDs, or tasks.
public actor GatewayConnection {
    public nonisolated let generation = UUID()
    public nonisolated let grant: GatewayGrant
    package nonisolated let pairedDeviceID: String?
    private let wire: WebSocket
    private var reader: Task<Void, Never>?
    private var writer: Task<Void, Never>?
    private var pending: [String: Pending] = [:]
    private var outbox: [(id: String, message: URLSessionWebSocketTask.Message)] = []
    private var subscription: Subscription?
    private var changingSubscription = false
    public private(set) var closeReason: GatewayFailure?

    private struct Pending {
        var reply: CheckedContinuation<JSONValue?, any Error>?
        var started = false
    }
    private struct Subscription {
        let names: Set<String>
        let sink: AsyncThrowingStream<GatewayEvent, any Error>.Continuation
    }
    private struct Challenge: Decodable { let nonce: String; let ts: Int64 }
    private struct Connect: Encodable {
        let minProtocol = 4
        let maxProtocol = 4
        let client: ClientMetadata
        let role: GatewayRole
        let scopes: [String]
        let caps, commands: [String]?
        let auth: GatewayCredentials
        let device: SignedDevice?
    }

    private init(wire: WebSocket, grant: GatewayGrant, pairedDeviceID: String?) {
        self.wire = wire
        self.grant = grant
        self.pairedDeviceID = pairedDeviceID
    }

    deinit { wire.close() }

    public static func dial(_ options: GatewayOptions, handshakeDeadline: Duration = .seconds(10)) async throws -> GatewayConnection {
        try WebSocket.validate(options.endpoint)
        let auth = try await options.credentials()
        let key = try await options.vault?.loadKey()
        if options.vault != nil && key == nil { throw DeviceVaultError.missingIdentity }
        if let code = auth.bootstrapToken {
            guard !wireTrim(code).isEmpty, auth.token == nil, auth.deviceToken == nil,
                  auth.password == nil, key != nil, !options.scopes.isEmpty else { throw GatewayFailure.invalidRequest }
        }
        guard [options.client.id, options.client.version, options.client.platform, options.client.mode]
            .allSatisfy({ !wireTrim($0).isEmpty }) else { throw GatewayFailure.invalidRequest }
        try Task.checkCancellation()
        let wire = WebSocket(options.endpoint)
        do {
            let grant = try await withTaskCancellationHandler {
                try await withThrowingTaskGroup(of: GatewayGrant.self) { group in
                    let credentials = auth
                    group.addTask {
                        let hello = try await handshake(wire, options, credentials, key: key)
                        let grant = try GatewayGrant(hello: hello)
                        guard grant.role == options.role else { throw GatewayFailure.permissionDenied }
                        if let token = hello.auth?.deviceToken, !wireTrim(token).isEmpty, let vault = options.vault {
                            do { try await vault.storeDeviceToken(token) }
                            catch { throw GatewayFailure.pairingIncomplete }
                        } else if credentials.bootstrapToken != nil { throw GatewayFailure.pairingIncomplete }
                        return grant
                    }
                    group.addTask {
                        try await Task.sleep(for: handshakeDeadline)
                        throw GatewayFailure.deadline
                    }
                    defer { group.cancelAll() }
                    do {
                        guard let grant = try await group.next() else { throw CancellationError() }
                        return grant
                    } catch {
                        wire.close()
                        if Task.isCancelled { throw CancellationError() }
                        throw error
                    }
                }
            } onCancel: { wire.close() }
            try Task.checkCancellation()
            let paired = auth.deviceToken.flatMap { wireTrim($0).isEmpty ? nil : key }
            let connection = GatewayConnection(wire: wire, grant: grant,
                                               pairedDeviceID: paired.map { gatewayDeviceID($0.publicKey.rawRepresentation) })
            await connection.startReader()
            return connection
        } catch {
            wire.close()
            throw error
        }
    }

    private static func handshake(_ wire: WebSocket, _ options: GatewayOptions, _ credentials: GatewayCredentials,
                                  key: Curve25519.Signing.PrivateKey?) async throws -> Hello {
        guard case .event(let event) = try await wire.receive(), event.name == "connect.challenge",
              let challenge = try? event.payload?.decode(Challenge.self),
              !wireTrim(challenge.nonce).isEmpty, challenge.ts >= 0 else { throw GatewayFailure.protocolViolation }
        var auth = credentials
        auth.nonce = challenge.nonce
        let timestamp = Int64(Date().timeIntervalSince1970 * 1000)
        let device = try key.map {
            try SignedDevice.sign(key: $0, client: options.client, role: options.role, scopes: options.scopes,
                                  signedAt: timestamp, auth: auth, nonce: challenge.nonce)
        }
        let connect = Connect(client: options.client, role: options.role, scopes: options.scopes,
                              caps: options.caps.isEmpty ? nil : options.caps,
                              commands: options.commands.isEmpty ? nil : options.commands, auth: auth, device: device)
        let id = UUID().uuidString
        try await wire.send(encodeRequest(GatewayRequest(id: id, method: "connect", params: try .encode(connect))))
        guard case .response(let replyID, let result) = try await wire.receive(), replyID == id else {
            throw GatewayFailure.protocolViolation
        }
        let payload = try result.get()
        guard let hello = try? payload?.decode(Hello.self) else { throw GatewayFailure.protocolViolation }
        return hello
    }

    public static func withConnection<T: Sendable>(_ options: GatewayOptions,
                                                   operation: (GatewayConnection) async throws -> T) async throws -> T {
        let connection = try await dial(options)
        return try await withTaskCancellationHandler {
            do {
                let result = try await operation(connection)
                await connection.close()
                return result
            } catch {
                await connection.close()
                throw error
            }
        } onCancel: {
            // Wake even an operation suspended in an RPC or consuming events.
            connection.wire.close()
        }
    }

    /// Backoff is caller-owned. Only transport/deadline failures are retried;
    /// trust, auth, protocol and overflow require an explicit caller decision.
    /// An explicit bootstrap redemption must never be retried through this API.
    public static func reconnect(_ options: GatewayOptions, after failure: GatewayFailure,
                                 attempts: Int = 6) async throws -> GatewayConnection {
        guard failure == .transport || failure == .deadline else { throw failure }
        guard attempts > 0 else { throw failure }
        let safe = GatewayOptions(endpoint: options.endpoint, client: options.client, role: options.role,
                                  scopes: options.scopes, vault: options.vault) {
            let credentials = try await options.credentials()
            guard credentials.bootstrapToken == nil else { throw GatewayFailure.invalidRequest }
            return credentials
        }
        var delay: Duration = .milliseconds(250)
        var last = failure
        for _ in 0..<attempts {
            // Reconnect backoff, not a delivery/completion timer.
            try await Task.sleep(for: delay)
            do { return try await dial(safe) }
            catch let reason as GatewayFailure where reason == .transport || reason == .deadline { last = reason }
            delay = min(delay * 2, .seconds(8))
        }
        throw last
    }

    /// Send canonical params for an advertised method. On cancellation only the
    /// waiter is removed; the server may still finish the operation.
    public func call(_ method: String, params: JSONValue? = nil) async throws -> JSONValue? {
        if let closeReason { throw closeReason }
        try grant.require(method)
        guard !["connect", "events.subscribe", "events.unsubscribe"].contains(method) else {
            throw GatewayFailure.invalidRequest
        }
        return try await request(method, params: try DesktopRequests.validate(method, params))
    }

    // Also used by the shared wire-only trace fixtures, which deliberately do
    // not model the daemon's complete advertised method catalog or ACLs.
    public func uploadNodeArtifact(params: JSONValue, bytes: Data) async throws -> JSONValue? {
        try grant.require("node.artifact.upload")
        return try await request("node.artifact.upload", params: params, artifact: bytes)
    }

    package func request(_ method: String, params: JSONValue? = nil, artifact: Data? = nil) async throws -> JSONValue? {
        try Task.checkCancellation()
        if let closeReason { throw closeReason }
        guard pending.count < 64 else { throw GatewayFailure.busy }
        let id = UUID().uuidString
        let text = try encodeRequest(GatewayRequest(id: id, method: method, params: params))
        let message: URLSessionWebSocketTask.Message
        let size: Int
        if let artifact {
            guard method == "node.artifact.upload", (1...(512 << 10)).contains(artifact.count),
                  text.utf8.count <= 4096 else { throw GatewayFailure.invalidRequest }
            var binary = Data(text.utf8)
            binary.append(10)
            binary.append(artifact)
            size = binary.count
            message = .data(binary)
        } else {
            size = text.utf8.count
            message = .string(text)
        }
        if size > min(grant.maxPayload ?? WebSocket.readLimit, WebSocket.readLimit) {
            throw GatewayFailure.invalidRequest
        }
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                pending[id] = Pending(reply: continuation)
                outbox.append((id, message))
                startWriter()
            }
        } onCancel: { Task { await self.cancel(id) } }
    }

    /// Install the receive buffer before sending subscribe. Each connection has
    /// one subscription, with one consumer. Close the generation if its consumer
    /// is cancelled; it cannot safely be reused after missing notifications.
    public func subscribe(_ names: [String], buffer: Int = 32) async throws -> AsyncThrowingStream<GatewayEvent, any Error> {
        try await subscribe(names, buffer: buffer, checkAdmission: true)
    }

    package func subscribe(_ names: [String], buffer: Int, checkAdmission: Bool) async throws -> AsyncThrowingStream<GatewayEvent, any Error> {
        if let closeReason { throw closeReason }
        guard subscription == nil, !changingSubscription else { throw GatewayFailure.busy }
        guard (1...32).contains(buffer), !names.isEmpty,
              Set(names).count == names.count, names.allSatisfy({ grant.events.contains($0) }) else {
            throw GatewayFailure.invalidRequest
        }
        if checkAdmission { try grant.require("events.subscribe") }
        changingSubscription = true
        defer { changingSubscription = false }
        let (stream, sink) = AsyncThrowingStream<GatewayEvent, any Error>.makeStream(bufferingPolicy: .bufferingOldest(buffer))
        sink.onTermination = { [weak self] termination in
            if case .cancelled = termination { Task { await self?.close() } }
        }
        subscription = Subscription(names: Set(names), sink: sink)
        do {
            let reply = try await request("events.subscribe", params: .object(["events": .array(names.map(JSONValue.string))]))
            try checkSubscriptions(reply, contains: names)
            return stream
        } catch {
            // The server may have accepted a subscription we can no longer use.
            terminate((error as? GatewayFailure) ?? .closed)
            throw error
        }
    }

    public func unsubscribe() async throws {
        if let closeReason { throw closeReason }
        guard !changingSubscription else { throw GatewayFailure.busy }
        guard let sub = subscription else { return }
        try grant.require("events.unsubscribe")
        changingSubscription = true
        defer { changingSubscription = false }
        do {
            let reply = try await request("events.unsubscribe", params: .object(["events": .array(sub.names.sorted().map(JSONValue.string))]))
            try checkSubscriptions(reply, contains: [])
            guard reply?["events"]?.array?.allSatisfy({ $0.string.map(sub.names.contains) == false }) == true else {
                throw GatewayFailure.protocolViolation
            }
            subscription = nil
            sub.sink.finish()
        } catch {
            terminate((error as? GatewayFailure) ?? .closed)
            throw error
        }
    }

    private func checkSubscriptions(_ reply: JSONValue?, contains names: [String]) throws {
        guard let events = reply?["events"]?.array, events.allSatisfy({ $0.string != nil }),
              Set(names).isSubset(of: Set(events.compactMap(\.string))) else { throw GatewayFailure.protocolViolation }
    }

    /// Report a finished adapter cancellation on its original node connection.
    /// The shutdown owner must await this before closing; never replay on reconnect.
    public func reportCancelledCapture(nodeID: String, runID: String) async throws {
        guard grant.role == .node, !nodeID.isEmpty, !runID.isEmpty else { throw GatewayFailure.invalidRequest }
        guard grant.methods.contains("node.invoke.result") else { throw GatewayFailure.unsupported }
        let receipt = try await request("node.invoke.result", params: .object([
            "node_id": .string(nodeID), "run_id": .string(runID),
            "status": .string("cancelled"), "error": .string("cancelled"),
        ]))
        guard receipt?["ok"]?.bool == true, receipt?["node_id"]?.string == nodeID,
              receipt?["run_id"]?.string == runID, receipt?["status"]?.string == "cancelled",
              receipt?["error"]?.string == "cancelled" else { throw GatewayFailure.protocolViolation }
    }

    public func waitForClose() async -> GatewayFailure {
        await reader?.value
        return closeReason ?? .closed
    }

    public func close() async {
        terminate(.closed)
        await reader?.value
        await writer?.value
    }

    private func startReader() {
        reader = Task { [weak self, wire] in
            do {
                while !Task.isCancelled {
                    let frame = try await wire.receive()
                    guard let self, try await self.dispatch(frame) else { break }
                }
            } catch {
                await self?.terminate((error as? GatewayFailure) ?? .transport)
            }
        }
    }

    private func startWriter() {
        guard writer == nil else { return }
        writer = Task { [weak self, wire] in
            while let text = await self?.nextWrite() {
                do { try await wire.send(text) }
                catch {
                    await self?.terminate((error as? GatewayFailure) ?? .transport)
                    break
                }
            }
        }
    }

    private func nextWrite() -> URLSessionWebSocketTask.Message? {
        guard closeReason == nil, !outbox.isEmpty else {
            // During teardown keep the task handle so close can join it.
            if closeReason == nil { writer = nil }
            return nil
        }
        let item = outbox.removeFirst()
        pending[item.id]?.started = true
        return item.message
    }

    private func dispatch(_ frame: GatewayFrame) throws -> Bool {
        guard closeReason == nil else { return false }
        switch frame {
        case .response(let id, let result):
            guard let waiter = pending[id], waiter.started else { throw GatewayFailure.protocolViolation }
            pending.removeValue(forKey: id)
            waiter.reply?.resume(with: result)
        case .event(let push):
            guard push.name != "connect.challenge" else { throw GatewayFailure.protocolViolation }
            guard let sub = subscription, sub.names.contains(push.name) else { return true }
            switch push.name {
            case "chat": _ = try ChatEvent(push)
            case "exec.approval.requested", "exec.approval.resolved":
                guard let id = push.payload?["id"]?.string, !wireTrim(id).isEmpty,
                      push.payload?["ts_ms"]?.integer != nil,
                      push.name != "exec.approval.resolved" || push.payload?["decision"]?.string != nil else {
                    throw GatewayFailure.protocolViolation
                }
            default: break
            }
            if case .dropped = sub.sink.yield(GatewayEvent(generation: generation, push: push)) {
                throw GatewayFailure.overflow
            }
        }
        return true
    }

    private func cancel(_ id: String) {
        guard let entry = pending[id] else { return }
        if entry.started {
            // Retain a bounded tombstone so a late response cannot kill an
            // otherwise healthy generation or complete a different request.
            pending[id]?.reply = nil
        } else {
            pending.removeValue(forKey: id)
            outbox.removeAll { $0.id == id }
        }
        entry.reply?.resume(throwing: CancellationError())
    }

    private func terminate(_ reason: GatewayFailure) {
        guard closeReason == nil else { return }
        closeReason = reason
        wire.close()
        reader?.cancel()
        writer?.cancel()
        for entry in pending.values {
            entry.reply?.resume(throwing: entry.started ? GatewayFailure.indeterminate : reason)
        }
        pending.removeAll()
        outbox.removeAll()
        subscription?.sink.finish(throwing: reason == .closed ? nil : reason)
        subscription = nil
    }
}
