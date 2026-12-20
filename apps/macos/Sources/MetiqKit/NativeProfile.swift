import Darwin
import Foundation

public enum NativeProfileError: Error {
    case invalidProfile
}

/// Non-secret per-daemon configuration. This type does not open a socket,
/// generate an identity or access a vault.
public struct NativeProfile: Codable, Equatable, Sendable {
    public enum Transport: String, Codable, Sendable {
        case local, fips
        case relayChat = "relay-chat"
    }

    public let id: UUID
    public let transport: Transport
    public let endpoint: String
    public let peerPublicKey: String?
    public let credentialRef: UUID

    public init(id: UUID, transport: Transport, endpoint: String, peerPublicKey: String? = nil, credentialRef: UUID) throws {
        let base: String
        switch transport {
        case .local: base = #"ws://(127\.0\.0\.1|\[::1\])"#
        case .fips: base = #"ws://\[fd[0-9a-f:]+\]"#
        case .relayChat: base = #"wss://([a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\])"#
        }
        guard endpoint.utf8.count <= 2048, Self.matches(base + #"(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?"#, endpoint),
              transport == .local
                ? peerPublicKey == nil
                : peerPublicKey.map({ Self.matches(#"npub1[023456789acdefghjklmnpqrstuvwxyz]{58}"#, $0) }) == true else {
            throw NativeProfileError.invalidProfile
        }
        self.id = id
        self.transport = transport
        self.endpoint = endpoint
        self.peerPublicKey = peerPublicKey
        self.credentialRef = credentialRef
    }

    private static func matches(_ pattern: String, _ value: String) -> Bool {
        value.range(of: "\\A" + pattern + "\\z", options: .regularExpression) != nil
    }

    private struct Key: CodingKey {
        let stringValue: String
        init(stringValue: String) { self.stringValue = stringValue }
        var intValue: Int? { nil }
        init?(intValue: Int) { return nil }

        static let version = Key(stringValue: "schema_version")
        static let id = Key(stringValue: "id")
        static let transport = Key(stringValue: "transport")
        static let endpoint = Key(stringValue: "endpoint")
        static let peer = Key(stringValue: "peer_pubkey")
        static let ref = Key(stringValue: "credential_ref")
    }

    public init(from decoder: any Decoder) throws {
        let row = try decoder.container(keyedBy: Key.self)
        let keys: [Key] = [.version, .id, .transport, .endpoint, .peer, .ref]
        guard Set(row.allKeys.map(\.stringValue)).isSubset(of: Set(keys.map(\.stringValue))),
              try row.decode(Int.self, forKey: .version) == 1 else {
            throw NativeProfileError.invalidProfile
        }
        func uuid(_ key: Key) throws -> UUID {
            let text = try row.decode(String.self, forKey: key)
            guard let id = UUID(uuidString: text), text == id.uuidString.lowercased() else {
                throw NativeProfileError.invalidProfile
            }
            return id
        }
        try self.init(id: uuid(.id), transport: row.decode(Transport.self, forKey: .transport),
                      endpoint: row.decode(String.self, forKey: .endpoint),
                      peerPublicKey: row.contains(.peer) ? row.decode(String.self, forKey: .peer) : nil,
                      credentialRef: uuid(.ref))
    }

    public func encode(to encoder: any Encoder) throws {
        var row = encoder.container(keyedBy: Key.self)
        try row.encode(1, forKey: .version)
        try row.encode(id.uuidString.lowercased(), forKey: .id)
        try row.encode(transport, forKey: .transport)
        try row.encode(endpoint, forKey: .endpoint)
        try row.encodeIfPresent(peerPublicKey, forKey: .peer)
        try row.encode(credentialRef.uuidString.lowercased(), forKey: .ref)
    }
}

/// Open an app-owned, private directory, or use init() for an isolated memory store.
/// A store owns no credentials; removing a row does not revoke its pairing.
public actor NativeProfileStore {
    private let directory: URL?
    private var rows: [UUID: NativeProfile] = [:]

    public init() { directory = nil }

    public init(directory: URL) throws {
        guard directory.isFileURL, directory.path.hasPrefix("/") else { throw NativeProfileError.invalidProfile }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
        var info = stat()
        guard lstat(directory.path, &info) == 0, info.st_mode & S_IFMT == S_IFDIR,
              info.st_uid == getuid(), info.st_mode & 0o7777 == 0o700 else { throw NativeProfileError.invalidProfile }
        self.directory = directory
    }

    private func file(_ id: UUID) -> URL? {
        directory?.appendingPathComponent(id.uuidString.lowercased() + ".json", isDirectory: false)
    }

    public func save(_ profile: NativeProfile) throws {
        if let existing = try load(profile.id) {
            guard existing == profile else { throw NativeProfileError.invalidProfile }
            return
        }
        if let file = file(profile.id) {
            try JSONEncoder().encode(profile).write(to: file, options: .atomic)
        } else {
            rows[profile.id] = profile
        }
    }

    public func load(_ id: UUID) throws -> NativeProfile? {
        guard let file = file(id) else { return rows[id] }
        let handle: FileHandle
        do { handle = try FileHandle(forReadingFrom: file) }
        catch let error as CocoaError where error.code == .fileReadNoSuchFile || error.code == .fileNoSuchFile {
            return nil
        }
        defer { try? handle.close() }
        let data = try handle.read(upToCount: 4097) ?? Data()
        guard data.count <= 4096 else { throw NativeProfileError.invalidProfile }
        let profile = try JSONDecoder().decode(NativeProfile.self, from: data)
        guard profile.id == id else { throw NativeProfileError.invalidProfile }
        return profile
    }

    public func list() throws -> [NativeProfile] {
        guard let directory else { return rows.values.sorted { $0.id.uuidString < $1.id.uuidString } }
        return try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil,
                                                            options: .skipsHiddenFiles)
            .filter { $0.pathExtension == "json" }.sorted { $0.lastPathComponent < $1.lastPathComponent }
            .map { path in
                let name = path.deletingPathExtension().lastPathComponent
                guard let id = UUID(uuidString: name), name == id.uuidString.lowercased(), let row = try load(id) else {
                    throw NativeProfileError.invalidProfile
                }
                return row
            }
    }

    public func remove(_ id: UUID) throws {
        guard let file = file(id) else { rows.removeValue(forKey: id); return }
        do { try FileManager.default.removeItem(at: file) }
        catch let error as CocoaError where error.code == .fileNoSuchFile { }
    }
}
