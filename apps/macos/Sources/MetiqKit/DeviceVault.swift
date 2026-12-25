import CryptoKit
import Foundation
import Security

/// Use one vault per profile/principal. Identity creation is explicit and
/// belongs to the app's consent flow, not to dialing or reconnecting.
public protocol DeviceVault: Sendable {
    func loadKey() async throws -> Curve25519.Signing.PrivateKey?
    func createKey() async throws -> Curve25519.Signing.PublicKey
    func loadDeviceToken() async throws -> String?
    func storeDeviceToken(_ token: String) async throws
}

/// Management is explicit; the gateway connection only sees DeviceVault.
package protocol ManagedDeviceVault: DeviceVault {
    func resetDevice(replace: Bool) async throws
    func signerBinding() async throws -> Data?
    func storeSignerBinding(_ data: Data?) async throws
}

public enum DeviceVaultError: Error, Equatable, Sendable {
    case missingIdentity, malformedItem, keychain(OSStatus)
}

public actor MemoryDeviceVault: DeviceVault, ManagedDeviceVault {
    private var binding: Data?
    package func resetDevice(replace: Bool) {
        token = nil
        key = replace ? Curve25519.Signing.PrivateKey() : nil
    }
    package func signerBinding() -> Data? { binding }
    package func storeSignerBinding(_ data: Data?) { binding = data }
    private var key: Curve25519.Signing.PrivateKey?
    private var token: String?

    public init(key: Curve25519.Signing.PrivateKey? = nil, token: String? = nil) {
        self.key = key
        self.token = token
    }

    public func loadKey() -> Curve25519.Signing.PrivateKey? { key }
    public func createKey() -> Curve25519.Signing.PublicKey {
        let value = key ?? Curve25519.Signing.PrivateKey()
        key = value
        return value.publicKey
    }
    public func loadDeviceToken() -> String? { token }
    public func storeDeviceToken(_ token: String) { self.token = token }
}

/// Data Protection Keychain, with no fallback to a file or a legacy keychain.
/// The signed app supplies its service namespace and optional access group.
public actor KeychainDeviceVault: DeviceVault, ManagedDeviceVault {
    private let service: String
    private let profile: UUID
    private let accessGroup: String?
    private let testKeychain: SecKeychain?

    public init(service: String, profile: UUID, accessGroup: String? = nil) {
        self.service = service
        self.profile = profile
        self.accessGroup = accessGroup
        testKeychain = nil
    }

    /// Test-only file backend: explicit search list, never the default keychain.
    package init(service: String, profile: UUID, testKeychainPath: String) throws {
        self.service = service; self.profile = profile; accessGroup = nil
        var keychain: SecKeychain?
        let status = SecKeychainOpen(testKeychainPath, &keychain)
        guard status == errSecSuccess, let keychain else { throw DeviceVaultError.keychain(status) }
        testKeychain = keychain
    }

    package func resetDevice(replace: Bool) throws {
        // If deleting the token fails, do not alter the associated key.
        try delete("device-token")
        try delete("ed25519")
        if replace { _ = try createKey() }
    }

    package func signerBinding() throws -> Data? { try read("nip46-session") }
    package func storeSignerBinding(_ data: Data?) throws {
        if let data { try upsert(data, item: "nip46-session") }
        else { try delete("nip46-session") }
    }

    package func desktopCacheKey(_ namespace: String) throws -> Data? {
        try read("desktop-cache/" + namespace)
    }

    package func createDesktopCacheKey(_ namespace: String, key: Data) throws {
        let status = add(key, item: "desktop-cache/" + namespace)
        guard status == errSecSuccess else { throw DeviceVaultError.keychain(status) }
    }

    package func deleteDesktopCacheKey(_ namespace: String) throws {
        try delete("desktop-cache/" + namespace)
    }

    private func delete(_ item: String) throws {
        let status = SecItemDelete(query(item) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw DeviceVaultError.keychain(status) }
    }

    public func loadKey() throws -> Curve25519.Signing.PrivateKey? {
        try read("ed25519").map { try Curve25519.Signing.PrivateKey(rawRepresentation: $0) }
    }

    public func createKey() throws -> Curve25519.Signing.PublicKey {
        if let key = try loadKey() { return key.publicKey }
        let key = Curve25519.Signing.PrivateKey()
        let status = add(key.rawRepresentation, item: "ed25519")
        if status == errSecDuplicateItem, let existing = try loadKey() { return existing.publicKey }
        guard status == errSecSuccess else { throw DeviceVaultError.keychain(status) }
        return key.publicKey
    }

    public func loadDeviceToken() throws -> String? {
        guard let data = try read("device-token") else { return nil }
        guard let token = String(data: data, encoding: .utf8), !wireTrim(token).isEmpty else {
            throw DeviceVaultError.malformedItem
        }
        return token
    }

    public func storeDeviceToken(_ token: String) throws {
        guard !wireTrim(token).isEmpty else { throw DeviceVaultError.malformedItem }
        try upsert(Data(token.utf8), item: "device-token")
    }

    private func upsert(_ data: Data, item: String) throws {
        var status = add(data, item: item)
        if status == errSecDuplicateItem {
            status = SecItemUpdate(query(item) as CFDictionary, [kSecValueData: data] as CFDictionary)
        }
        guard status == errSecSuccess else { throw DeviceVaultError.keychain(status) }
    }

    private func query(_ item: String) -> [CFString: Any] {
        var query: [CFString: Any] = [
            kSecClass: kSecClassGenericPassword, kSecAttrService: service,
            kSecAttrAccount: "\(profile.uuidString)/\(item)",
        ]
        if let testKeychain { query[kSecMatchSearchList] = [testKeychain] }
        else {
            query[kSecUseDataProtectionKeychain] = true
            query[kSecAttrSynchronizable] = false
        }
        if let accessGroup { query[kSecAttrAccessGroup] = accessGroup }
        return query
    }

    private func read(_ item: String) throws -> Data? {
        var request = query(item)
        request[kSecReturnData] = true
        request[kSecMatchLimit] = kSecMatchLimitOne
        var output: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &output)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess else { throw DeviceVaultError.keychain(status) }
        guard let data = output as? Data else { throw DeviceVaultError.malformedItem }
        return data
    }

    private func add(_ data: Data, item: String) -> OSStatus {
        var request = query(item)
        request[kSecValueData] = data
        if let testKeychain {
            request.removeValue(forKey: kSecMatchSearchList)
            request[kSecUseKeychain] = testKeychain
        } else { request[kSecAttrAccessible] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly }
        return SecItemAdd(request as CFDictionary, nil)
    }
}

/// Source credentials separately from endpoint URLs. A bootstrap code is an
/// exact, single-use credential, never combined with another credential.
public struct GatewayCredentials: Codable, Sendable {
    public var token: String?
    public var deviceToken: String?
    public var password: String?
    public var bootstrapToken: String?
    package var nonce: String?

    public init(token: String? = nil, deviceToken: String? = nil, password: String? = nil, bootstrapToken: String? = nil) {
        self.token = token
        self.deviceToken = deviceToken
        self.password = password
        self.bootstrapToken = bootstrapToken
    }

    var signedCredential: String {
        bootstrapToken ?? [token, deviceToken, password].compactMap { $0.map(wireTrim) }.first { !$0.isEmpty } ?? ""
    }
}

package struct SignedDevice: Codable, Sendable, Equatable {
    package let id: String
    package let publicKey: String
    package let signature: String
    package let signedAt: Int64
    package let nonce: String

    package static func preimage(id: String, client: ClientMetadata, role: GatewayRole, scopes: [String],
                                 signedAt: Int64, auth: GatewayCredentials, nonce: String) -> Data {
        Data(["v3", wireTrim(id), wireTrim(client.id), wireTrim(client.mode), role.rawValue,
              scopes.joined(separator: ","), String(signedAt), auth.signedCredential, wireTrim(nonce),
              asciiLower(wireTrim(client.platform)), asciiLower(wireTrim(client.deviceFamily ?? ""))]
            .joined(separator: "|").utf8)
    }

    package static func sign(key: Curve25519.Signing.PrivateKey, client: ClientMetadata, role: GatewayRole,
                             scopes: [String], signedAt: Int64, auth: GatewayCredentials, nonce: String) throws -> Self {
        let pub = key.publicKey.rawRepresentation
        let id = gatewayDeviceID(pub)
        let bytes = preimage(id: id, client: client, role: role, scopes: scopes, signedAt: signedAt, auth: auth, nonce: nonce)
        return Self(id: id, publicKey: base64url(pub), signature: base64url(try key.signature(for: bytes)),
                    signedAt: signedAt, nonce: nonce)
    }
}

package func gatewayDeviceID(_ rawPublicKey: Data) -> String {
    SHA256.hash(data: rawPublicKey).map { String(format: "%02x", $0) }.joined()
}

func asciiLower(_ string: String) -> String {
    String(decoding: string.utf8.map { (65...90).contains($0) ? $0 + 32 : $0 }, as: UTF8.self)
}

package func wireTrim(_ string: String) -> String {
    let scalars = string.unicodeScalars
    func space(_ scalar: Unicode.Scalar) -> Bool {
        switch scalar.value {
        case 0x09...0x0D, 0x20, 0x85, 0xA0, 0x1680, 0x2000...0x200A, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000: true
        default: false
        }
    }
    guard let start = scalars.firstIndex(where: { !space($0) }),
          let end = scalars.lastIndex(where: { !space($0) }) else { return "" }
    return String(scalars[start...end])
}

private func base64url(_ data: Data) -> String {
    data.base64EncodedString().replacingOccurrences(of: "+", with: "-")
        .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
}
