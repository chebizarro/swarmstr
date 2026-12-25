import CryptoKit
import Foundation
import NostrSDK

struct VectorFile: Decodable {
    struct Vector: Decodable {
        let sec1: String
        let sec2: String
        let plaintext: String
        let payload: String
    }
    struct V2: Decodable {
        struct Valid: Decodable { let encrypt_decrypt: [Vector] }
        struct Invalid: Decodable { let encrypt_msg_lengths: [Int] }
        let valid: Valid
        let invalid: Invalid
    }
    let v2: V2
}

let data = try Data(contentsOf: URL(fileURLWithPath: CommandLine.arguments[1]))
let checksum = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
precondition(checksum == "269ed0f69e4c192512cc779e78c555090cebc7c785b609e338a62afc3ce25040")
let vectors = try JSONDecoder().decode(VectorFile.self, from: data).v2
let published = vectors.valid.encrypt_decrypt

func keys(_ row: VectorFile.Vector) throws -> (SecretKey, PublicKey) {
    (try .parse(secretKey: row.sec1), try Keys.parse(secretKey: row.sec2).publicKey())
}

func run<T>(_ name: String, _ cases: [T], _ check: (T) throws -> Bool) -> Bool {
    var passed = 0
    for (index, row) in cases.enumerated() {
        do {
            if try check(row) { passed += 1 }
            else { print("FAIL \(name)[\(index)]: mismatch") }
        } catch {
            print("FAIL \(name)[\(index)]: \(type(of: error))")
        }
    }
    print("\(name): \(passed)/\(cases.count)")
    return passed == cases.count
}

let decrypted = run("published payload decrypt", published) { row in
    let (secret, peer) = try keys(row)
    return try nip44Decrypt(secretKey: secret, publicKey: peer, payload: row.payload) == row.plaintext
}
let roundTrips = run("random-nonce round trip (not vector parity)", published) { row in
    let (secret, peer) = try keys(row)
    let payload = try nip44Encrypt(secretKey: secret, publicKey: peer, content: row.plaintext, version: .v2)
    return try nip44Decrypt(secretKey: secret, publicKey: peer, payload: payload) == row.plaintext
}
let (secret, peer) = try keys(published[0])
let invalidLengths = run("reject invalid plaintext lengths", vectors.invalid.encrypt_msg_lengths) { length in
    do {
        _ = try nip44Encrypt(secretKey: secret, publicKey: peer, content: String(repeating: "x", count: length), version: .v2)
        return false
    } catch is NostrSdkError {
        return true
    }
}
print("Remaining spec families: NOT_RUN (fixed nonce, conversation/message keys, padding, long messages, invalid keys and payloads)")
exit(decrypted && roundTrips && invalidLengths ? 0 : 1)
