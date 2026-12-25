import CryptoKit
import Foundation
import MetiqKit

private enum SmokeOutboxFailure: Error { case cachePolicy, preSubmitState, statusDidNotSettle }

private actor SmokeCacheVault: DesktopCacheVault {
    private var keys: [String: Data] = [:]
    func desktopCacheKey(_ namespace: String) -> Data? { keys[namespace] }
    func createDesktopCacheKey(_ namespace: String, key: Data) { keys[namespace] = key }
    func deleteDesktopCacheKey(_ namespace: String) { keys[namespace] = nil }
}

private func smokeOutbox(_ connection: GatewayConnection, profile: NativeProfile,
                         session: String, device: String) async throws -> String {
    let history = try await connection.call("chat.history", params: .object(["sessionKey": .string(session)]))
    guard history?["cachePolicy"]?.string == "allowed" else { throw SmokeOutboxFailure.cachePolicy }
    let root = FileManager.default.temporaryDirectory.appending(path: "metiq-outbox-smoke-" + UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: root) }
    let binding = DesktopCacheNamespace(profile: profile.id, credential: profile.credentialRef,
                                        device: device, role: connection.grant.role.rawValue)
    let store = try await DesktopStore.open(root: root, namespace: binding, authenticated: binding,
                                            enabled: true, vault: SmokeCacheVault())
    let outbox = DesktopOutbox(binding: binding, store: store)
    let id = try await outbox.enqueue(session: session, text: "Say contract ok", agent: nil, cacheAllowed: true)
    try await outbox.drain(for: binding, idleSessions: [session], reconcile: false) { method, params in
        guard method == .method_chat_submit, try await store.outboxRows().first?.state == .sending else {
            throw GatewayFailure.protocolViolation
        }
        let reply = try await connection.call(method.rawValue, params: .object(params))
        // Discard the accepted reply at the outbox boundary, not before admission.
        guard reply?["state"]?.string == "accepted" else { throw GatewayFailure.protocolViolation }
        return .result(nil)
    }
    guard try await store.outboxRows().first?.state == .ambiguous else { throw SmokeOutboxFailure.preSubmitState }
    try await outbox.drain(for: binding, idleSessions: [], reconcile: true) { method, params in
        guard method == .method_chat_submitStatus else { throw GatewayFailure.protocolViolation }
        return .result(try await connection.call(method.rawValue, params: .object(params)))
    }
    guard try await store.outboxRows().isEmpty,
          let run = try await connection.call("chat.submitStatus", params: .object([
            "clientMessageId": .string(id.uuidString.lowercased()),
                   ]))?["runId"]?.string else { throw SmokeOutboxFailure.statusDidNotSettle }
    try await store.close()
    print("Metiq outbox smoke: committed before submit, recovered discarded reply via live receipt ledger")
    return run
}

/// Invoked by the isolated Go conformance harness. Never constructs DesktopApp
/// or uses the production profile directory, defaults, or Keychain.
func runSmoke(_ args: [String]) async throws {
    let testOutbox = args.count == 4 && args[3] == "outbox"
    guard args.count == 3 || testOutbox, let release = URL(string: args[2]), release.scheme == "http",
          release.host == "127.0.0.1", release.user == nil, release.password == nil else {
        throw GatewayFailure.invalidRequest
    }
    // Fixture ACL in TestLiveGatewayClientConformance; not a production seed.
    var seed = Data(repeating: 0, count: 32)
    seed[0] = 42
    let vault = MemoryDeviceVault(key: try Curve25519.Signing.PrivateKey(rawRepresentation: seed))
    let profiles = DaemonProfiles(store: NativeProfileStore()) { _ in vault }
    let profile = try NativeProfile(id: UUID(), transport: .local, endpoint: args[0], credentialRef: UUID())
    do { try await profiles.pair(profile, bootstrapPath: args[1], setupCode: "") }
    catch { print("Metiq fixture pairing failed"); throw error }
    guard try await profiles.store.load(profile.id) == profile else { throw GatewayFailure.pairingIncomplete }
    let connection: GatewayConnection
    do { connection = try await profiles.connect(profile) }
    catch { print("Metiq fixture device-token dial failed"); throw error }
    do {
        let stream: AsyncThrowingStream<GatewayEvent, any Error>
        do { stream = try await connection.subscribe(["chat"]) }
        catch { print("Metiq fixture chat subscription failed"); throw error }
        let session = "contract-app"
        let run: String
        if testOutbox {
            guard let shared = readBootstrapToken(args[1]) else { throw GatewayFailure.invalidRequest }
            let key = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
            let issuer = GatewayOptions(endpoint: try profiles.options(profile, vault: vault).endpoint,
                client: ClientMetadata(id: "metiq-macos", version: "0.1.0", mode: "ui", deviceFamily: "Mac"),
                scopes: ["operator.admin"], vault: MemoryDeviceVault(key: key)) { GatewayCredentials(token: shared) }
            try await GatewayConnection.withConnection(issuer) { admin in
                _ = try await admin.call("sessions.create", params: .object(["key": .string(session)]))
            }
            run = try await smokeOutbox(connection, profile: profile, session: session,
                                        device: gatewayDeviceID(key.publicKey.rawRepresentation))
        } else {
            let accepted = try await connection.call("agent", params: .object([
                "session_id": .string(session), "message": .string("Say contract ok"),
            ]))
            guard let id = accepted?["run_id"]?.string else { throw GatewayFailure.protocolViolation }
            run = id
        }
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
