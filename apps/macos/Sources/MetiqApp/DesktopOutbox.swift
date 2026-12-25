import Foundation
import MetiqKit

/// One coordinator per authenticated cache namespace. The owner supplies a
/// generation-bound transport and a fresh, authoritative idle-session set.
actor DesktopOutbox {
    enum State: String, CaseIterable, Sendable {
        case queued, sending, acknowledged, failed, ambiguous

        func permits(_ next: State) -> Bool {
            switch (self, next) {
            case (.queued, .sending), (.sending, .queued), (.sending, .ambiguous),
                 (.sending, .acknowledged), (.sending, .failed),
                 (.ambiguous, .acknowledged), (.ambiguous, .failed): true
            default: false
            }
        }
    }

    struct Row: Sendable {
        let id, session: String
        var text: String? {
            (try? JSONDecoder().decode([String: String].self, from: Data(body.utf8)))?["text"]
        }
        let body: String
        let state: State
    }

    enum Reply: Sendable {
        case frameNotWritten
        case result(JSONValue?)
    }

    typealias Call = @Sendable (DesktopContract.Method, [String: JSONValue]) async throws -> Reply

    private let binding: DesktopCacheNamespace
    private let store: DesktopStore
    private var active = false

    init(binding: DesktopCacheNamespace, store: DesktopStore) {
        self.binding = binding
        self.store = store
    }

    func enqueue(session: String, text: String, agent: String?, cacheAllowed: Bool) async throws -> UUID {
        let session = wireTrim(session)
        let text = wireTrim(text)
        var body = ["sessionKey": session, "text": text]
        if let agent, !wireTrim(agent).isEmpty { body["agentId"] = wireTrim(agent).lowercased() }
        return try await store.enqueueText(for: binding, sessionLookup: session,
                                           bodyJSON: String(decoding: JSONEncoder().encode(body), as: UTF8.self),
                                           incognito: false, cacheAllowed: cacheAllowed, now: Self.now)
    }

    static let duplicateWarning = "The original may already have been sent. Sending this draft creates a new message and may duplicate it."

    func rows() async throws -> [Row] { try await store.outboxRows() }

    func trackedSessions() async throws -> [String] { try await store.outboxTrackedSessions() }

    func reconcileTranscript(session: String, history: JSONValue) async throws {
        guard history["sessionKey"]?.string == session, history["cachePolicy"]?.string == "allowed" else { return }
        let ids = (history["messages"]?.array ?? []).compactMap {
            $0["role"]?.string == "user" ? $0["clientMessageId"]?.string : nil
        }
        try await store.reconcileOutboxTranscript(session: session, ids: ids, now: Self.now)
    }

    func editQueued(id: String, text: String) async throws -> Bool {
        try await store.editQueuedOutbox(id: id, text: wireTrim(text), now: Self.now)
    }

    func discard(id: String) async throws -> Bool {
        try await store.discardOutbox(id: id)
    }

    func copyToDraft(id: String) async throws -> (text: String, warning: String)? {
        guard let row = try await store.outboxRows().first(where: { $0.id == id }),
              row.state == .ambiguous || row.state == .failed,
              let text = try JSONDecoder().decode([String: String].self, from: Data(row.body.utf8))["text"] else { return nil }
        return (text, Self.duplicateWarning)
    }

    /// Reconnect/refresh may query receipts. An inconclusive reply, including
    /// notFound, leaves the ambiguous row in place and never schedules a send.
    func drain(for authenticated: DesktopCacheNamespace, idleSessions: Set<String>,
               reconcile: Bool, call: Call) async throws {
        guard binding == authenticated, !active else { return }
        active = true
        defer { active = false }
        var blocked: Set<String> = []
        for row in try await store.outboxRows() {
            try Task.checkCancellation()
            if row.state == .sending {
                _ = try await store.advanceOutbox(row, to: .ambiguous, now: Self.now)
            }
            if row.state == .sending || row.state == .ambiguous {
                let ambiguous = Row(id: row.id, session: row.session, body: row.body, state: .ambiguous)
                if reconcile {
                    let reply = try? await call(.method_chat_submitStatus, ["clientMessageId": .string(row.id.lowercased())])
                    if case .result(let result) = reply,
                       try await settle(ambiguous, with: result) == .acknowledged { continue }
                }
                blocked.insert(row.session)
                continue
            }
            guard blocked.insert(row.session).inserted, row.state == .queued,
                  idleSessions.contains(row.session) else { continue }
            let data = try JSONDecoder().decode([String: String].self, from: Data(row.body.utf8))
            guard data["sessionKey"] == row.session, let text = data["text"] else { continue }
            var params: [String: JSONValue] = ["sessionKey": .string(row.session), "text": .string(text),
                                               "clientMessageId": .string(row.id.lowercased())]
            if let agent = data["agentId"] { params["agentId"] = .string(agent) }
            guard try await store.advanceOutbox(row, to: .sending, now: Self.now) else { continue }
            let sending = Row(id: row.id, session: row.session, body: row.body, state: .sending)
            let reply: Reply?
            do {
                reply = try await call(.method_chat_submit, params)
            } catch let rejection as GatewayRejection where ["INVALID_REQUEST", "NOT_LINKED", "NOT_PAIRED"].contains(rejection.code) {
                _ = try await store.advanceOutbox(sending, to: .failed, failureCode: rejection.code, now: Self.now)
                continue
            } catch {
                reply = nil
            }
            switch reply {
            case .frameNotWritten:
                _ = try await store.advanceOutbox(sending, to: .queued, now: Self.now)
            case .result(let receipt):
                if try await settle(sending, with: receipt) == nil {
                    _ = try await store.advanceOutbox(sending, to: .ambiguous, now: Self.now)
                }
            case nil:
                _ = try await store.advanceOutbox(sending, to: .ambiguous, now: Self.now)
            }
        }
    }

    private func settle(_ row: Row, with receipt: JSONValue?) async throws -> State? {
        guard let receipt, receipt["clientMessageId"]?.string == row.id.lowercased(),
              receipt["sessionKey"]?.string == row.session else { return nil }
        let next: State
        let code: String?
        switch receipt["state"]?.string {
        case "accepted" where receipt["runId"]?.string?.isEmpty == false:
            next = .acknowledged
            code = nil
        case "rejected" where receipt["reason"]?.string?.isEmpty == false:
            next = .failed
            code = receipt["reason"]?.string
        default: return nil
        }
        let json = String(decoding: try JSONEncoder().encode(receipt), as: UTF8.self)
        return try await store.advanceOutbox(row, to: next, receipt: json, failureCode: code, now: Self.now) ? next : nil
    }

    private static var now: Int64 { Int64(Date().timeIntervalSince1970 * 1_000) }
}
