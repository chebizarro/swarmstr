import Foundation
import MetiqIdentity

package struct ChatSigner: Sendable {
    package let pubkey: String
    package let sign: @Sendable (UnsignedNostrEvent) async throws -> SignedNostrEvent
    package let encrypt: @Sendable (String, String) async throws -> String
    package let decrypt: @Sendable (String, String) async throws -> String

    package init(pubkey: String,
                 sign: @escaping @Sendable (UnsignedNostrEvent) async throws -> SignedNostrEvent,
                 encrypt: @escaping @Sendable (String, String) async throws -> String,
                 decrypt: @escaping @Sendable (String, String) async throws -> String) {
        self.pubkey = pubkey; self.sign = sign; self.encrypt = encrypt; self.decrypt = decrypt
    }
}

package enum ChatFailure: Error { case configuration, invalidEvent, unavailable, notReady }
let chatWindow: Int64 = 72 * 3600

func chatID(_ value: String) -> Bool {
    (1...128).contains(value.utf8.count) && value.utf8.allSatisfy {
        switch $0 { case 45, 46, 48...58, 65...90, 95, 97...122: true; default: false }
    }
}

private struct Rumor: Codable {
    let id: String
    let pubkey: String
    let event: UnsignedNostrEvent
    enum Keys: String, CodingKey { case id, pubkey, sig }

    init(_ event: UnsignedNostrEvent, author: String) throws {
        self.event = event; pubkey = author; id = try event.digest(author: author).nostrHex
    }

    init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: Keys.self)
        guard !c.contains(.sig) else { throw ChatFailure.invalidEvent }
        id = try c.decode(String.self, forKey: .id)
        pubkey = try c.decode(String.self, forKey: .pubkey)
        event = try UnsignedNostrEvent(from: decoder)
    }

    func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: Keys.self)
        try c.encode(id, forKey: .id); try c.encode(pubkey, forKey: .pubkey)
        try event.encode(to: encoder)
    }
}

private struct Input: Encodable {
    let v = 1
    let message_id: String
    let session: String
    let text: String
}

package struct ChatRun: Decodable, Sendable {
    enum State: String, Decodable { case status, delta, final, aborted, error }
    let v: Int
    package let message_id: String
    let session: String
    let run_id: String
    package let seq: Int64
    let state: State
    package let text: String
    package var terminal: Bool { state == .final || state == .aborted || state == .error }
    package var status: String { state.rawValue }
}

// The application object is flat. Tokenize its fields before decoding so JSON
// decoders that collapse duplicate keys or coerce integral floats cannot admit them.
func decodeChatRun(_ data: Data) throws -> ChatRun {
    let chatField = #/^\s*("(?:[^"\\\x00-\x1F]|\\.)*")\s*:\s*("(?:[^"\\\x00-\x1F]|\\.)*"|-?(?:0|[1-9][0-9]*))\s*/#
    guard data.count <= 26 * 1024, let json = String(data: data, encoding: .utf8) else { throw ChatFailure.invalidEvent }
    var rest = json.drop(while: { $0.isWhitespace })
    guard rest.popFirst() == "{" else { throw ChatFailure.invalidEvent }
    var names = Set<String>()
    let decoder = JSONDecoder()
    while let match = rest.prefixMatch(of: chatField) {
        let name = try decoder.decode(String.self, from: Data(match.1.utf8))
        guard names.insert(name).inserted, (name == "v" || name == "seq") != match.2.hasPrefix("\"") else {
            throw ChatFailure.invalidEvent
        }
        rest = rest[match.range.upperBound...]
        if rest.first == "}" { break }
        guard rest.popFirst() == ",", rest.prefixMatch(of: chatField) != nil else { throw ChatFailure.invalidEvent }
    }
    guard rest.popFirst() == "}", rest.allSatisfy(\.isWhitespace),
          names == ["v", "message_id", "session", "run_id", "seq", "state", "text"] else { throw ChatFailure.invalidEvent }
    let run = try decoder.decode(ChatRun.self, from: data)
    guard run.v == 1, chatID(run.message_id), chatID(run.session), chatID(run.run_id),
          (1...9007199254740991).contains(run.seq), run.text.utf8.count <= 4096,
          [.status, .aborted, .error].contains(run.state) ? run.text.isEmpty : true else { throw ChatFailure.invalidEvent }
    return run
}

struct ChatWire: Sendable {
    let signer: ChatSigner
    let daemon: String
    let session: String

    static func current(_ event: UnsignedNostrEvent, now: Int64) -> Bool {
        (now - chatWindow...now + 300).contains(event.created_at)
    }

    func wrap(_ text: String, message: String) async throws -> SignedNostrEvent {
        let now = nostrNow(), tags = [["p", daemon]]
        let payload = try JSONEncoder().encode(Input(message_id: message, session: session, text: text))
        let rumor = try Rumor(.init(kind: 1450, content: String(decoding: payload, as: UTF8.self), tags: tags, createdAt: now), author: signer.pubkey)
        let cipher = try await signer.encrypt(daemon, String(decoding: try JSONEncoder().encode(rumor), as: UTF8.self))
        let unsignedSeal = UnsignedNostrEvent(kind: 13, content: cipher, tags: [], createdAt: now - .random(in: 0...172800))
        let seal = try await signer.sign(unsignedSeal)
        guard seal.pubkey == signer.pubkey, seal.valid(),
              seal.id == (try unsignedSeal.digest(author: signer.pubkey)).nostrHex else { throw ChatFailure.invalidEvent }
        let ephemeral = try NostrKey()
        let outer = try NIP44.encrypt(String(decoding: try JSONEncoder().encode(seal), as: UTF8.self),
                                      key: ephemeral.conversation(with: daemon))
        return try SignedNostrEvent(.init(kind: 1059, content: outer, tags: tags, createdAt: now - .random(in: 0...172800)), key: ephemeral)
    }

    func unwrap(_ outer: SignedNostrEvent, now: Int64) async throws -> (String, ChatRun) {
        let tags = [["p", signer.pubkey]], decoder = JSONDecoder()
        let sealData = Data(try await signer.decrypt(outer.pubkey, outer.event.content).utf8)
        guard sealData.count <= 48 * 1024 else { throw ChatFailure.invalidEvent }
        let seal = try decoder.decode(SignedNostrEvent.self, from: sealData)
        guard seal.pubkey == daemon, seal.event.kind == 13, seal.event.tags.isEmpty,
              Self.current(seal.event, now: now), seal.valid() else { throw ChatFailure.invalidEvent }
        let rumorData = Data(try await signer.decrypt(daemon, seal.event.content).utf8)
        guard rumorData.count <= 48 * 1024 else { throw ChatFailure.invalidEvent }
        let rumor = try decoder.decode(Rumor.self, from: rumorData)
        guard rumor.pubkey == daemon, rumor.event.kind == 1451, rumor.event.tags == tags,
              Self.current(rumor.event, now: now), rumor.id == (try rumor.event.digest(author: daemon)).nostrHex else {
            throw ChatFailure.invalidEvent
        }
        let run = try decodeChatRun(Data(rumor.event.content.utf8))
        guard run.session == session else { throw ChatFailure.invalidEvent }
        return (rumor.id, run)
    }
}
