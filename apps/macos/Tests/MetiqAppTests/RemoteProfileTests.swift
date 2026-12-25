import CryptoKit
import Foundation
import Security
import Testing
@testable import MetiqApp
@testable import MetiqKit

struct FixturePeer {
    static let directory = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("docs/protocols/schema/gateway-v4/fixtures/wss")

    let process: Process
    let port: Int
    let scratch: URL

    init(tls: Bool, downgradePort: Int? = nil, terminalFlood: Bool = false) throws {
        let scratch = (ProcessInfo.processInfo.environment["TMPDIR"].map { URL(fileURLWithPath: $0) }
            ?? FileManager.default.temporaryDirectory).appendingPathComponent("metiq-wss-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: scratch, withIntermediateDirectories: false,
                                                attributes: [.posixPermissions: 0o700])
        var started = false
        defer { if !started { try? FileManager.default.removeItem(at: scratch) } }
        if tls {
            let certificates = Process()
            certificates.executableURL = URL(fileURLWithPath: "/bin/sh")
            certificates.arguments = [Self.directory.appendingPathComponent("certificates.sh").path, scratch.path]
            certificates.standardError = FileHandle.nullDevice
            try certificates.run()
            certificates.waitUntilExit()
            try #require(certificates.terminationStatus == 0)
        }
        let process = Process()
        let pipe = Pipe()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
        let mode = terminalFlood ? "terminal-flood" : tls ? "tls" : "plain"
        process.arguments = [Self.directory.appendingPathComponent("peer.py").path, mode,
                             scratch.path, String(downgradePort ?? 0)]
        process.standardOutput = pipe
        try process.run()
        do {
            var line = Data()
            while let byte = try pipe.fileHandleForReading.read(upToCount: 1), let first = byte.first, first != 10 {
                line.append(first)
            }
            port = try #require(Int(String(decoding: line, as: UTF8.self)))
            self.process = process
            self.scratch = scratch
            started = true
        } catch {
            process.terminate()
            process.waitUntilExit()
            throw error
        }
    }

    func close() {
        process.terminate()
        process.waitUntilExit()
        try? FileManager.default.removeItem(at: scratch)
    }

    func profile(_ transport: NativeProfile.Transport, host: String = "127.0.0.1", path: String = "/ws") throws -> NativeProfile {
        let scheme = transport == .wss ? "wss" : "ws"
        return try NativeProfile(id: UUID(), transport: transport, endpoint: "\(scheme)://\(host):\(port)\(path)", credentialRef: UUID())
    }

    func root() throws -> SecCertificate {
        let pem = try String(contentsOf: scratch.appendingPathComponent("ca.pem"), encoding: .utf8)
        let base64 = pem.split(whereSeparator: \.isNewline).filter { !$0.hasPrefix("-----") }.joined()
        let der = try #require(Data(base64Encoded: base64))
        return try #require(SecCertificateCreateWithData(nil, der as CFData))
    }
}

@Test(.timeLimit(.minutes(1))) func ProfileWSSRequiresValidTLS() async throws {
    let plaintext = try FixturePeer(tls: false)
    defer { plaintext.close() }
    let peer = try FixturePeer(tls: true, downgradePort: plaintext.port)
    defer { peer.close() }
    let profile = try peer.profile(.wss)
    let service = DaemonProfiles(store: NativeProfileStore()) { _ in MemoryDeviceVault() }
    let endpoint = try service.options(profile, vault: MemoryDeviceVault()).endpoint
    let untrusted = WebSocket(endpoint)
    defer { untrusted.close() }
    await #expect(throws: GatewayFailure.trust) { try await untrusted.receive() }

    let root = try peer.root()
    let trusted = WebSocket(endpoint, fixtureRoot: root)
    defer { trusted.close() }
    guard case .event(let challenge) = try await trusted.receive() else {
        Issue.record("Expected the fixture's gateway challenge over valid TLS")
        return
    }
    #expect(challenge.name == "connect.challenge")
    trusted.close()

    for (host, path) in [("localhost", "/ws"), ("127.0.0.1", "/redirect"), ("127.0.0.1", "/downgrade")] {
        let row = try peer.profile(.wss, host: host, path: path)
        let wire = WebSocket(try #require(URL(string: row.endpoint)), fixtureRoot: root)
        defer { wire.close() }
        // URLSession may report an explicit challenge cancellation as closed.
        await #expect(throws: GatewayFailure.self) { try await wire.receive() }
    }
    for target in [peer, plaintext] {
        #expect(!FileManager.default.fileExists(atPath: target.scratch.appendingPathComponent("unexpected-redirect").path))
    }
    let normalized = try peer.profile(.wss, path: "/a/../ws")
    #expect(throws: GatewayFailure.invalidEndpoint) {
        try WebSocket.validate(try #require(URL(string: normalized.endpoint)))
    }
    #expect(throws: NativeProfileError.self) {
        try NativeProfile(id: profile.id, transport: .wss, endpoint: "ws://127.0.0.1:\(peer.port)/ws", credentialRef: profile.credentialRef)
    }
}

@Test func fipsStopsBeforeTransport() async throws {
    let service = DaemonProfiles(store: NativeProfileStore(), bootstrapReader: { _ in
        Issue.record("FIPS must not read local bootstrap credentials")
        return nil
    }) { _ in
        Issue.record("FIPS must stop before opening a vault or selecting a WebSocket transport")
        return MemoryDeviceVault()
    }
    let peer = "npub10xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqpkge6d"
    let cases: [(String, String, FIPSProfileError)] = [
        ("fd13:2f39:a98c:31ba:addb:a652:5f5d:43f2", peer, .unavailable),
        ("fd01:35da:2f8a:cf7b:9e30:9093:9432:e476", peer, .invalidBinding),
        ("fd13:2f39:a98c:31ba:addb:a652:5f5d:43f2", String(peer.dropLast()) + "q", .invalidBinding)
    ]
    for (address, pin, expected) in cases {
        let profile = try NativeProfile(id: UUID(), transport: .fips, endpoint: "ws://[\(address)]:1339/ws",
                                        peerPublicKey: pin, credentialRef: UUID())
        await #expect(throws: expected) { try await service.connect(profile) }
        await #expect(throws: expected) {
            try await service.pair(profile, bootstrapPath: "/unused/bootstrap.json", setupCode: "fixture-code")
        }
    }
}

@Test(.timeLimit(.minutes(1))) func RemoteNeverReadsLocalBootstrap() async throws {
    let peer = try FixturePeer(tls: true)
    defer { peer.close() }
    let profile = try peer.profile(.wss)
    let store = NativeProfileStore()
    let vault = MemoryDeviceVault()
    let service = DaemonProfiles(store: store, bootstrapReader: { _ in
        Issue.record("Remote pairing attempted local bootstrap I/O")
        return "never-send-this"
    }) { _ in vault }
    await #expect(throws: PairingRecovery.remoteCodeRequired) {
        try await service.pair(profile, bootstrapPath: "/unused/local-bootstrap.json", setupCode: "")
    }
    #expect(await vault.loadKey() == nil)
    await #expect(throws: GatewayFailure.trust) {
        try await service.pair(profile, bootstrapPath: "/unused/local-bootstrap.json", setupCode: "fixture-code")
    }
    #expect(await vault.loadDeviceToken() == nil)
    #expect(try await store.load(profile.id) == nil)
}

private struct CheckedVault: DeviceVault {
    let underlying = MemoryDeviceVault()
    let store: NativeProfileStore
    let profile: NativeProfile
    let failWrite: Bool

    func loadKey() async throws -> Curve25519.Signing.PrivateKey? { await underlying.loadKey() }
    func createKey() async throws -> Curve25519.Signing.PublicKey { await underlying.createKey() }
    func loadDeviceToken() async throws -> String? { await underlying.loadDeviceToken() }
    func storeDeviceToken(_ token: String) async throws {
        #expect(try await store.load(profile.id) == nil)
        if failWrite { throw DeviceVaultError.malformedItem }
        await underlying.storeDeviceToken(token)
    }
}

@Test(.timeLimit(.minutes(1))) func profilePublishesOnlyAfterTokenPersistence() async throws {
    let peer = try FixturePeer(tls: false)
    defer { peer.close() }
    for failWrite in [true, false] {
        let profile = try peer.profile(.local)
        let store = NativeProfileStore()
        let vault = CheckedVault(store: store, profile: profile, failWrite: failWrite)
        let service = DaemonProfiles(store: store) { _ in vault }
        if failWrite {
            await #expect(throws: PairingRecovery.tokenNotConfirmed) {
                try await service.pair(profile, bootstrapPath: "", setupCode: "fixture-code")
            }
            #expect(try await store.load(profile.id) == nil)
        } else {
            try await service.pair(profile, bootstrapPath: "", setupCode: "fixture-code")
            #expect(try await vault.loadDeviceToken() == "fixture-device-token")
            #expect(try await store.load(profile.id) == profile)
        }
    }
}
