import Foundation
import MetiqKit
import Observation

struct HistoryProjection {
    private(set) var latest: ChatHistorySnapshot?
    private(set) var older: [JSONValue] = []
    private(set) var before: String?

    mutating func apply(_ reply: ChatHistory, requested: ChatHistorySnapshot?) throws {
        if reply.kind == .delta {
            guard let requested, let latest, requested.cursor != nil,
                  requested.cursor == latest.cursor, requested.sessionKey == latest.sessionKey,
                  requested.stateRevision == latest.stateRevision else { throw GatewayFailure.protocolViolation }
        }
        let result = try reply.reconciling(latest)
        var seen = Set<String>()
        let unique = result.messages.filter { $0["entry_id"]?.string.map { seen.insert($0).inserted } ?? true }
        if reply.kind == .full { older = []; before = reply.olderCursor }
        if unique.count > 500 { before = nil; older = [] }
        latest = ChatHistorySnapshot(sessionKey: result.sessionKey, cursor: result.cursor,
            stateRevision: result.stateRevision, messages: Array(unique.suffix(500)), projections: result.projections)
    }

    mutating func prepend(_ page: ChatHistory, requested: String) throws {
        guard before == requested, page.kind == .full, page.sessionKey == latest?.sessionKey else {
            throw GatewayFailure.protocolViolation
        }
        older = Array((page.messages + older).suffix(500))
        before = older.count < 500 ? page.olderCursor : nil
    }

    var display: ChatHistorySnapshot? {
        guard let latest else { return nil }
        return ChatHistorySnapshot(sessionKey: latest.sessionKey, cursor: latest.cursor,
            stateRevision: latest.stateRevision, messages: older + latest.messages, projections: latest.projections)
    }
}

@MainActor @Observable final class DesktopHistoryQuery {
    private(set) var history = HistoryProjection()
    private(set) var saved: ChatHistorySnapshot?
    private(set) var reading = false
    private(set) var error: String?
    @ObservationIgnored private var dirty = false
    var display: ChatHistorySnapshot? { history.display ?? saved }
    var showingSaved: Bool { history.latest == nil && saved != nil }

    init(saved: ChatHistorySnapshot? = nil) { self.saved = saved }

    func refresh(session: String, context: DaemonContext, owner: (any OperatorConnection)?,
                 invalidate: Bool, allowSaved: Bool) {
        if reading { dirty = dirty || invalidate; return }
        reading = true
        let fence = context.fence
        context.launch { [self] in
            defer { reading = false }
            @MainActor func current() -> Bool { !Task.isCancelled && context.historyQuery(session) === self && context.fence == fence }
            if saved == nil, history.latest == nil, allowSaved, let cache = context.cache,
               let messages = try? await cache.saved(.history, session: session)?.array, current() {
                saved = ChatHistorySnapshot(sessionKey: session, cursor: nil, stateRevision: nil,
                    messages: messages, projections: ["cachePolicy": .string("allowed")])
            }
            guard let owner, fence != nil, current() else { return }
            repeat {
                dirty = false
                do {
                    let previous = owner.grant.chatHistoryDelta ? history.latest : nil
                    let result: ChatHistory
                    do { result = try await owner.chatHistory(session: session, previous: previous) }
                    catch GatewayFailure.protocolViolation where previous?.cursor != nil {
                        guard current() else { return }
                        let full = try await owner.chatHistory(session: session, previous: nil)
                        guard current() else { return }
                        try history.apply(full, requested: nil)
                        await persist(session, context, owner)
                        continue
                    }
                    guard current() else { return }
                    do { try history.apply(result, requested: previous) }
                    catch where result.kind == .delta {
                        let full = try await owner.chatHistory(session: session, previous: nil)
                        guard current() else { return }
                        try history.apply(full, requested: nil)
                    }
                    error = nil
                    await persist(session, context, owner)
                } catch let failure {
                    guard current() else { return }
                    let code = (failure as? GatewayRejection)?.code
                    if failure as? GatewayFailure == .permissionDenied || ["FORBIDDEN", "UNAUTHORIZED", "NOT_FOUND"].contains(code?.uppercased() ?? "") {
                        history = HistoryProjection(); saved = nil
                        if owner.pairedDeviceID == context.cache?.device { try? await context.cache?.removeSavedHistory(session) }
                    }
                    error = errorText(failure)
                }
            } while current() && dirty
        }
    }

    private func persist(_ session: String, _ context: DaemonContext, _ owner: any OperatorConnection) async {
        guard let cache = context.cache, cache.enabled, let device = owner.pairedDeviceID, device == cache.device else { saved = nil; return }
        guard let latest = history.latest, latest.projections["cachePolicy"]?.string == "allowed" else {
            saved = nil
            try? await cache.removeSavedHistory(session)
            return
        }
        let messages = latest.messages.compactMap { row -> JSONValue? in
            guard let role = row["role"]?.string, role == "user" || role == "assistant",
                  let text = row["text"]?.string else { return nil }
            return .object(["role": .string(role), "text": .string(text)])
        }
        do {
            try await cache.save(.history, session: session, projection: .array(messages))
            saved = ChatHistorySnapshot(sessionKey: session, cursor: nil, stateRevision: nil,
                messages: messages, projections: ["cachePolicy": .string("allowed")])
        } catch { saved = nil }
    }

    func loadOlder(session: String, context: DaemonContext, owner: any OperatorConnection) {
        guard !reading, let before = history.before, let fence = context.fence else { return }
        reading = true
        context.launch { [self] in
            do {
                let payload = try await owner.call("chat.history", params: .object([
                    "sessionKey": .string(session), "beforeCursor": .string(before)]))
                guard !Task.isCancelled, context.fence == fence else { return }
                try history.prepend(ChatHistory(session: session, payload: payload, requestedCursor: false), requested: before)
            } catch {
                guard !Task.isCancelled, context.fence == fence else { return }
                history = HistoryProjection()
                dirty = true
            }
            reading = false
            if dirty { refresh(session: session, context: context, owner: owner, invalidate: true, allowSaved: false) }
        }
    }
}
