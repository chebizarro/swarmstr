import CryptoKit
import Foundation

/// Address derivation only; this does not validate routing or authorize a peer.
public enum FIPSPeerAddress {
    public static func ipv6Bytes(npub: String) throws -> Data {
        let key = try publicKeyBytes(npub: npub)
        return Data([0xfd] + Array(SHA256.hash(data: key).prefix(15)))
    }

    package static func publicKeyBytes(npub: String) throws -> Data {
        // NIP-19 npub: a fixed HRP, 52 words for 32 bytes, and six checksum words.
        let normalized = asciiLower(npub)
        let bytes = Array(normalized.utf8)
        guard bytes.count == 63, bytes.starts(with: "npub1".utf8),
              normalized == npub || normalized.uppercased() == npub else { throw GatewayFailure.invalidRequest }
        let alphabet = Array("qpzry9x8gf2tvdw0s3jn54khce6mua7l".utf8)
        let words = bytes.dropFirst(5).compactMap { alphabet.firstIndex(of: $0).map(UInt32.init) }
        guard words.count == 58 else { throw GatewayFailure.invalidRequest }
        let hrp = bytes.prefix(4).map(UInt32.init)
        let polynomial: [UInt32] = [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3]
        var check: UInt32 = 1
        for word in hrp.map({ $0 >> 5 }) + [0] + hrp.map({ $0 & 31 }) + words {
            let high = check >> 25
            check = ((check & 0x1ff_ffff) << 5) ^ word
            for (i, coefficient) in polynomial.enumerated() where high & (1 << i) != 0 { check ^= coefficient }
        }
        guard check == 1 else { throw GatewayFailure.invalidRequest }
        var result = Data()
        var accumulator: UInt32 = 0
        var bits = 0
        for word in words.dropLast(6) {
            accumulator = (accumulator << 5) | word
            bits += 5
            if bits >= 8 {
                bits -= 8
                result.append(UInt8(truncatingIfNeeded: accumulator >> bits))
            }
        }
        guard result.count == 32, bits == 4, accumulator & 15 == 0 else { throw GatewayFailure.invalidRequest }
        return result
    }
}
