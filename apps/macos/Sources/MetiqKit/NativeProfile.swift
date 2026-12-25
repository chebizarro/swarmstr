import Darwin
import Foundation

public enum NativeProfileError: Error {
    case invalidProfile
}

/// Non-secret per-daemon configuration. This type does not open a socket,
/// generate an identity or access a vault.
public struct NativeProfile: Codable, Equatable, Sendable {
    public enum Transport: String, Codable, Sendable {
        case local, fips, wss
        case relayChat = "relay-chat"
    }

    public let id: UUID
    public let transport: Transport
    public let endpoint: String
    public let peerPublicKey: String?
    public let credentialRef: UUID
    public var schemaVersion: Int { transport == .wss ? 2 : 1 }

    public init(id: UUID, transport: Transport, endpoint: String, peerPublicKey: String? = nil, credentialRef: UUID) throws {
        let base: String
        switch transport {
        case .local: base = #"ws://(127\.0\.0\.1|\[::1\])"#
        case .fips: base = #"ws://\[fd[0-9a-f:]+\]"#
        case .wss: base = ""
        case .relayChat: base = #"wss://([a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\])"#
        }
        guard endpoint.utf8.count <= 2048,
              transport == .wss ? Self.validWSS(endpoint) : Self.matches(base + #"(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?"#, endpoint),
              transport == .local || transport == .wss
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

    static func validWSS(_ endpoint: String) -> Bool {
        guard endpoint.utf8.count <= 2048,
              matches(#"wss://(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]+)?(/[A-Za-z0-9._~/-]*)?"#, endpoint) else { return false }
        let authority = endpoint.dropFirst(6).prefix { $0 != "/" }
        let end = authority.firstIndex(of: "]").map { authority.index(after: $0) }
            ?? authority.firstIndex(of: ":") ?? authority.endIndex
        let host = String(authority[..<end])
        if end != authority.endIndex {
            let port = authority[end...].dropFirst().drop(while: { $0 == "0" })
            guard let value = Int(port), (1...65535).contains(value) else { return false }
        }
        if host.hasPrefix("[") {
            var addr = in6_addr()
            return inet_pton(AF_INET6, String(host.dropFirst().dropLast()), &addr) == 1
        }
        if matches(#"[0-9.]+"#, host) {
            var addr = in_addr()
            return inet_pton(AF_INET, host, &addr) == 1
        }
        let dns = host.hasSuffix(".") ? String(host.dropLast()) : host
        let label = #"[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?"#
        return dns.utf8.count <= 253 && matches(label + "(\\." + label + ")*", dns)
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
              let transport = try? row.decode(Transport.self, forKey: .transport),
              try row.decode(Int.self, forKey: .version) == (transport == .wss ? 2 : 1) else {
            throw NativeProfileError.invalidProfile
        }
        func uuid(_ key: Key) throws -> UUID {
            let text = try row.decode(String.self, forKey: key)
            guard let id = UUID(uuidString: text), text == id.uuidString.lowercased() else {
                throw NativeProfileError.invalidProfile
            }
            return id
        }
        try self.init(id: uuid(.id), transport: transport,
                      endpoint: row.decode(String.self, forKey: .endpoint),
                      peerPublicKey: row.contains(.peer) ? row.decode(String.self, forKey: .peer) : nil,
                      credentialRef: uuid(.ref))
    }

    public func encode(to encoder: any Encoder) throws {
        var row = encoder.container(keyedBy: Key.self)
        try row.encode(schemaVersion, forKey: .version)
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
        try Self.ensureDirectory(directory)
        let sibling = Self.v2Directory(directory)
        if try Self.exists(sibling) { try Self.ensureDirectory(sibling) }
        self.directory = directory
    }

    private static func v2Directory(_ directory: URL) -> URL {
        directory.deletingLastPathComponent().appendingPathComponent(directory.lastPathComponent + "-v2", isDirectory: true)
    }

    private static func exists(_ url: URL) throws -> Bool {
        var info = stat()
        if lstat(url.path, &info) == 0 { return true }
        guard errno == ENOENT else { throw NativeProfileError.invalidProfile }
        return false
    }

    private static func ensureDirectory(_ directory: URL) throws {
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
        var info = stat()
        guard lstat(directory.path, &info) == 0, info.st_mode & S_IFMT == S_IFDIR,
              info.st_uid == getuid(), info.st_mode & 0o7777 == 0o700 else { throw NativeProfileError.invalidProfile }
    }

    private func rowDirectory(_ version: Int) throws -> URL? {
        guard let directory else { return nil }
        if version == 1 { return directory }
        let sibling = Self.v2Directory(directory)
        if try Self.exists(sibling) { try Self.ensureDirectory(sibling) }
        return sibling
    }

    private func file(_ id: UUID, version: Int) throws -> URL? {
        try rowDirectory(version)?.appendingPathComponent(id.uuidString.lowercased() + ".json", isDirectory: false)
    }

    public func save(_ profile: NativeProfile) throws {
        if let existing = try load(profile.id) {
            guard existing == profile else { throw NativeProfileError.invalidProfile }
            return
        }
        if let file = try file(profile.id, version: profile.schemaVersion) {
            if profile.schemaVersion == 2 { try Self.ensureDirectory(file.deletingLastPathComponent()) }
            try JSONEncoder().encode(profile).write(to: file, options: .atomic)
        } else {
            rows[profile.id] = profile
        }
    }

    public func load(_ id: UUID) throws -> NativeProfile? {
        guard directory != nil else { return rows[id] }
        let legacy = try read(id, version: 1)
        let remote = try read(id, version: 2)
        guard legacy == nil || remote == nil else { throw NativeProfileError.invalidProfile }
        return legacy ?? remote
    }

    private func read(_ id: UUID, version: Int) throws -> NativeProfile? {
        guard let file = try file(id, version: version) else { return nil }
        let handle: FileHandle
        do { handle = try FileHandle(forReadingFrom: file) }
        catch let error as CocoaError where error.code == .fileReadNoSuchFile || error.code == .fileNoSuchFile {
            return nil
        }
        defer { try? handle.close() }
        let data = try handle.read(upToCount: 4097) ?? Data()
        guard data.count <= 4096 else { throw NativeProfileError.invalidProfile }
        let profile = try JSONDecoder().decode(NativeProfile.self, from: data)
        guard profile.id == id, profile.schemaVersion == version else { throw NativeProfileError.invalidProfile }
        return profile
    }

    public func list() throws -> [NativeProfile] {
        guard let directory else { return rows.values.sorted { $0.id.uuidString < $1.id.uuidString } }
        // Reject the nested layout rather than silently ignoring misplaced rows.
        guard try !Self.exists(directory.appendingPathComponent("v2")),
              try !Self.exists(directory.appendingPathComponent(Self.v2Directory(directory).lastPathComponent)) else {
            throw NativeProfileError.invalidProfile
        }
        var merged: [UUID: NativeProfile] = [:]
        for version in 1...2 {
            guard let folder = try rowDirectory(version), try Self.exists(folder) else { continue }
            for path in try FileManager.default.contentsOfDirectory(at: folder, includingPropertiesForKeys: nil,
                                                                    options: .skipsHiddenFiles) where path.pathExtension == "json" {
                let name = path.deletingPathExtension().lastPathComponent
                guard let id = UUID(uuidString: name), name == id.uuidString.lowercased(), merged[id] == nil,
                      let row = try read(id, version: version) else { throw NativeProfileError.invalidProfile }
                merged[id] = row
            }
        }
        return merged.values.sorted { $0.id.uuidString < $1.id.uuidString }
    }

    public func remove(_ id: UUID) throws {
        guard let row = try load(id) else { return }
        guard let file = try file(id, version: row.schemaVersion) else { rows.removeValue(forKey: id); return }
        do { try FileManager.default.removeItem(at: file) }
        catch let error as CocoaError where error.code == .fileNoSuchFile { }
    }
}
