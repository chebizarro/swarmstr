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

private func smokePendingEdits(_ connection: GatewayConnection, profile: NativeProfile,
                               profiles: DaemonProfiles, device: String) async throws {
    let root = FileManager.default.temporaryDirectory.appending(path: "metiq-pending-smoke-" + UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: root) }
    let binding = DesktopCacheNamespace(profile: profile.id, credential: profile.credentialRef,
                                        device: device, role: connection.grant.role.rawValue)
    let store = try await DesktopStore.open(root: root, namespace: binding, authenticated: binding,
                                           enabled: true, vault: SmokeCacheVault())
    let edits = DesktopPendingEdits(binding: binding, store: store)
    do {
        let created = try await connection.call("tasks.create", params: .object(["task": .object([
            "title": .string("Pending edit fixture"), "instructions": .string("Do not dispatch"),
        ])]))
        guard let task = created?["task"], let id = task["task_id"]?.string,
              let base = task["revision"], let title = task["title"] else { throw GatewayFailure.protocolViolation }
        let target = DesktopPendingEdits.Target.task(id)
        let originals = ["title": title]
        let row = try await edits.save(target: target, base: base, originals: originals,
                                       changes: ["title": .string("Edited fixture")], now: 1)
        let result = try await edits.submit(target, reviewed: row, now: 2) { method, params in
            let reply = try await connection.call(method, params: params)
            if method == "tasks.update" {
                // Simulate loss of the successful reply at the persistence boundary.
                guard reply?["task"]?["title"]?.string == "Edited fixture" else { return reply }
                await connection.close()
                throw GatewayFailure.indeterminate
            }
            return reply
        }
        guard result.state == .submitting else { throw GatewayFailure.protocolViolation }
        let fresh = try await profiles.connect(profile)
        do {
            let settled = try await edits.reconcile(target, now: 3) { method, params in
                guard method == "tasks.get" else { throw GatewayFailure.protocolViolation }
                return try await fresh.call(method, params: params)
            }
            guard settled.state == .applied else { throw GatewayFailure.protocolViolation }
            try await edits.discard(row.id)
            let stale = try await edits.save(target: target, base: base, originals: originals,
                                             changes: ["title": .string("Stale fixture")], now: 4)
            let conflict = try await edits.submit(target, reviewed: stale, now: 5) { method, params in
                try await fresh.call(method, params: params)
            }
            guard conflict.state == .conflict else { throw GatewayFailure.protocolViolation }
            await fresh.close()
        } catch {
            await fresh.close()
            throw error
        }
        try await store.close()
    } catch {
        try? await store.close()
        throw error
    }
    print("Metiq pending edits smoke: live conditional task update, lost-result read reconciliation, stale-revision conflict")
}

/// Invoked by the isolated Go conformance harness. Never constructs DesktopApp
/// or uses the production profile directory, defaults, or Keychain.
#if DEBUG
private func smokeOutboxProcess(_ directory: String, phase: String) async throws {
    let root = URL(fileURLWithPath: directory, isDirectory: true)
    let keyFile = root.appending(path: "fixture-vault-key")
    let binding = DesktopCacheNamespace(profile: UUID(uuidString: "00000000-0000-4000-8000-000000000001")!,
                                        credential: UUID(uuidString: "00000000-0000-4000-8000-000000000002")!,
                                        device: "fixture-device", role: "operator")
    let vault = SmokeCacheVault()
    let sending = phase == "send"
    if !sending {
        try await vault.createDesktopCacheKey(binding.slot, key: Data(contentsOf: keyFile))
    }
    let store = try await DesktopStore.open(root: root, namespace: binding, authenticated: sending ? binding : nil,
                                            enabled: true, vault: vault)
    let outbox = DesktopOutbox(binding: binding, store: store)
    if sending {
        let id = try await outbox.enqueue(session: "s", text: "hello", agent: nil, cacheAllowed: true)
        try await outbox.drain(for: binding, idleSessions: ["s"], reconcile: false) { method, params in
            guard method == .method_chat_submit, params["clientMessageId"]?.string == id.uuidString.lowercased(),
                  try await store.outboxRows().map(\.state) == [.sending],
                  let key = await vault.desktopCacheKey(binding.slot) else { throw SmokeOutboxFailure.preSubmitState }
            try key.write(to: keyFile, options: .atomic)
            FileHandle.standardOutput.write(Data((id.uuidString.lowercased() + "\n").utf8))
            // The supervisor keeps stdin open and kills this process before a reply.
            _ = FileHandle.standardInput.readDataToEndOfFile()
            throw SmokeOutboxFailure.preSubmitState
        }
        throw SmokeOutboxFailure.preSubmitState
    }
    guard UUID(uuidString: phase) != nil else { throw SmokeOutboxFailure.preSubmitState }
    for _ in 0..<2 {
        try await outbox.drain(for: binding, idleSessions: ["s"], reconcile: true) { method, params in
            guard method == .method_chat_submitStatus, params["clientMessageId"]?.string == phase,
                  try await store.outboxRows().map(\.state) == [.ambiguous] else { throw SmokeOutboxFailure.preSubmitState }
            FileHandle.standardOutput.write(Data("status\n".utf8))
            return .result(.object(["state": .string("notFound"), "clientMessageId": .string(phase)]))
        }
    }
    guard try await store.outboxRows().map(\.state) == [.ambiguous] else { throw SmokeOutboxFailure.statusDidNotSettle }
    try await store.close()
}
#endif

func runSmoke(_ args: [String]) async throws {
    #if DEBUG
    if args.count == 3, args[0] == "outbox-process-child" {
        try await smokeOutboxProcess(args[1], phase: args[2])
        return
    }
    #endif
    let testOutbox = args.count == 5 && args[3] == "outbox"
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
    let setupCode = testOutbox ? try String(contentsOfFile: args[4], encoding: .utf8) : ""
    do { try await profiles.pair(profile, bootstrapPath: args[1], setupCode: setupCode) }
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
            let key = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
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
        if testOutbox {
            let key = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
            try await smokePendingEdits(connection, profile: profile, profiles: profiles,
                                        device: gatewayDeviceID(key.publicKey.rawRepresentation))
        }
        await connection.close()
        print("Metiq app smoke: paired, reconnected with device token, streamed provisional and final chat")
    } catch {
        await connection.close()
        throw error
    }
}
