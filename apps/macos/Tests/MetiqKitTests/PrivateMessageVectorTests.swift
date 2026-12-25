import Foundation
import Testing
@testable import MetiqKit
import MetiqIdentity

private struct PrivateMessageCase: Decodable, Sendable {
    let name: String
    let profile: String
    let reject_at: String
    let ephemeral_secret: String
    let seal_nonce: String
    let wrap_nonce: String
    let rumor_json: String
    let seal_json: String
    let wrap: SignedNostrEvent
}

private struct PrivateMessageVectors: Decodable {
    let schema_version: Int
    let now: Int64
    let sender_secret: String
    let recipient_secret: String
    let cases: [PrivateMessageCase]
}

private struct VectorRumor: Decodable {
    let id: String
    let pubkey: String
    let event: UnsignedNostrEvent

    init(from decoder: any Decoder) throws {
        enum Keys: String, CodingKey { case id, pubkey, sig }
        let fields = try decoder.container(keyedBy: Keys.self)
        try #require(!fields.contains(.sig))
        id = try fields.decode(String.self, forKey: .id)
        pubkey = try fields.decode(String.self, forKey: .pubkey)
        event = try UnsignedNostrEvent(from: decoder)
    }
}

@Test func sharedPrivateMessageVectors() async throws {
    let file = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("docs/protocols/schema/gateway-v4/vectors/private_message.json")
    let decoder = JSONDecoder()
    let vectors = try decoder.decode(PrivateMessageVectors.self, from: Data(contentsOf: file))
    try #require(vectors.schema_version == 1 && !vectors.cases.isEmpty)
    func key(_ secret: String) throws -> NostrKey {
        try NostrKey(secret: #require(Data(nostrHex: secret, count: 32)))
    }
    let sender = try key(vectors.sender_secret), recipient = try key(vectors.recipient_secret)
    let tags = [["p", recipient.pubkey]]
    let signer = ChatSigner(pubkey: recipient.pubkey, sign: { _ in throw ChatFailure.invalidEvent },
                            encrypt: { _, _ in throw ChatFailure.invalidEvent }, decrypt: { peer, cipher in
        String(decoding: try NIP44.decrypt(cipher, key: recipient.conversation(with: peer)), as: UTF8.self)
    })
    let wire = ChatWire(signer: signer, daemon: sender.pubkey, session: "session-a")
    for row in vectors.cases {
        let wrap = row.wrap
        let seal = try decoder.decode(SignedNostrEvent.self, from: Data(row.seal_json.utf8))
        let rumor = try decoder.decode(VectorRumor.self, from: Data(row.rumor_json.utf8))
        let ephemeral = try key(row.ephemeral_secret)
        let label = Comment(rawValue: row.name)
        #expect(wrap.event.kind == 1059 && wrap.event.tags == tags && wrap.pubkey == ephemeral.pubkey, label)
        #expect(wrap.valid() == (row.reject_at != "wrap_signature"), label)
        #expect(seal.event.kind == 13 && seal.pubkey == sender.pubkey, label)
        #expect(seal.event.tags.isEmpty == (row.reject_at != "seal_tags"), label)
        #expect(seal.valid() == (row.reject_at != "seal_signature"), label)
        #expect((seal.pubkey == rumor.pubkey) == (row.reject_at != "rumor_author"), label)
        #expect((rumor.event.tags == tags) == (row.reject_at != "rumor_recipient"), label)
        let kind = try #require(["nip17": UInt16(14), "chat_input": 1450, "chat_run": 1451][row.profile])
        #expect(rumor.event.kind == kind, label)
        #expect(try rumor.event.digest(author: rumor.pubkey).nostrHex == rumor.id, label)
        for (event, author, plaintext, nonce) in [
            (wrap, ephemeral, row.seal_json, row.wrap_nonce), (seal, sender, row.rumor_json, row.seal_nonce),
        ] {
            let nonce = try #require(Data(nostrHex: nonce, count: 32))
            #expect(try NIP44.encrypt(plaintext, key: author.conversation(with: recipient.pubkey), nonce: nonce) == event.event.content, label)
            #expect(try NIP44.decrypt(event.event.content, key: recipient.conversation(with: event.pubkey)) == Data(plaintext.utf8), label)
        }
        if row.profile == "chat_run" && wrap.valid() {
            if row.reject_at.isEmpty {
                let (id, run) = try await wire.unwrap(wrap, now: vectors.now)
                #expect(id == rumor.id && run.text == "hello ☃", label)
            } else {
                await #expect(throws: ChatFailure.self, label) { try await wire.unwrap(wrap, now: vectors.now) }
            }
        }
    }
}
