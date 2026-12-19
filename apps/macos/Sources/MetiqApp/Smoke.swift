import CryptoKit
import Foundation
import MetiqKit

/// Invoked by the isolated Go conformance harness. Never constructs DesktopApp
/// or uses the production profile directory, defaults, or Keychain.
func runSmoke(_ args: [String]) async throws {
    guard args.count == 3, let release = URL(string: args[2]), release.scheme == "http",
          release.host == "127.0.0.1", release.user == nil, release.password == nil else {
        throw GatewayFailure.invalidRequest
    }
    // Fixture ACL in TestLiveGatewayClientConformance; not a production seed.
    var seed = Data(repeating: 0, count: 32)
    seed[0] = 42
    let vault = MemoryDeviceVault(key: try Curve25519.Signing.PrivateKey(rawRepresentation: seed))
    let profiles = DaemonProfiles(store: NativeProfileStore()) { _ in vault }
    let profile = try NativeProfile(id: UUID(), transport: .local, endpoint: args[0], credentialRef: UUID())
    try await profiles.pair(profile, bootstrapPath: args[1], setupCode: "")
    guard try await profiles.store.load(profile.id) == profile else { throw GatewayFailure.pairingIncomplete }
    let connection = try await profiles.connect(profile, after: nil)
    do {
        let stream = try await connection.subscribe(["chat"])
        let session = "contract-app"
        let accepted = try await connection.call("agent", params: .object([
            "session_id": .string(session), "message": .string("Say contract ok"),
        ]))
        guard let run = accepted?["run_id"]?.string else { throw GatewayFailure.protocolViolation }
        var preview = ChatPreview(generation: connection.generation)
        var released = false
        for try await event in stream {
            let chat = try ChatEvent(event.push)
            guard chat.runID == run, chat.sessionKey == session else { continue }
            try preview.apply(event)
            if !released, preview.text == "contract ", !preview.terminal {
                let config = URLSessionConfiguration.ephemeral
                config.connectionProxyDictionary = [:]
                let http = URLSession(configuration: config)
                defer { http.invalidateAndCancel() }
                let (_, response) = try await http.data(from: release)
                guard (response as? HTTPURLResponse)?.statusCode == 204 else { throw GatewayFailure.protocolViolation }
                released = true
            }
            if preview.terminal { break }
        }
        guard released, preview.last?.state == .final, preview.text == "contract ok" else { throw GatewayFailure.protocolViolation }
        await connection.close()
        print("Metiq app smoke: paired, reconnected with device token, streamed provisional and final chat")
    } catch {
        await connection.close()
        throw error
    }
}
