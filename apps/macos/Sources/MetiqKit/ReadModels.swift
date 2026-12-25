import Foundation

public struct ChatEvent: Sendable {
    public enum State: String, Sendable { case status, delta, final, aborted, error }
    public let sessionKey: String
    public let runID: String
    public let sequence: Int64
    public let state: State
    public let deltaText: String?
    public let replace: Bool
    /// Optional and future fields (e.g. retry or abort diagnostics).
    public let payload: JSONValue

    public init(_ push: GatewayPush) throws {
        guard push.name == "chat", let payload = push.payload,
              let session = payload["sessionKey"]?.string, !wireTrim(session).isEmpty,
              let run = payload["runId"]?.string, !wireTrim(run).isEmpty,
              let seq = payload["seq"]?.integer, seq >= 0,
              let rawState = payload["state"]?.string, let state = State(rawValue: rawState),
              state != .status || payload["phase"]?.string != nil,
              state != .delta || payload["deltaText"]?.string != nil,
              payload["replace"] == nil || payload["replace"]?.bool != nil else { throw GatewayFailure.protocolViolation }
        sessionKey = session
        runID = run
        sequence = seq
        self.state = state
        deltaText = payload["deltaText"]?.string
        replace = payload["replace"]?.bool ?? false
        self.payload = payload
    }
}

/// One provisional run, belonging to one connection and one session/run pair.
/// Keep this separate from authoritative history.
public struct ChatPreview: Sendable {
    public let generation: UUID
    public private(set) var last: ChatEvent?
    public private(set) var text = ""
    public private(set) var terminal = false
    public private(set) var interrupted = false

    public init(generation: UUID) { self.generation = generation }

    @discardableResult public mutating func apply(_ event: GatewayEvent) throws -> Bool {
        guard !terminal, !interrupted, event.generation == generation else { return false }
        let chat = try ChatEvent(event.push)
        if let last {
            guard last.sessionKey == chat.sessionKey, last.runID == chat.runID, last.sequence < chat.sequence else { return false }
        }
        last = chat
        switch chat.state {
        case .delta: if chat.replace { text = chat.deltaText ?? "" } else { text += chat.deltaText ?? "" }
        case .final, .aborted, .error: terminal = true
        case .status: break
        }
        return true
    }

    public mutating func interrupt() { if !terminal && last != nil { interrupted = true } }
}

/// Authoritative result, not a live preview. Reuse only within the same
/// profile/session. A delta's `messages` contains only new rows.
public struct ChatHistory: Sendable {
    public enum Kind: String, Sendable { case full, delta }
    public let kind: Kind
    public let sessionKey: String
    public let messages: [JSONValue]
    public let cursor: String?
    public let stateRevision: [String: JSONValue]?
    public let projections: [String: JSONValue]
    public let olderCursor: String?

    package static func params(session: String, previous: ChatHistorySnapshot?, useDelta: Bool) throws -> JSONValue {
        guard !wireTrim(session).isEmpty else { throw GatewayFailure.invalidRequest }
        var fields: [String: JSONValue] = ["sessionKey": .string(session)]
        if useDelta, let previous, previous.sessionKey == session, let cursor = previous.cursor {
            fields["cursor"] = .string(cursor)
            if let revision = previous.stateRevision { fields["knownState"] = .object(revision) }
        }
        return .object(fields)
    }

    package init(session: String, payload: JSONValue?, requestedCursor: Bool) throws {
        guard let p = payload?.object, p["sessionKey"].map({ $0.string == session }) != false else {
            throw GatewayFailure.protocolViolation
        }
        if let raw = p["kind"] {
            guard let name = raw.string, let kind = Kind(rawValue: name), let messages = p["messages"]?.array,
                  let cursor = p["deltaCursor"]?.string, !wireTrim(cursor).isEmpty,
                  kind != .delta || requestedCursor else { throw GatewayFailure.protocolViolation }
            self.kind = kind
            self.messages = messages
            self.cursor = cursor
        } else {
            kind = .full
            guard let entries = p["entries"]?.array else { throw GatewayFailure.protocolViolation }
            messages = entries
            cursor = nil
        }
        sessionKey = session
        olderCursor = p["olderCursor"]?.string
        let revisionKeys = ["pendingInputs", "inFlightRun", "activity", "commands", "sessionInfo"]
        if let revision = p["stateRevision"] {
            guard let fields = revision.object else { throw GatewayFailure.protocolViolation }
            let known = fields.filter { revisionKeys.contains($0.key) }
            guard known.values.allSatisfy({ $0.string != nil }) else { throw GatewayFailure.protocolViolation }
            stateRevision = known
        } else { stateRevision = nil }
        projections = p.filter { ["pendingInputs", "inFlightRun", "activity", "cachePolicy"].contains($0.key) }
    }

    /// Omitted projections are unchanged on delta; `.null` is a clear.
    public func reconciling(_ previous: ChatHistorySnapshot?) throws -> ChatHistorySnapshot {
        guard kind != .delta || previous?.sessionKey == sessionKey else { throw GatewayFailure.invalidRequest }
        return ChatHistorySnapshot(
            sessionKey: sessionKey,
            cursor: cursor,
            stateRevision: stateRevision ?? (kind == .delta ? previous?.stateRevision : nil),
            messages: (kind == .delta ? previous?.messages ?? [] : []) + messages,
            projections: (kind == .delta ? previous?.projections ?? [:] : [:]).merging(projections) { _, new in new }
        )
    }
}

public struct ChatHistorySnapshot: Sendable {
    public let sessionKey: String
    public let cursor: String?
    public let stateRevision: [String: JSONValue]?
    public let messages: [JSONValue]
    public let projections: [String: JSONValue]

    package init(sessionKey: String, cursor: String?, stateRevision: [String: JSONValue]?, messages: [JSONValue], projections: [String: JSONValue]) {
        self.sessionKey = sessionKey
        self.cursor = cursor
        self.stateRevision = stateRevision
        self.messages = messages
        self.projections = projections
    }
}

extension GatewayConnection {
    public func chatHistory(session: String, previous: ChatHistorySnapshot? = nil) async throws -> ChatHistory {
        let params = try ChatHistory.params(session: session, previous: previous, useDelta: grant.chatHistoryDelta)
        let payload = try await call("chat.history", params: params)
        return try ChatHistory(session: session, payload: payload, requestedCursor: params["cursor"] != nil)
    }
}

// Closed parameter objects for the desktop methods. Other advertised methods
// require caller-owned codecs; no legacy aliases are emitted here.
enum DesktopRequests {
    static func validate(_ method: String, _ params: JSONValue?) throws -> JSONValue? {
        let fields: [String: JSONValue]
        switch method {
        case "chat.send", "chat.abort", "chat.history", "sessions.list", "exec.approval.list", "exec.approval.resolve", "device.pair.code":
            guard let object = (params ?? .object([:])).object else { throw GatewayFailure.invalidRequest }
            fields = object
        default: return params
        }
        func nonblank(_ key: String) -> Bool { fields[key]?.string.map { !wireTrim($0).isEmpty } ?? false }
        var strings: Set<String> = []
        var ints: Set<String> = []
        var bools: Set<String> = []
        var special: Set<String> = []
        switch method {
        case "chat.send":
            strings = ["to", "text", "idempotency_key", "run_id"]
            special = ["attachments"]
            let attachments = fields["attachments"]?.array
            guard nonblank("to"), nonblank("text") || attachments?.isEmpty == false else { throw GatewayFailure.invalidRequest }
            if fields["attachments"] != nil {
                guard let attachments, attachments.allSatisfy({ attachment in
                    guard let object = attachment.object, object["type"]?.string != nil else { return false }
                    return object.allSatisfy { ["type", "url", "base64", "mime_type", "filename"].contains($0.key) && $0.value.string != nil }
                }) else { throw GatewayFailure.invalidRequest }
            }
        case "chat.abort":
            strings = ["session_id"]
            guard nonblank("session_id") else { throw GatewayFailure.invalidRequest }
        case "chat.history":
            strings = ["sessionKey", "cursor", "beforeCursor"]
            if let before = fields["beforeCursor"] {
                guard let value = before.string, (1...96).contains(value.utf8.count),
                      fields["cursor"] == nil, fields["knownState"] == nil else { throw GatewayFailure.invalidRequest }
            }
            ints = ["limit"]
            special = ["knownState"]
            guard nonblank("sessionKey") else { throw GatewayFailure.invalidRequest }
            if let known = fields["knownState"] {
                guard let revisions = known.object, revisions.allSatisfy({
                    ["pendingInputs", "inFlightRun", "activity", "commands", "sessionInfo"].contains($0.key) && $0.value.string != nil
                }) else { throw GatewayFailure.invalidRequest }
            }
        case "sessions.list":
            strings = ["label", "spawnedBy", "agentId", "search"]
            ints = ["limit", "activeMinutes"]
            bools = ["includeGlobal", "includeUnknown", "includeDerivedTitles", "includeLastMessage"]
        case "exec.approval.resolve":
            strings = ["id", "decision", "reason"]
            guard nonblank("id"), let decision = fields["decision"]?.string,
                  ["allow-once", "allow-always", "deny", "approve"].contains(decision) else { throw GatewayFailure.invalidRequest }
        case "device.pair.code":
            special = ["scopes"]
            guard let scopes = fields["scopes"]?.array, !scopes.isEmpty,
                  scopes.allSatisfy({ $0.string.map { !wireTrim($0).isEmpty } == true }) else { throw GatewayFailure.invalidRequest }
        default: break
        }
        guard fields.allSatisfy({ key, value in
            (strings.contains(key) && value.string != nil) || (ints.contains(key) && value.integer != nil) ||
            (bools.contains(key) && value.bool != nil) || special.contains(key)
        }) else { throw GatewayFailure.invalidRequest }
        return .object(fields)
    }
}
