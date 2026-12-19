import CryptoKit
import Foundation
import Testing
@testable import MetiqKit

private func fixtures(_ path: String) throws -> Data {
    var root = URL(fileURLWithPath: #filePath)
    for _ in 0..<5 { root.deleteLastPathComponent() }
    return try Data(contentsOf: root.appending(path: "docs/protocols/schema/gateway-v4/\(path)"))
}

@Test func deviceV3Vectors() throws {
    struct Vector: Decodable {
        struct Connect: Decodable {
            let client: ClientMetadata
            let role: GatewayRole?
            let scopes: [String]?
            let device: SignedDevice
            let auth: GatewayCredentials
        }
        let name, seedHex, preimageHex, publicKeyHex: String
        let connect: Connect
    }
    let vectors = try JSONDecoder().decode([Vector].self, from: fixtures("vectors/device_auth_v3.json"))
    #expect(!vectors.isEmpty)
    for vector in vectors {
        let seed = try #require(Data(hex: vector.seedHex))
        let key = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
        let c = vector.connect
        #expect(key.publicKey.rawRepresentation.hex == vector.publicKeyHex, "\(vector.name)")
        #expect(c.auth.nonce == c.device.nonce, "\(vector.name)")
        let preimage = SignedDevice.preimage(id: c.device.id, client: c.client, role: c.role ?? .operator,
                                            scopes: c.scopes ?? [], signedAt: c.device.signedAt, auth: c.auth, nonce: c.device.nonce)
        #expect(preimage.hex == vector.preimageHex, "\(vector.name)")
        let result = try SignedDevice.sign(key: key, client: c.client, role: c.role ?? .operator,
                                           scopes: c.scopes ?? [], signedAt: c.device.signedAt, auth: c.auth, nonce: c.device.nonce)
        #expect(result.id == c.device.id && result.publicKey == c.device.publicKey, "\(vector.name)")
        #expect(result.signedAt == c.device.signedAt && result.nonce == c.device.nonce, "\(vector.name)")
        // CryptoKit can randomize Ed25519 signing. Both signatures must verify
        // for the exact vector bytes; the deterministic Go encoding is not a
        // restriction on the live protocol.
        for signature in [c.device.signature, result.signature] {
            #expect(signature.utf8.count == 86 && !signature.contains("="))
            let bytes = try #require(Data(base64Encoded: signature.replacingOccurrences(of: "-", with: "+")
                .replacingOccurrences(of: "_", with: "/") + "=="))
            #expect(bytes.count == 64 && key.publicKey.isValidSignature(bytes, for: preimage), "\(vector.name)")
        }
    }
}

@Test func fipsAddressVectors() throws {
    struct Vector: Decodable { let npub, publicKeyHex, ipv6: String }
    let vectors = try JSONDecoder().decode([Vector].self, from: fixtures("vectors/fips_derivation.json"))
    #expect(!vectors.isEmpty)
    for vector in vectors {
        let bytes = try FIPSPeerAddress.publicKeyBytes(npub: vector.npub)
        #expect(bytes.hex == vector.publicKeyHex)
        let address = try FIPSPeerAddress.ipv6Bytes(npub: vector.npub)
        let words = try vector.ipv6.split(separator: ":").map { word in try #require(UInt16(word, radix: 16)) }
        #expect(address == Data(words.flatMap { [UInt8($0 >> 8), UInt8(truncatingIfNeeded: $0)] }))
    }
    #expect(throws: GatewayFailure.invalidRequest) {
        try FIPSPeerAddress.ipv6Bytes(npub: vectors[0].npub.dropLast() + "q")
    }
}

@Test func strictEnvelopesAndNull() throws {
    let decoder = JSONDecoder()
    let invalid = [
        #"{"type":"req","id":"a","method":"connect"}"#,
        #"{"type":"res","id":"a","ok":1}"#,
        #"{"type":"res","id":" ","ok":true}"#,
        #"{"type":"res","id":"a","ok":false}"#,
        #"{"type":"res","id":"a","ok":false,"error":{"code":"","message":"bad"}}"#,
        #"{"type":"res","id":"a","ok":true,"error":{"code":"ERR","message":"bad"}}"#,
        #"{"type":"event","event":"chat","seq":-1}"#,
        #"{"type":"event","event":"chat","seq":null}"#,
    ]
    for frame in invalid {
        #expect(throws: (any Error).self) { try decoder.decode(GatewayFrame.self, from: Data(frame.utf8)) }
    }
    for (suffix, want) in [("", nil), (#", "payload":null"#, JSONValue.null)] {
        let raw = Data((#"{"type":"res","id":"a","ok":true,"future":{"any":1}"# + suffix + "}").utf8)
        guard case .response(let id, let result) = try decoder.decode(GatewayFrame.self, from: raw) else {
            Issue.record("expected response"); return
        }
        #expect(id == "a")
        #expect(try result.get() == want)
    }
    let json = try JSONValue.encode(GatewayRequest(id: "x", method: "sessions.list", params: .object([:])))
    #expect(json == .object(["type": .string("req"), "id": .string("x"), "method": .string("sessions.list"), "params": .object([:])]))
}

@Test func localRequestSafety() throws {
    #expect(throws: GatewayFailure.invalidEndpoint) { try WebSocket.validate(URL(string: "ws://example.invalid/ws")!) }
    #expect(throws: GatewayFailure.invalidEndpoint) { try WebSocket.validate(URL(string: "wss://example.invalid/ws?token=secret")!) }
    #expect(throws: GatewayFailure.invalidRequest) { try DesktopRequests.validate("chat.abort", .object([:])) }
    #expect(throws: GatewayFailure.invalidRequest) { try DesktopRequests.validate("chat.history", .object(["session_id": .string("legacy")])) }
    #expect(throws: GatewayFailure.invalidRequest) { try DesktopRequests.validate("sessions.list", .object(["unknown": .bool(true)])) }
}

@Test func generationFenceAndDeltaReconciliation() throws {
    let generation = UUID()
    var preview = ChatPreview(generation: generation)
    let payload: JSONValue = .object(["sessionKey": .string("s"), "runId": .string("r"), "seq": .integer(1),
                                      "state": .string("delta"), "deltaText": .string("draft")])
    let push = GatewayPush(name: "chat", payload: payload, sequence: nil, stateVersion: nil)
    #expect(try preview.apply(GatewayEvent(generation: generation, push: push)))
    #expect(try !preview.apply(GatewayEvent(generation: UUID(), push: push)))
    preview.interrupt()
    #expect(preview.interrupted && !preview.terminal)
    let baseline = try ChatHistory(session: "s", payload: .object(["kind": .string("full"), "deltaCursor": .string("c1"),
        "messages": .array([.string("one")]), "pendingInputs": .object(["items": .array([])]), "inFlightRun": .object(["id": .string("r")])]), requestedCursor: false)
    let delta = try ChatHistory(session: "s", payload: .object(["kind": .string("delta"), "deltaCursor": .string("c2"),
        "messages": .array([.string("two")]), "inFlightRun": .null]), requestedCursor: true)
    let applied = try delta.reconciling(baseline.reconciling(nil))
    #expect(applied.messages == [.string("one"), .string("two")])
    #expect(applied.projections["inFlightRun"] == .null)
    #expect(applied.projections["pendingInputs"] == baseline.projections["pendingInputs"])
}

private extension Data {
    var hex: String { map { String(format: "%02x", $0) }.joined() }
    init?(hex: String) {
        let bytes = Array(hex.utf8)
        guard bytes.count.isMultiple(of: 2) else { return nil }
        self.init()
        for i in stride(from: 0, to: bytes.count, by: 2) {
            guard let byte = UInt8(String(decoding: bytes[i..<(i + 2)], as: UTF8.self), radix: 16) else { return nil }
            append(byte)
        }
    }
}
