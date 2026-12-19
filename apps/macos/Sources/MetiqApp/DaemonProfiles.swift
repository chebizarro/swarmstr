import Darwin
import Foundation
import MetiqKit

struct PairingNeedsOperator: Error {
    let deviceID: String
}

struct DaemonProfiles: Sendable {
    static let scopes = ["operator.read", "operator.write", "operator.approvals"]
    let store: NativeProfileStore
    let vault: @Sendable (NativeProfile) -> any DeviceVault
    private let metadata = ClientMetadata(id: "metiq-macos", version: "0.1.0", mode: "ui", deviceFamily: "Mac")

    func options(_ profile: NativeProfile, vault: any DeviceVault) throws -> GatewayOptions {
        // The current MetiqKit dialer only admits plain WebSocket on loopback.
        // Never route a FIPS or relay credential through a different transport.
        guard profile.transport == .local else { throw GatewayFailure.unsupported }
        guard let endpoint = URL(string: profile.endpoint), endpoint.port.map({ (1...65535).contains($0) }) ?? true else {
            throw GatewayFailure.invalidEndpoint
        }
        return GatewayOptions(endpoint: endpoint, client: metadata, scopes: Self.scopes, vault: vault) {
            guard let token = try await vault.loadDeviceToken() else { throw GatewayFailure.pairingIncomplete }
            return GatewayCredentials(deviceToken: token)
        }
    }

    func connect(_ profile: NativeProfile, after failure: GatewayFailure?) async throws -> GatewayConnection {
        let options = try options(profile, vault: vault(profile))
        if let failure { return try await GatewayConnection.reconnect(options, after: failure) }
        return try await GatewayConnection.dial(options)
    }

    // Only called after explicit confirmation of the exact profile and source.
    func pair(_ profile: NativeProfile, bootstrapPath: String, setupCode: String) async throws {
        let vault = vault(profile)
        let options = try options(profile, vault: vault)
        let key = try await vault.createKey()
        let deviceID = gatewayDeviceID(key.rawRepresentation)
        let code: String
        if !setupCode.isEmpty {
            code = setupCode
        } else {
            guard let shared = readBootstrapToken(bootstrapPath) else {
                throw PairingNeedsOperator(deviceID: deviceID)
            }
            let issuer = GatewayOptions(endpoint: options.endpoint, client: metadata,
                                        scopes: Self.scopes + ["operator.admin"], vault: vault) {
                GatewayCredentials(token: shared)
            }
            code = try await GatewayConnection.withConnection(issuer) { connection in
                let reply = try await connection.call("device.pair.code", params: .object([
                    "scopes": .array(Self.scopes.map(JSONValue.string)),
                ]))
                guard let code = reply?["code"]?.string, !wireTrim(code).isEmpty,
                      let expires = reply?["expiresAtMs"]?.integer, expires > nowMS(),
                      let scopes = reply?["scopes"]?.array, Set(scopes.compactMap(\.string)) == Set(Self.scopes) else {
                    throw GatewayFailure.protocolViolation
                }
                return code
            }
        }
        let redemption = GatewayOptions(endpoint: options.endpoint, client: metadata, scopes: Self.scopes, vault: vault) {
            GatewayCredentials(bootstrapToken: code)
        }
        try await GatewayConnection.withConnection(redemption) { _ in
            guard try await vault.loadDeviceToken() != nil else { throw GatewayFailure.pairingIncomplete }
        }
        try Task.checkCancellation()
        try await store.save(profile)
    }
}

func nowMS() -> Int64 { Int64(Date().timeIntervalSince1970 * 1000) }

/// Walk the configured path with openat; neither an ancestor nor the final
/// file can redirect credential lookup via a symlink. Validate the opened fd.
func readBootstrapToken(_ path: String) -> String? {
    let parts = path.split(separator: "/")
    guard path.hasPrefix("/"), !path.contains("\0"), let name = parts.last,
          parts.allSatisfy({ $0 != "." && $0 != ".." }) else { return nil }
    var parent = open("/", O_RDONLY | O_DIRECTORY | O_CLOEXEC)
    guard parent >= 0 else { return nil }
    defer { Darwin.close(parent) }
    for part in parts.dropLast() {
        let child = openat(parent, String(part), O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard child >= 0 else { return nil }
        Darwin.close(parent)
        parent = child
    }
    let fd = openat(parent, String(name), O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
    guard fd >= 0 else { return nil }
    let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
    var info = stat()
    // Bootstrap documents can include other config, but never read an unbounded file.
    guard fstat(fd, &info) == 0, info.st_mode & S_IFMT == S_IFREG, info.st_uid == getuid(),
          info.st_mode & 0o7777 == 0o600, info.st_size <= 1_048_576,
          let bytes = try? handle.read(upToCount: 1_048_577), bytes.count <= 1_048_576,
          let json = try? JSONDecoder().decode(JSONValue.self, from: bytes),
          let token = json["gateway_ws_token"]?.string, !wireTrim(token).isEmpty else { return nil }
    return token
}
