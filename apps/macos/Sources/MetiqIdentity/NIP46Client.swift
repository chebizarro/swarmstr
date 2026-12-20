import Foundation
import CryptoKit

package struct BunkerLink: Sendable {
    package let signer: String
    package let relays: [URL]
    let secret: String

    package init(_ raw: String) throws {
        guard raw.utf8.count <= 8192, let u = URLComponents(string: raw.trimmingCharacters(in: .whitespacesAndNewlines)),
              u.scheme == "bunker", let signer = u.host, NostrKey.valid(signer),
              u.user == nil, u.password == nil, u.port == nil, u.path.isEmpty, u.fragment == nil else {
            throw IdentityFailure.invalidLink
        }
        let items = u.queryItems ?? []
        let secrets = items.filter { $0.name == "secret" }
        guard secrets.count <= 1 else { throw IdentityFailure.invalidLink }
        self.signer = signer
        relays = try validatedRelays(items.filter { $0.name == "relay" }.map { try signerRelayURL($0.value ?? "") })
        secret = secrets.first?.value ?? ""
    }
}

package struct SignerBinding: Codable, Sendable {
    fileprivate let clientSecret: Data
    package let signer: String
    package let user: String
    package let relays: [URL]
}

struct SignerRequest: Codable { let id: String; let method: String; let params: [String] }
struct SignerResponse: Codable { let id: String; let result: String?; let error: String? }

package actor NIP46Client {
    package static let permissions = ["get_public_key", "sign_event:1"]
    private let requestedPermissions: [String]
    private let key: NostrKey
    private let relays: [URL]
    private let since = nostrNow() - 15
    private var signer: String?
    private var identity: String?
    private var inviteSecret: String?
    private var socket: RelaySocket?
    private var subscription: String?
    private var ready = false
    private var relayOffset = 0
    private var authenticated = false
    private var retriedSubscription = false
    private var failures = 0
    private var retryAfter: ContinuousClock.Instant?
    private var usedChallenges: Set<String> = []
    private var buffered: [RelayFrame] = []
    private var seen: Set<String> = []
    private var busy = false
    private var stopped = false

    package init(bunker: BunkerLink, relayChat: Bool = false) throws {
        requestedPermissions = Self.permissionsForPairing(relayChat: relayChat)
        key = try NostrKey()
        relays = bunker.relays
        signer = bunker.signer
    }

    package init(relays: [URL], relayChat: Bool = false) throws {
        requestedPermissions = Self.permissionsForPairing(relayChat: relayChat)
        key = try NostrKey()
        self.relays = try validatedRelays(relays)
        inviteSecret = try secureRandom(16).nostrHex
    }

    package init(binding: SignerBinding) throws {
        requestedPermissions = Self.permissions
        key = try NostrKey(secret: binding.clientSecret)
        relays = try validatedRelays(binding.relays)
        guard NostrKey.valid(binding.signer), NostrKey.valid(binding.user) else { throw IdentityFailure.invalidKey }
        signer = binding.signer
        // Do not admit signing until the stored user key has been re-confirmed.
    }

    private static func permissionsForPairing(relayChat: Bool) -> [String] {
        permissions + (relayChat ? ["sign_event:13", "sign_event:22242", "nip44_encrypt", "nip44_decrypt"] : [])
    }

    package func invitation() throws -> URL {
        guard let inviteSecret, !stopped else { throw IdentityFailure.closed }
        var uri = URLComponents()
        uri.scheme = "nostrconnect"; uri.host = key.pubkey
        uri.queryItems = relays.map { URLQueryItem(name: "relay", value: $0.absoluteString) } + [
            URLQueryItem(name: "secret", value: inviteSecret), URLQueryItem(name: "name", value: "Metiq"),
            URLQueryItem(name: "perms", value: requestedPermissions.joined(separator: ",")),
        ]
        guard let url = uri.url else { throw IdentityFailure.invalidLink }
        // NIP-46 decoders commonly treat literal '+' as a space.
        guard let encoded = URL(string: url.absoluteString.replacingOccurrences(of: "+", with: "%2B")) else { throw IdentityFailure.invalidLink }
        return encoded
    }

    package func pair(bunker: BunkerLink? = nil, auth: @escaping @Sendable (URL) async -> Void) async throws -> SignerBinding {
        try await operation { client in
            if let bunker {
                guard await client.signer == bunker.signer, client.relays == bunker.relays else {
                    throw IdentityFailure.invalidLink
                }
                let reply = try await client.request("connect", [bunker.signer, bunker.secret,
                    client.requestedPermissions.joined(separator: ","), #"{"name":"Metiq"}"#], auth: auth)
                guard reply == "ack" || (!bunker.secret.isEmpty && reply == bunker.secret) else { throw IdentityFailure.invalidResponse }
            } else { try await client.acceptInvitation() }
            return try await client.identify(expected: nil, auth: auth)
        }
    }

    package func resume(expected: String, auth: @escaping @Sendable (URL) async -> Void) async throws -> SignerBinding {
        try await operation { client in try await client.identify(expected: expected, auth: auth) }
    }

    package func signEvent(_ event: UnsignedNostrEvent, auth: @escaping @Sendable (URL) async -> Void) async throws -> SignedNostrEvent {
        guard Self.permissions.contains("sign_event:\(event.kind)") else { throw IdentityFailure.denied }
        return try await sign(event, auth: auth)
    }

    package func signRelayChat(_ event: UnsignedNostrEvent, auth: @escaping @Sendable (URL) async -> Void) async throws -> SignedNostrEvent {
        guard (event.kind == 13 && event.tags.isEmpty) || (event.kind == 22242 && event.content.isEmpty && event.tags.map({ $0.first }) == ["relay", "challenge"] && event.tags.allSatisfy({ $0.count == 2 })) else { throw IdentityFailure.denied }
        return try await sign(event, auth: auth)
    }

    package func relayChatCipher(encrypt: Bool, peer: String, text: String, auth: @escaping @Sendable (URL) async -> Void) async throws -> String {
        guard NostrKey.valid(peer), text.utf8.count <= 48 * 1024 else { throw IdentityFailure.invalidPayload }
        return try await operation { client in
            guard await client.identity != nil else { throw IdentityFailure.denied }
            return try await client.request(encrypt ? "nip44_encrypt" : "nip44_decrypt", [peer, text], auth: auth)
        }
    }

    private func sign(_ event: UnsignedNostrEvent, auth: @escaping @Sendable (URL) async -> Void) async throws -> SignedNostrEvent {
        try await operation { client in
            guard let identity = await client.identity else { throw IdentityFailure.denied }
            let json = String(decoding: try JSONEncoder().encode(event), as: UTF8.self)
            let result = try await client.request("sign_event", [json], auth: auth)
            let signed = try JSONDecoder().decode(SignedNostrEvent.self, from: Data(result.utf8))
            // String equality in Swift permits canonically equivalent Unicode.
            // Compare the event commitment to the exact bytes we asked to sign.
            guard signed.pubkey == identity, signed.id == (try event.digest(author: identity)).nostrHex,
                  signed.valid() else { throw IdentityFailure.invalidResponse }
            return signed
        }
    }

    package func close() async {
        stopped = true
        inviteSecret = nil
        if !busy, let socket, let subscription { try? await socket.send(["CLOSE", subscription]) }
        reset()
    }

    private enum Outcome<T: Sendable>: Sendable { case value(T), expired }

    private func operation<T: Sendable>(_ run: @escaping @Sendable (NIP46Client) async throws -> T) async throws -> T {
        guard !stopped else { throw IdentityFailure.closed }
        guard !busy else { throw IdentityFailure.busy }
        busy = true
        defer { busy = false }
        do {
            return try await withTaskCancellationHandler {
                try await withThrowingTaskGroup(of: Outcome<T>.self) { group in
                    group.addTask { try await .value(run(self)) }
                    group.addTask {
                        // Failure watchdog only; it never completes a successful operation.
                        try await Task.sleep(for: .seconds(120))
                        return .expired
                    }
                    defer { group.cancelAll() }
                    switch try await group.next()! {
                    case .value(let value):
                        failures = 0; retryAfter = nil
                        return value
                    case .expired:
                        reset()
                        throw IdentityFailure.timeout
                    }
                }
            } onCancel: { Task { await self.close() } }
        } catch {
            reset()
            if !stopped, error is URLError || (error as? IdentityFailure) == .timeout {
                relayOffset = (relayOffset + 1) % relays.count
                failures = min(failures + 1, 6)
                retryAfter = ContinuousClock.now.advanced(by: .milliseconds(250 * (1 << (failures - 1))))
            }
            if error is URLError { throw IdentityFailure.unavailable }
            throw error
        }
    }

    private func reset() {
        socket?.close(); socket = nil; subscription = nil; ready = false
        usedChallenges.removeAll(); authenticated = false; retriedSubscription = false; buffered.removeAll()
    }

    private func identify(expected: String?, auth: @escaping @Sendable (URL) async -> Void) async throws -> SignerBinding {
        guard let signer else { throw IdentityFailure.invalidResponse }
        let user = try await request("get_public_key", [], auth: auth)
        guard NostrKey.valid(user), expected.map({ $0 == user }) ?? true else { throw IdentityFailure.invalidResponse }
        identity = user
        return SignerBinding(clientSecret: key.secret, signer: signer, user: user, relays: relays)
    }

    private func acceptInvitation() async throws {
        guard let inviteSecret, signer == nil else { throw IdentityFailure.invalidResponse }
        // The first response can be in backfill: preserve it through EOSE.
        try await admit()
        while true {
            switch try await next() {
            case .auth(let challenge): try await authenticate(challenge)
            case .closed(let sub, let reason) where sub == subscription: try await recoverClosed(reason)
            case .event(let sub, let event) where sub == subscription:
                guard let reply = response(event), reply.error == nil || reply.error == "", reply.result == inviteSecret else { continue }
                signer = event.pubkey
                self.inviteSecret = nil
                if let socket, let subscription { try await socket.send(["CLOSE", subscription]) }
                try await subscribe() // Now require the authenticated author's key in the filter.
                try await awaitEOSE()
                return
            default: continue
            }
        }
    }

    private func admit() async throws {
        if ready { return }
        if let retryAfter { try await ContinuousClock().sleep(until: retryAfter) }
        var failure: any Error = IdentityFailure.unavailable
        // Fail over only before publishing a request. Never replay a mutation whose outcome is unknown.
        for attempt in relays.indices {
            try Task.checkCancellation()
            guard !stopped else { throw IdentityFailure.closed }
            if attempt > 0 { try await Task.sleep(for: .milliseconds(250 * (1 << (attempt - 1)))) }
            let endpoint = relays[(relayOffset + attempt) % relays.count]
            do {
                // NIP-11 can be absent. Do not assume optional support from a missing document;
                // NIP-42 is driven by actual AUTH challenges, including unadvertised challenges.
                let maxMessage = try await RelaySocket.messageLimit(endpoint)
                try Task.checkCancellation()
                guard !stopped else { throw IdentityFailure.closed }
                socket = RelaySocket(endpoint, maxMessage: maxMessage)
                try await subscribe()
                try await awaitEOSE()
                relayOffset = (relayOffset + attempt) % relays.count
                return
            } catch { failure = error; reset() }
        }
        throw failure
    }

    private func subscribe() async throws {
        guard let socket else { throw IdentityFailure.closed }
        let id = UUID().uuidString
        subscription = id; ready = false
        var filter: [String: Any] = ["kinds": [24133], "#p": [key.pubkey], "since": since, "limit": 64]
        if let signer { filter["authors"] = [signer] }
        try await socket.send(["REQ", id, filter])
    }

    private func awaitEOSE() async throws {
        var backfill: [RelayFrame] = []
        while true {
            let frame = try await next()
            switch frame {
            case .event(let sub, _) where sub == subscription:
                guard backfill.count < 64 else { throw IdentityFailure.invalidResponse }
                backfill.append(frame)
            case .ok:
                if backfill.count < 64 { backfill.append(frame) }
            case .eose(let sub) where sub == subscription:
                buffered.insert(contentsOf: backfill, at: 0); ready = true; return
            case .auth(let challenge): try await authenticate(challenge)
            case .closed(let sub, let reason) where sub == subscription: try await recoverClosed(reason)
            default: continue
            }
        }
    }

    private func recoverClosed(_ reason: String) async throws {
        guard reason.hasPrefix("auth-required:"), !retriedSubscription else { throw IdentityFailure.relayClosed(reason) }
        if !authenticated {
            // CLOSED can precede AUTH. Wait on the relay's challenge, never guess one.
            try await awaitChallenge()
        }
        // Only once per socket; a relay still closing us after authenticated REQ is terminal.
        retriedSubscription = true
        try await subscribe()
    }

    private func awaitChallenge() async throws {
        while true {
            let frame = try await readWire()
            if case .auth(let challenge) = frame { try await authenticate(challenge); return }
            guard buffered.count < 128 else { throw IdentityFailure.invalidResponse }
            buffered.append(frame)
        }
    }

    private func authenticate(_ challenge: String) async throws {
        guard !challenge.isEmpty, challenge.utf8.count <= 4096, let socket else { throw IdentityFailure.invalidResponse }
        if usedChallenges.contains(challenge) { return }
        guard usedChallenges.count < 4 else { throw IdentityFailure.denied }
        usedChallenges.insert(challenge)
        let event = try SignedNostrEvent(.init(kind: 22242, content: "", tags: [["relay", socket.url.absoluteString], ["challenge", challenge]]), key: key)
        try await socket.send(["AUTH", jsonObject(event)])
        while true {
            let frame = try await readWire()
            if case .ok(let id, let accepted, let reason) = frame, id == event.id {
                guard accepted else { throw IdentityFailure.relayRejected(reason) }
                authenticated = true
                return
            }
            if buffered.count < 128 { buffered.append(frame) }
            else { throw IdentityFailure.invalidResponse }
        }
    }

    private func request(_ method: String, _ params: [String], auth: @escaping @Sendable (URL) async -> Void) async throws -> String {
        try await admit()
        guard let signer, let socket else { throw IdentityFailure.closed }
        let id = UUID().uuidString
        let request = SignerRequest(id: id, method: method, params: params)
        let envelope = try NIP44.encrypt(String(decoding: JSONEncoder().encode(request), as: UTF8.self), key: key.conversation(with: signer))
        let event = try SignedNostrEvent(.init(kind: 24133, content: envelope, tags: [["p", signer]]), key: key)
        try await socket.send(["EVENT", jsonObject(event)])
        var accepted = false, retriedAuthRejection = false
        var result: SignerResponse?
        var challenges = Set<URL>()
        while true {
            switch try await next() {
            case .auth(let challenge): try await authenticate(challenge)
            case .closed(let sub, let reason) where sub == subscription:
                try await recoverClosed(reason)
                try await awaitEOSE()
            case .ok(let okID, let success, let reason) where okID == event.id:
                if success { accepted = true }
                else if reason.hasPrefix("auth-required:"), !accepted, !retriedAuthRejection {
                    if !authenticated { try await awaitChallenge() }
                    retriedAuthRejection = true
                    // The relay explicitly rejected the first publication.
                    try await socket.send(["EVENT", jsonObject(event)])
                } else { throw IdentityFailure.relayRejected(reason) }
            case .event(let sub, let event) where sub == subscription:
                guard let reply = response(event), reply.id == id else { continue }
                if reply.result == "auth_url" {
                    guard let string = reply.error, let url = URL(string: string), url.scheme == "https",
                          let host = url.host, !host.isEmpty, url.user == nil, url.password == nil,
                          challenges.count < 4 else { throw IdentityFailure.invalidResponse }
                    if challenges.insert(url).inserted { await auth(url) }
                } else if result == nil { result = reply }
            default: continue
            }
            if accepted, let result {
                if let error = result.error, !error.isEmpty { throw IdentityFailure.denied }
                guard let value = result.result, !value.isEmpty else { throw IdentityFailure.invalidResponse }
                return value
            }
        }
    }

    private func response(_ envelope: SignedNostrEvent) -> SignerResponse? {
        guard envelope.event.kind == 24133, envelope.event.created_at >= since, envelope.event.created_at <= nostrNow() + 120,
              envelope.event.tags.filter({ $0.first == "p" }) == [["p", key.pubkey]],
              signer.map({ $0 == envelope.pubkey }) ?? true, !seen.contains(envelope.id), envelope.valid(),
              let conversation = try? key.conversation(with: envelope.pubkey),
              let payload = try? NIP44.decrypt(envelope.event.content, key: conversation),
              let reply = try? JSONDecoder().decode(SignerResponse.self, from: payload), !reply.id.isEmpty else { return nil }
        // Request IDs and the single-use QR secret remain authoritative if the bounded cache rolls over.
        if seen.count >= 4096 { seen.removeAll(keepingCapacity: true) }
        seen.insert(envelope.id)
        return reply
    }

    private func readWire() async throws -> RelayFrame {
        guard !stopped, let socket else { throw IdentityFailure.closed }
        let bytes = try await socket.receive()
        try Task.checkCancellation()
        return (try? JSONDecoder().decode(RelayFrame.self, from: bytes)) ?? .ignored
    }

    private func next() async throws -> RelayFrame {
        if !buffered.isEmpty { return buffered.removeFirst() }
        return try await readWire()
    }
}

func jsonObject<T: Encodable>(_ value: T) throws -> Any {
    try JSONSerialization.jsonObject(with: JSONEncoder().encode(value))
}
