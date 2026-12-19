import Foundation
import Testing
@testable import MetiqIdentity

@Test func nip44PublishedVector() throws {
    let one = try #require(Data(nostrHex: String(repeating: "0", count: 63) + "1", count: 32))
    let two = try #require(Data(nostrHex: String(repeating: "0", count: 63) + "2", count: 32))
    let a = try NostrKey(secret: one), b = try NostrKey(secret: two)
    let nonce = one
    let payload = "AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABee0G5VSK0/9YypIObAtDKfYEAjD35uVkHyB0F4DwrcNaCXlCWZKaArsGrY6M9wnuTMxWfp1RTN9Xga8no+kF5Vsb"
    let key = try a.conversation(with: b.pubkey)
    let actual = try NIP44.encrypt("a", key: key, nonce: nonce)
    #expect(try NIP44.decrypt(actual, key: b.conversation(with: a.pubkey)) == Data("a".utf8))
    // The shared NIP-44 vectors are checked independently of the loopback signer.
    #expect(actual == payload)
    var tampered = try #require(Data(base64Encoded: actual))
    tampered[tampered.count - 1] ^= 1
    #expect(throws: IdentityFailure.invalidPayload) { try NIP44.decrypt(tampered.base64EncodedString(), key: key) }
}

@Test func verifiesGoDaemonNostrConnectResponse() throws {
    // Captured offline from internal/nostr/nip46.Server.HandleNostrConnectURL.
    // Fixture client scalar 1, handler/user scalar 2, secret fixture-only.
    let wire = #"""
    {"kind":24133,"id":"e217e8dccef060d6cbd32826447c594d33249c8c9a3d08993fa244c8d6473229","pubkey":"c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5","created_at":1797647447,"tags":[["p","79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"]],"content":"AvhVT4tvCu00DoOVjnVRYdEt/PksL69+hi+ndATLZ90uVGuIlkH14cXmjwYMSHzRcVm8ykd9Nxx4aHbXmBTMWXhhVBr0UV4ruIUZIriKARPWPSSZzzomP5ftlK1a0+RBvfLTDgR89HiXv9SbkjSXDFr0StSPyoScFpYZJYlTSmZdu48=","sig":"fe8e925d50aedc18c0d44d9c1ff3941b92d8e6804b468c1946ddfcdb6859d1222523e6025e143f21bb68b987f8b9424539fe34256b71a6528d2fcbc8cea959ec"}
    """#
    let event = try JSONDecoder().decode(SignedNostrEvent.self, from: Data(wire.utf8))
    try #require(event.valid())
    let client = try NostrKey(secret: Data(repeating: 0, count: 31) + [1])
    #expect(event.event.kind == 24133)
    #expect(event.event.tags == [["p", client.pubkey]])
    let plaintext = try NIP44.decrypt(event.event.content, key: client.conversation(with: event.pubkey))
    let result = try JSONDecoder().decode(SignerResponse.self, from: plaintext)
    #expect(result.id == "nostrconnect")
    #expect(result.result == "fixture-only")
}

private actor AuthTrace {
    var urls: [URL] = []
    func append(_ url: URL) { urls.append(url) }
}

private func send(_ socket: FixtureSocket, _ frame: [Any]) async throws {
    try await socket.frame(JSONSerialization.data(withJSONObject: frame))
}

private func read(_ socket: FixtureSocket, command: String) async throws -> [Any] {
    let bytes = try await socket.read()
    let frame = try #require(JSONSerialization.jsonObject(with: bytes) as? [Any])
    try #require(frame.first as? String == command)
    return frame
}

private func event(_ frame: [Any]) throws -> SignedNostrEvent {
    try #require(frame.count == 2)
    let event = try JSONDecoder().decode(SignedNostrEvent.self, from: JSONSerialization.data(withJSONObject: frame[1]))
    try #require(event.valid())
    return event
}

private func request(_ socket: FixtureSocket, key: NostrKey, method: String) async throws -> (SignedNostrEvent, SignerRequest) {
    let sent = try event(await read(socket, command: "EVENT"))
    #expect(sent.event.kind == 24133)
    #expect(sent.event.tags == [["p", key.pubkey]])
    let decoded = try JSONDecoder().decode(SignerRequest.self, from: NIP44.decrypt(sent.event.content, key: key.conversation(with: sent.pubkey)))
    #expect(decoded.method == method)
    return (sent, decoded)
}

private func reply(_ socket: FixtureSocket, sub: String, key: NostrKey, to: String,
                   id: String, result: String?, error: String? = nil, duplicate: Bool = false) async throws {
    let text = String(decoding: try JSONEncoder().encode(SignerResponse(id: id, result: result, error: error)), as: UTF8.self)
    let content = try NIP44.encrypt(text, key: key.conversation(with: to))
    let signed = try SignedNostrEvent(.init(kind: 24133, content: content, tags: [["p", to]]), key: key)
    let frame = try ["EVENT", sub, jsonObject(signed)]
    try await send(socket, frame)
    if duplicate { try await send(socket, frame) }
}

private func subscription(_ socket: FixtureSocket, author: String?) async throws -> (String, String) {
    let req = try await read(socket, command: "REQ")
    try #require(req.count == 3)
    let filter = try #require(req[2] as? [String: Any])
    #expect(filter["kinds"] as? [Int] == [24133])
    #expect(filter["since"] as? Int != nil)
    #expect(filter["authors"] as? [String] == author.map { [$0] })
    return try (#require(req[1] as? String), #require((filter["#p"] as? [String])?.first))
}

@Test func bunkerLoopbackAuthChallengeAndExactSignature() async throws {
    let relay = try LoopbackRelay()
    defer { relay.close() }
    let url = try await relay.url(), signer = try NostrKey(), user = try NostrKey()
    let link = try BunkerLink("bunker://\(signer.pubkey)?relay=\(url.absoluteString)&secret=fixture-only")
    let client = try NIP46Client(bunker: link)
    let trace = AuthTrace()
    let seal = UnsignedNostrEvent(kind: 13, content: "opaque", tags: [])
    let draft = UnsignedNostrEvent(kind: 1, content: "quote \" slash / 👋\n", tags: [["t", "fixture"]])
    async let script: Void = {
        let socket = try await relay.socket()
        let (initial, _) = try await subscription(socket, author: signer.pubkey)
        // AUTH is intentionally after CLOSED. Subscription readiness is the second EOSE.
        try await send(socket, ["CLOSED", initial, "auth-required: fixture"])
        try await send(socket, ["AUTH", "loopback-challenge"])
        let auth = try event(await read(socket, command: "AUTH"))
        #expect(auth.event.kind == 22242)
        #expect(auth.event.tags == [["relay", url.absoluteString], ["challenge", "loopback-challenge"]])
        try await send(socket, ["OK", auth.id, true, ""])
        let (sub, recipient) = try await subscription(socket, author: signer.pubkey)
        try await send(socket, ["EOSE", initial])
        try await send(socket, ["EOSE", sub])
        let (connect, c) = try await request(socket, key: signer, method: "connect")
        #expect(c.params.prefix(3) == [signer.pubkey, "fixture-only", "get_public_key,sign_event:1"])
        try await send(socket, ["OK", connect.id, true, "saved"])
        try await reply(socket, sub: sub, key: signer, to: recipient, id: c.id,
                        result: "auth_url", error: "https://signer.invalid/consent", duplicate: true)
        try await reply(socket, sub: sub, key: signer, to: recipient, id: c.id, result: "ack", duplicate: true)
        let (lookup, p) = try await request(socket, key: signer, method: "get_public_key")
        try await reply(socket, sub: sub, key: signer, to: recipient, id: p.id, result: user.pubkey)
        try await send(socket, ["OK", lookup.id, true, "saved"])
        let (sign, s) = try await request(socket, key: signer, method: "sign_event")
        #expect(try JSONDecoder().decode(UnsignedNostrEvent.self, from: Data(s.params[0].utf8)) == draft)
        let signed = try SignedNostrEvent(draft, key: user)
        try await send(socket, ["OK", sign.id, true, ""])
        try await reply(socket, sub: sub, key: signer, to: recipient, id: s.id,
                        result: String(decoding: try JSONEncoder().encode(signed), as: UTF8.self))
        let (sealRequest, sealParams) = try await request(socket, key: signer, method: "sign_event")
        #expect(try JSONDecoder().decode(UnsignedNostrEvent.self, from: Data(sealParams.params[0].utf8)) == seal)
        try await send(socket, ["OK", sealRequest.id, true, ""])
        try await reply(socket, sub: sub, key: signer, to: recipient, id: sealParams.id,
                        result: String(decoding: try JSONEncoder().encode(SignedNostrEvent(seal, key: user)), as: UTF8.self))
        for (method, value, response) in [("nip44_encrypt", "plaintext", "encrypted"), ("nip44_decrypt", "encrypted", "plaintext")] {
            let (command, params) = try await request(socket, key: signer, method: method)
            #expect(params.params == [signer.pubkey, value])
            try await send(socket, ["OK", command.id, true, ""])
            try await reply(socket, sub: sub, key: signer, to: recipient, id: params.id, result: response)
        }
        let close = try await read(socket, command: "CLOSE")
        #expect(close.last as? String == sub)
        await socket.close()
    }()
    let binding = try await client.pair(bunker: link) { await trace.append($0) }
    #expect(binding.signer == signer.pubkey)
    #expect(binding.user == user.pubkey)
    #expect(await trace.urls.map(\.absoluteString) == ["https://signer.invalid/consent"])
    #expect(try await client.signEvent(draft) { _ in }.pubkey == user.pubkey)
    await #expect(throws: IdentityFailure.denied) { try await client.signEvent(seal) { _ in } }
    #expect(try await client.signRelayChat(seal) { _ in }.pubkey == user.pubkey)
    #expect(try await client.relayChatCipher(encrypt: true, peer: signer.pubkey, text: "plaintext") { _ in } == "encrypted")
    #expect(try await client.relayChatCipher(encrypt: false, peer: signer.pubkey, text: "encrypted") { _ in } == "plaintext")

    await client.close()
    try await script
}

@Test func qrLoopbackIgnoresWrongSecretAndHandlesNegativeOK() async throws {
    let relay = try LoopbackRelay()
    defer { relay.close() }
    let client = try NIP46Client(relays: [await relay.url()]), signer = try NostrKey(), wrong = try NostrKey()
    let invitation = try await client.invitation()
    let token = try #require(URLComponents(url: invitation, resolvingAgainstBaseURL: false))
    let secret = try #require(token.queryItems?.first { $0.name == "secret" }?.value)
    async let script: Void = {
        let socket = try await relay.socket()
        let (sub, recipient) = try await subscription(socket, author: nil)
        #expect(token.host == recipient)
        try await reply(socket, sub: sub, key: wrong, to: recipient, id: "first", result: "not-the-secret")
        try await reply(socket, sub: sub, key: signer, to: recipient, id: "second", result: secret, duplicate: true)
        try await send(socket, ["EOSE", sub])
        _ = try await read(socket, command: "CLOSE")
        let (pinned, _) = try await subscription(socket, author: signer.pubkey)
        try await send(socket, ["EOSE", pinned])
        let (lookup, p) = try await request(socket, key: signer, method: "get_public_key")
        try await send(socket, ["OK", lookup.id, true, ""])
        try await reply(socket, sub: pinned, key: signer, to: recipient, id: p.id, result: signer.pubkey)
        let (sign, _) = try await request(socket, key: signer, method: "sign_event")
        try await send(socket, ["OK", sign.id, false, "blocked: fixture denied publication"])
    }()
    let binding = try await client.pair { _ in }
    #expect(binding.signer == signer.pubkey)
    await #expect(throws: IdentityFailure.relayRejected("blocked: fixture denied publication")) {
        try await client.signEvent(.init(kind: 1, content: "fixture", tags: [])) { _ in }
    }
    await client.close()
    try await script
}
