import Foundation

/// A missing object member is `nil`; a member with a JSON null is `.null`.
public enum JSONValue: Codable, Equatable, Sendable {
    case null, bool(Bool), integer(Int64), unsigned(UInt64), number(Decimal), floating(Double)
    case string(String), array([JSONValue]), object([String: JSONValue])

    public init(from decoder: Decoder) throws {
        let c = try decoder.singleValueContainer()
        if c.decodeNil() { self = .null }
        else if let v = try? c.decode(Bool.self) { self = .bool(v) }
        else if let v = try? c.decode(Int64.self) { self = .integer(v) }
        else if let v = try? c.decode(UInt64.self) { self = .unsigned(v) }
        else if let v = try? c.decode(Decimal.self) { self = .number(v) }
        else if let v = try? c.decode(Double.self) { self = .floating(v) }
        else if let v = try? c.decode(String.self) { self = .string(v) }
        else if let v = try? c.decode([JSONValue].self) { self = .array(v) }
        else { self = .object(try c.decode([String: JSONValue].self)) }
    }

    public func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer()
        switch self {
        case .null: try c.encodeNil()
        case .bool(let v): try c.encode(v)
        case .integer(let v): try c.encode(v)
        case .unsigned(let v): try c.encode(v)
        case .number(let v): try c.encode(v)
        case .floating(let v): try c.encode(v)
        case .string(let v): try c.encode(v)
        case .array(let v): try c.encode(v)
        case .object(let v): try c.encode(v)
        }
    }

    public subscript(_ key: String) -> JSONValue? { object?[key] }
    public var object: [String: JSONValue]? { if case .object(let v) = self { v } else { nil } }
    public var array: [JSONValue]? { if case .array(let v) = self { v } else { nil } }
    public var string: String? { if case .string(let v) = self { v } else { nil } }
    public var integer: Int64? { if case .integer(let v) = self { v } else { nil } }
    public var bool: Bool? { if case .bool(let v) = self { v } else { nil } }

    public func decode<T: Decodable>(_ type: T.Type) throws -> T {
        try JSONDecoder().decode(type, from: JSONEncoder().encode(self))
    }

    static func encode<T: Encodable>(_ value: T) throws -> Self {
        try JSONDecoder().decode(Self.self, from: JSONEncoder().encode(value))
    }
}

public struct GatewayRejection: Error, Decodable, Sendable {
    public let code: String
    public let message: String
    public let details: JSONValue?
    public let retryable: Bool?
    public let retryAfterMs: Int64?
}

public enum GatewayFailure: Error, Equatable, Sendable {
    case invalidEndpoint, invalidRequest, trust, transport, deadline, readLimit, protocolViolation
    case unsupported, permissionDenied, pairingIncomplete, busy, closed, overflow, indeterminate
}

public struct GatewayRequest: Encodable, Sendable {
    private let type = "req"
    public let id: String
    public let method: String
    public let params: JSONValue?

    public init(id: String, method: String, params: JSONValue? = nil) {
        self.id = id
        self.method = method
        self.params = params
    }
}

public struct GatewayPush: Sendable {
    public let name: String
    public let payload: JSONValue?
    public let sequence: Int64?
    public let stateVersion: JSONValue?
}

/// Decodes only server frames. Required members and discriminators are checked;
/// new optional members are ignored, not projected into client state.
public enum GatewayFrame: Decodable, Sendable {
    case response(id: String, result: Result<JSONValue?, GatewayRejection>)
    case event(GatewayPush)

    private enum Key: String, CodingKey { case type, id, ok, payload, error, event, seq, stateVersion }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: Key.self)
        let payload = c.contains(.payload) ? try c.decode(JSONValue.self, forKey: .payload) : nil
        switch try c.decode(String.self, forKey: .type) {
        case "res":
            let id = try c.decode(String.self, forKey: .id)
            guard !wireTrim(id).isEmpty else { throw GatewayFailure.protocolViolation }
            if try c.decode(Bool.self, forKey: .ok) {
                if c.contains(.error), try !c.decodeNil(forKey: .error) {
                    throw GatewayFailure.protocolViolation
                }
                self = .response(id: id, result: .success(payload))
            } else {
                let rejection = try c.decode(GatewayRejection.self, forKey: .error)
                guard !wireTrim(rejection.code).isEmpty, !wireTrim(rejection.message).isEmpty,
                      rejection.retryAfterMs.map({ $0 >= 0 }) != false else { throw GatewayFailure.protocolViolation }
                self = .response(id: id, result: .failure(rejection))
            }
        case "event":
            let name = try c.decode(String.self, forKey: .event)
            let seq = c.contains(.seq) ? try c.decode(Int64.self, forKey: .seq) : nil
            let stateVersion = c.contains(.stateVersion) ? try c.decode(JSONValue.self, forKey: .stateVersion) : nil
            guard !wireTrim(name).isEmpty, seq.map({ $0 >= 0 }) != false,
                  stateVersion == nil || stateVersion == .null || stateVersion?.object != nil else { throw GatewayFailure.protocolViolation }
            self = .event(GatewayPush(name: name, payload: payload, sequence: seq, stateVersion: stateVersion))
        default: throw GatewayFailure.protocolViolation
        }
    }
}

public enum GatewayRole: String, Codable, Sendable { case `operator`, node }

public struct ClientMetadata: Codable, Sendable {
    public let id: String
    public let version: String
    public let platform: String
    public let mode: String
    public let deviceFamily: String?

    public init(id: String, version: String, platform: String = "macOS", mode: String, deviceFamily: String? = nil) {
        self.id = id
        self.version = version
        self.platform = platform
        self.mode = mode
        self.deviceFamily = deviceFamily
    }
}

public struct GatewayGrant: Sendable {
    public let connectionID: String
    public let serverVersion: String?
    public let role: GatewayRole
    public let scopes: [String]
    public let methods: [String]
    public let events: [String]
    public let chatHistoryDelta: Bool
    public let maxPayload: Int?
    private let methodScopes: [String: String]

    init(hello: Hello) throws {
        guard hello.type == "hello-ok", hello.version == 4, !wireTrim(hello.server.connId).isEmpty,
              hello.policy.map({ $0.maxPayload > 0 }) != false else { throw GatewayFailure.protocolViolation }
        guard let auth = hello.auth else { throw GatewayFailure.permissionDenied }
        connectionID = hello.server.connId
        serverVersion = hello.server.version
        role = auth.role
        scopes = auth.scopes ?? []
        methods = hello.features.methods ?? []
        events = hello.features.events ?? []
        chatHistoryDelta = hello.features.chatHistoryDelta ?? false
        maxPayload = hello.policy?.maxPayload
        var methodScopes: [String: String] = [:]
        for descriptor in hello.features.methodDescriptors ?? [] {
            guard methodScopes.updateValue(descriptor.scope, forKey: descriptor.name) == nil else {
                throw GatewayFailure.protocolViolation
            }
        }
        self.methodScopes = methodScopes
    }

    /// A local admission check, not a replacement for server authorization.
    public func require(_ method: String) throws {
        guard methods.contains(method) else { throw GatewayFailure.unsupported }
        // These methods are implemented and advertised by the WS layer, which
        // does not always supply a corresponding RPC method descriptor.
        if role == .node && ["events.subscribe", "events.unsubscribe"].contains(method) { return }
        let scope = methodScopes[method] ?? Self.desktopScopes[method]
        switch (role, scope) {
        case (.node, "node"): return
        case (.operator, let scope?) where scope.hasPrefix("operator."):
            if scopes.contains(scope) || scopes.contains("operator.admin") ||
                (scope == "operator.read" && scopes.contains("operator.write")) { return }
        default: break
        }
        throw GatewayFailure.permissionDenied
    }

    private static let desktopScopes = [
        "events.subscribe": "operator.read", "events.unsubscribe": "operator.read",
        "chat.send": "operator.write", "chat.abort": "operator.write", "chat.history": "operator.read",
        "sessions.list": "operator.read", "exec.approval.list": "operator.approvals",
        "exec.approval.resolve": "operator.approvals", "device.pair.code": "operator.admin",
    ]
}

struct Hello: Decodable {
    struct Server: Decodable { let connId: String; let version: String? }
    struct Features: Decodable {
        struct Descriptor: Decodable { let name: String; let scope: String }
        let methods: [String]?
        let events: [String]?
        let methodDescriptors: [Descriptor]?
        let chatHistoryDelta: Bool?
    }
    struct Auth: Decodable { let role: GatewayRole; let scopes: [String]?; let deviceToken: String? }
    struct Policy: Decodable { let maxPayload: Int }
    let type: String
    let server: Server
    let features: Features
    let auth: Auth?
    let policy: Policy?
    let version: Int

    enum CodingKeys: String, CodingKey { case type, server, features, auth, policy; case version = "protocol" }
}
