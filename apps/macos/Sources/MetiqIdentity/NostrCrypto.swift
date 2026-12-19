import Foundation
import CryptoKit
import CryptoSwift
import Security
import libsecp256k1

package enum IdentityFailure: LocalizedError, Equatable {
    case invalidLink, invalidKey, invalidPayload, invalidResponse, busy, closed, timeout
    case denied, relayRejected(String), relayClosed(String), unavailable

    package var errorDescription: String? {
        switch self {
        case .invalidLink: "Use a valid signer link or a secure WebSocket relay URL."
        case .invalidKey: "The signer key is invalid."
        case .invalidPayload, .invalidResponse: "The signer returned an invalid response."
        case .busy: "A signer operation is already in progress."
        case .closed: "The signer connection was closed."
        case .timeout: "The signer did not confirm the operation. Check the signer before trying again."
        case .denied: "The signer denied the request. Check permissions in the signer app."
        case .relayRejected: "The relay rejected the signer event."
        case .relayClosed: "The relay closed the signer subscription."
        case .unavailable: "The signer relay is unavailable."
        }
    }
}

package extension Data {
    var nostrHex: String { map { String(format: "%02x", $0) }.joined() }
    init?(nostrHex: String, count: Int) {
        let s = Array(nostrHex.utf8)
        guard s.count == count * 2 else { return nil }
        func nibble(_ c: UInt8) -> UInt8? {
            switch c { case 48...57: c - 48; case 97...102: c - 87; default: nil }
        }
        self.init()
        for i in stride(from: 0, to: s.count, by: 2) {
            guard let a = nibble(s[i]), let b = nibble(s[i + 1]) else { return nil }
            append(a * 16 + b)
        }
    }
}

func secureRandom(_ count: Int) throws -> Data {
    var bytes = Data(count: count)
    let status = bytes.withUnsafeMutableBytes { SecRandomCopyBytes(kSecRandomDefault, count, $0.baseAddress!) }
    guard status == errSecSuccess else { throw IdentityFailure.unavailable }
    return bytes
}

package struct NostrKey: Sendable {
    let secret: Data
    package let pubkey: String

    // Each use gets its own randomized signing context. No mutable global C state.
    private static func context<T>(_ body: (OpaquePointer) throws -> T) throws -> T {
        guard let ctx = secp256k1_context_create(UInt32(SECP256K1_CONTEXT_NONE)) else { throw IdentityFailure.invalidKey }
        defer { secp256k1_context_destroy(ctx) }
        guard secp256k1_context_randomize(ctx, [UInt8](try secureRandom(32))) == 1 else { throw IdentityFailure.unavailable }
        return try body(ctx)
    }

    package init(secret: Data = Data()) throws {
        let seed = try secret.isEmpty ? secureRandom(32) : secret
        guard seed.count == 32 else { throw IdentityFailure.invalidKey }
        self.pubkey = try Self.context { ctx in
            var keypair = secp256k1_keypair(), xonly = secp256k1_xonly_pubkey()
            var serialized = [UInt8](repeating: 0, count: 32)
            guard secp256k1_keypair_create(ctx, &keypair, [UInt8](seed)) == 1,
                  secp256k1_keypair_xonly_pub(ctx, &xonly, nil, &keypair) == 1,
                  secp256k1_xonly_pubkey_serialize(ctx, &serialized, &xonly) == 1 else { throw IdentityFailure.invalidKey }
            return Data(serialized).nostrHex
        }
        self.secret = seed
    }

    package static func valid(_ pubkey: String) -> Bool {
        guard let p = Data(nostrHex: pubkey, count: 32) else { return false }
        return (try? context { ctx in
            var key = secp256k1_xonly_pubkey()
            return secp256k1_xonly_pubkey_parse(ctx, &key, [UInt8](p)) == 1
        }) ?? false
    }

    func sign(_ digest: Data) throws -> String {
        try Self.context { ctx in
            var pair = secp256k1_keypair(), signature = [UInt8](repeating: 0, count: 64)
            guard digest.count == 32,
                  secp256k1_keypair_create(ctx, &pair, [UInt8](secret)) == 1,
                  secp256k1_schnorrsig_sign32(ctx, &signature, [UInt8](digest), &pair, [UInt8](try secureRandom(32))) == 1
            else { throw IdentityFailure.invalidKey }
            return Data(signature).nostrHex
        }
    }

    static func verify(_ signature: String, digest: Data, author: String) -> Bool {
        guard let s = Data(nostrHex: signature, count: 64), let p = Data(nostrHex: author, count: 32) else { return false }
        return (try? context { ctx in
            var key = secp256k1_xonly_pubkey()
            return secp256k1_xonly_pubkey_parse(ctx, &key, [UInt8](p)) == 1 &&
                secp256k1_schnorrsig_verify(ctx, [UInt8](s), [UInt8](digest), digest.count, &key) == 1
        }) ?? false
    }

    package func conversation(with peer: String) throws -> SymmetricKey {
        guard let x = Data(nostrHex: peer, count: 32) else { throw IdentityFailure.invalidKey }
        return try Self.context { ctx in
            var point = secp256k1_pubkey(), shared = [UInt8](repeating: 0, count: 32)
            guard secp256k1_ec_pubkey_parse(ctx, &point, [2] + x, 33) == 1,
                  secp256k1_ecdh(ctx, &shared, &point, [UInt8](secret), { out, x, _, _ in
                      out!.update(from: x!, count: 32)
                      return 1
                  }, nil) == 1 else { throw IdentityFailure.invalidKey }
            // HKDF-Extract, not the default libsecp256k1 point hash.
            return SymmetricKey(data: HMAC<SHA256>.authenticationCode(for: shared, using: SymmetricKey(data: Data("nip44-v2".utf8))))
        }
    }
}

package enum NIP44 {
    // The Go daemon uses the original 16-bit-length NIP-44 profile. This client
    // intentionally caps its signer messages at the same size.
    private static func padded(_ n: Int) -> Int {
        guard n > 32 else { return 32 }
        let next = 1 << (Int.bitWidth - (n - 1).leadingZeroBitCount)
        let chunk = max(32, next / 8)
        return ((n - 1) / chunk + 1) * chunk
    }

    private static func keys(_ key: SymmetricKey, nonce: Data) -> [UInt8] {
        HKDF<SHA256>.expand(pseudoRandomKey: key, info: nonce, outputByteCount: 76).withUnsafeBytes { Array($0) }
    }

    package static func encrypt(_ text: String, key: SymmetricKey, nonce: Data? = nil) throws -> String {
        let n = text.utf8.count
        guard (1...65535).contains(n) else { throw IdentityFailure.invalidPayload }
        let nonce = try nonce ?? secureRandom(32)
        guard nonce.count == 32 else { throw IdentityFailure.invalidPayload }
        let k = keys(key, nonce: nonce)
        let plain = [UInt8(n >> 8), UInt8(n & 255)] + Array(text.utf8) + Array(repeating: 0, count: padded(n) - n)
        let cipher = try ChaCha20(key: Array(k[..<32]), iv: Array(k[32..<44])).encrypt(plain)
        let mac = HMAC<SHA256>.authenticationCode(for: nonce + cipher, using: SymmetricKey(data: k[44...]))
        return (Data([2]) + nonce + cipher + mac).base64EncodedString()
    }

    package static func decrypt(_ text: String, key: SymmetricKey) throws -> Data {
        guard (132...87472).contains(text.utf8.count), let bytes = Data(base64Encoded: text),
              (99...65603).contains(bytes.count), bytes[0] == 2 else { throw IdentityFailure.invalidPayload }
        let nonce = bytes[1..<33], cipher = bytes[33..<(bytes.count - 32)], k = keys(key, nonce: nonce)
        guard HMAC<SHA256>.isValidAuthenticationCode(bytes.suffix(32), authenticating: nonce + cipher,
                                                     using: SymmetricKey(data: k[44...])) else { throw IdentityFailure.invalidPayload }
        let plain = try ChaCha20(key: Array(k[..<32]), iv: Array(k[32..<44])).decrypt(Array(cipher))
        let n = Int(plain[0]) * 256 + Int(plain[1])
        guard n > 0, plain.count == padded(n) + 2 else { throw IdentityFailure.invalidPayload }
        return Data(plain[2..<(n + 2)])
    }
}

package struct UnsignedNostrEvent: Codable, Equatable, Sendable {
    package let kind: UInt16
    package let content: String
    package let tags: [[String]]
    package let created_at: Int64

    package init(kind: UInt16, content: String, tags: [[String]], createdAt: Int64 = nostrNow()) {
        self.kind = kind; self.content = content; self.tags = tags; self.created_at = createdAt
    }

    package func digest(author: String) throws -> Data {
        // NIP-01 commits to the ordered array, not the wire object's key order.
        let data = try JSONSerialization.data(withJSONObject: [0, author, created_at, kind, tags, content], options: [.withoutEscapingSlashes])
        return Data(SHA256.hash(data: data))
    }
}

package struct SignedNostrEvent: Codable, Sendable {
    package let id: String
    package let pubkey: String
    let sig: String
    package let event: UnsignedNostrEvent

    package init(_ event: UnsignedNostrEvent, key: NostrKey) throws {
        self.event = event; pubkey = key.pubkey
        let digest = try event.digest(author: pubkey)
        id = digest.nostrHex; sig = try key.sign(digest)
    }

    package func valid() -> Bool {
        guard let digest = try? event.digest(author: pubkey), id == digest.nostrHex else { return false }
        return NostrKey.verify(sig, digest: digest, author: pubkey)
    }

    enum CodingKeys: String, CodingKey { case id, pubkey, sig }
    package init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id); pubkey = try c.decode(String.self, forKey: .pubkey)
        sig = try c.decode(String.self, forKey: .sig); event = try UnsignedNostrEvent(from: decoder)
    }
    package func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id); try c.encode(pubkey, forKey: .pubkey); try c.encode(sig, forKey: .sig)
        try event.encode(to: encoder)
    }
}

package func nostrNow() -> Int64 { Int64(Date().timeIntervalSince1970) }

package func nostrNPub(_ hex: String) throws -> String {
    guard let bytes = Data(nostrHex: hex, count: 32), NostrKey.valid(hex) else { throw IdentityFailure.invalidKey }
    let hrp = Array("npub".utf8)
    var values: [UInt8] = [], accumulator: UInt16 = 0, bits = 0
    for byte in bytes {
        accumulator = (accumulator << 8) | UInt16(byte); bits += 8
        while bits >= 5 { bits -= 5; values.append(UInt8((accumulator >> bits) & 31)) }
    }
    if bits > 0 { values.append(UInt8((accumulator << (5 - bits)) & 31)) }
    var check: UInt32 = 1
    let g: [UInt32] = [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3]
    for v in hrp.map({ $0 >> 5 }) + [0] + hrp.map({ $0 & 31 }) + values + Array(repeating: 0, count: 6) {
        let top = check >> 25
        check = ((check & 0x1ffffff) << 5) ^ UInt32(v)
        for i in g.indices where (top >> i) & 1 != 0 { check ^= g[i] }
    }
    check ^= 1
    values += (0..<6).reversed().map { UInt8((check >> ($0 * 5)) & 31) }
    let alphabet = Array("qpzry9x8gf2tvdw0s3jn54khce6mua7l".utf8)
    return "npub1" + String(decoding: values.map { alphabet[Int($0)] }, as: UTF8.self)
}
