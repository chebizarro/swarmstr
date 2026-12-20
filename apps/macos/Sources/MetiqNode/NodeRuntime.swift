import CryptoKit
import Foundation
import MetiqKit

/// Trusted, cooperative platform adapter. Write an optional artifact only to
/// the supplied private staging URL. Return its MIME type, not its bytes.
public protocol NodeAdapter: Sendable {
    var capability: String { get }
    var command: String { get }
    func isAvailable() async -> Bool
    func capture(args: JSONValue, staging: URL) async throws -> String?
}

public extension NodeAdapter {
    func isAvailable() async -> Bool { true }
}

public enum NodeRuntimeError: Error {
    case invalidConfiguration, invalidReceipt, artifactSize, invocationCapacity
}

/// Owns one paired node generation (never an operator connection). A host
/// must explicitly supply its allowlist and consent policy; nothing is
/// advertised by default.
public actor NodeRuntime {
    private static let events = ["node.invoke.request", "node.invoke.cancel"]
    private let connection: GatewayConnection
    private let nodeID: String
    private let adapters: [String: any NodeAdapter]
    private let consent: @Sendable (String) -> Bool
    private var listener: Task<Void, Never>?
    private var active: [String: Task<Void, Never>] = [:]
    private var deadlines: [String: Task<Void, Never>] = [:]
    private var cancelled: Set<String> = []
    private var seen: Set<String> = []
    private var stopping = false
    public private(set) var failure: (any Error)?

    private init(_ connection: GatewayConnection, nodeID: String, adapters: [String: any NodeAdapter],
                 consent: @escaping @Sendable (String) -> Bool) {
        self.connection = connection
        self.nodeID = nodeID
        self.adapters = adapters
        self.consent = consent
    }

    public static func start(endpoint: URL, client: ClientMetadata, vault: any DeviceVault,
                             adapters: [any NodeAdapter], allowlist: Set<String>,
                             consent: @escaping @Sendable (String) -> Bool) async throws -> NodeRuntime {
        var enabled: [String: any NodeAdapter] = [:]
        var configured: Set<String> = []
        for adapter in adapters where allowlist.contains(adapter.command) {
            guard !adapter.command.isEmpty, !adapter.capability.isEmpty, configured.insert(adapter.command).inserted else {
                throw NodeRuntimeError.invalidConfiguration
            }
            if await adapter.isAvailable() { enabled[adapter.command] = adapter }
        }
        guard let key = try await vault.loadKey(), let token = try await vault.loadDeviceToken(),
              !token.isEmpty, !enabled.isEmpty else { throw NodeRuntimeError.invalidConfiguration }
        let id = SHA256.hash(data: key.publicKey.rawRepresentation).map { String(format: "%02x", $0) }.joined()
        let connection = try await GatewayConnection.dial(GatewayOptions(
            endpoint: endpoint, client: client, role: .node, scopes: [], vault: vault,
            caps: Set(enabled.values.map(\.capability)).sorted(), commands: enabled.keys.sorted()
        ))
        do {
            for method in ["node.invoke.progress", "node.invoke.result", "node.artifact.upload"] {
                try connection.grant.require(method)
            }
            let runtime = NodeRuntime(connection, nodeID: id, adapters: enabled, consent: consent)
            try await runtime.listen()
            return runtime
        } catch {
            await connection.close()
            throw error
        }
    }

    private func listen() async throws {
        let events = try await connection.subscribe(Self.events)
        listener = Task { [weak self] in
            do {
                for try await event in events {
                    guard let self else { return }
                    try await self.handle(event)
                }
            } catch {
                await self?.connectionEnded(error)
            }
        }
    }

    private func connectionEnded(_ error: any Error) async {
        if !stopping { failure = error }
        stopping = true
        for task in active.values { task.cancel() }
        await connection.close()
    }

    private func handle(_ event: GatewayEvent) throws {
        guard !stopping, event.generation == connection.generation,
              let body = event.push.payload, body["node_id"]?.string == nodeID,
              let run = body["run_id"]?.string, !run.isEmpty, run.utf8.count <= 128 else { return }
        if event.push.name == "node.invoke.cancel" {
            cancel(run)
            return
        }
        guard !seen.contains(run) else { return }
        guard seen.count < 1000 else { throw NodeRuntimeError.invocationCapacity }
        guard let command = body["command"]?.string, let deadline = body["deadline_ms"]?.integer,
              let args = body["args"], args.object != nil else { return }
        seen.insert(run)
        let left = deadline.subtractingReportingOverflow(Self.now())
        guard !left.overflow, left.partialValue <= 300_000 else { return }
        let adapter = active.count < 4 && consent(command) ? adapters[command] : nil
        if left.partialValue <= 0 {
            cancelled.insert(run)
        } else {
            let clock = ContinuousClock()
            let expires = clock.now.advanced(by: .milliseconds(left.partialValue))
            deadlines[run] = Task { [weak self] in
                do { try await clock.sleep(until: expires) }
                catch { return }
                await self?.cancel(run)
            }
        }
        active[run] = Task { await self.execute(run, deadline: deadline, args: args, adapter: adapter) }
    }

    private static func now() -> Int64 { Int64(Date().timeIntervalSince1970 * 1000) }

    private func cancel(_ run: String) {
        guard let task = active[run] else { return }
        cancelled.insert(run)
        task.cancel()
    }

    private func execute(_ run: String, deadline: Int64, args: JSONValue, adapter: (any NodeAdapter)?) async {
        defer {
            active.removeValue(forKey: run)
            deadlines.removeValue(forKey: run)?.cancel()
            cancelled.remove(run)
        }
        let ref: [String: JSONValue] = ["node_id": .string(nodeID), "run_id": .string(run)]
        var result: JSONValue?
        var captureError: String?
        do {
            guard !cancelled.contains(run), !Task.isCancelled, Self.now() < deadline else { throw CancellationError() }
            if let adapter {
                _ = try await connection.call("node.invoke.progress", params: .object([
                    "node_id": .string(nodeID), "invoke_id": .string(run), "seq": .integer(0), "chunk": .string("started")
                ]))
                try Task.checkCancellation()
                let fm = FileManager.default
                let dir = fm.temporaryDirectory.appending(path: "metiq-node-\(UUID().uuidString)", directoryHint: .isDirectory)
                try fm.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
                defer { try? fm.removeItem(at: dir) }
                let staged = dir.appending(path: "capture")
                if let mime = try await adapter.capture(args: args, staging: staged) {
                    try Task.checkCancellation()
                    guard Self.now() < deadline else { throw CancellationError() }
                    let file = try FileHandle(forReadingFrom: staged)
                    defer { try? file.close() }
                    guard let bytes = try file.read(upToCount: (512 << 10) + 1), (1...(512 << 10)).contains(bytes.count)
                    else { throw NodeRuntimeError.artifactSize }
                    let digest = SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
                    var header = ref
                    header["mime_type"] = .string(mime)
                    header["sha256"] = .string(digest)
                    guard let receipt = try await connection.uploadNodeArtifact(params: .object(header), bytes: bytes),
                          receipt["node_id"] == ref["node_id"], receipt["run_id"] == ref["run_id"],
                          receipt["sha256"]?.string == digest, receipt["size_bytes"]?.integer == Int64(bytes.count),
                          let id = receipt["artifact_id"]?.string, !id.isEmpty else { throw NodeRuntimeError.invalidReceipt }
                    result = .object(["artifact_id": .string(id)])
                }
            } else { captureError = "command unavailable or not consented" }
        } catch { captureError = "capture failed" }

        let isCancelled = cancelled.contains(run) || Task.isCancelled || Self.now() >= deadline
        let status = isCancelled ? "cancelled" : captureError == nil ? "ok" : "error"
        var report = ref
        report["status"] = .string(status)
        if isCancelled { report["error"] = .string("cancelled") }
        else if let captureError { report["error"] = .string(captureError) }
        else if let result { report["result"] = result }
        // Wait for the receipt on the original generation without carrying the
        // adapter task's cancellation into the final RPC.
        let receiptRequest = report
        let reporter = Task { [connection] in try await connection.call("node.invoke.result", params: .object(receiptRequest)) }
        do {
            let receipt = try await reporter.value
            guard receipt?["ok"] == .bool(true), receipt?["node_id"] == ref["node_id"],
                  receipt?["run_id"] == ref["run_id"], receipt?["status"]?.string == status else {
                throw NodeRuntimeError.invalidReceipt
            }
        } catch { if failure == nil { failure = error } }
    }

    /// Cancel adapters, join their result receipts, then close this generation.
    public func quit() async throws {
        if !stopping {
            stopping = true
            for run in Array(active.keys) { cancel(run) }
        }
        for task in Array(active.values) { await task.value }
        await connection.close()
        await listener?.value
        if let failure { throw failure }
    }
}
