import Foundation
import MetiqKit

protocol NodeConnection: AnyObject, Sendable {
    var grant: GatewayGrant { get }
    func reportCancelledCapture(nodeID: String, runID: String) async throws
    func close() async
}
extension GatewayConnection: NodeConnection {}

/// Lifecycle boundary for an already admitted capture. 7.4 owns platform
/// adapters, admission, and normal terminal results; 7.2 advertises no commands.
@MainActor final class NodeCoordinator {
    private struct Capture {
        let task: Task<Bool, Never>
        let report: @Sendable () async throws -> Void
    }
    private var captures: [String: Capture] = [:]
    private var accepting = true
    private var connection: (any NodeConnection)?

    func attach(_ connection: any NodeConnection) throws {
        guard accepting, self.connection == nil, connection.grant.role == .node else { throw GatewayFailure.invalidRequest }
        self.connection = connection
    }

    @discardableResult func admit(nodeID: String, runID: String, adapter: @escaping @MainActor () async -> Void) -> Bool {
        guard accepting, let connection, !nodeID.isEmpty, !runID.isEmpty, captures[runID] == nil else { return false }
        let task = Task { [weak self] in
            if !Task.isCancelled { await adapter() }
            if Task.isCancelled { return true }
            self?.captures.removeValue(forKey: runID)
            return false
        }
        captures[runID] = Capture(task: task) { try await connection.reportCancelledCapture(nodeID: nodeID, runID: runID) }
        return true
    }

    func shutdown() async -> [String] {
        accepting = false
        let active = captures
        captures.removeAll()
        for capture in active.values { capture.task.cancel() }
        var failed: [String] = []
        for (id, capture) in active where await capture.task.value {
            do {
                try await withThrowingTaskGroup(of: Void.self) { group in
                    group.addTask { try await capture.report() }
                    group.addTask {
                        // Failure watchdog only; only a successful receipt confirms delivery.
                        try await Task.sleep(for: .seconds(5))
                        throw GatewayFailure.deadline
                    }
                    defer { group.cancelAll() }
                    _ = try await group.next()
                }
            } catch { failed.append(id) }
        }
        await connection?.close()
        connection = nil
        return failed.sorted()
    }
}
