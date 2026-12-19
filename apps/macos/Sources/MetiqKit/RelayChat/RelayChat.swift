import Foundation
import MetiqIdentity

package enum ChatUpdate: Sendable {
    case ready, live, publication(String, Bool, String), run(ChatRun)
    case closed(String, JSONValue?), disconnected, stopped
}

private struct RelayInfo: Decodable {
    struct Limits: Decodable {
        let auth_required: Bool
        let payment_required: Bool?
        let max_message_length: Int?
    }
    let supported_nips: [Int]
    let limitation: Limits

    static func fetch(_ endpoint: URL) async throws -> Self? {
        guard var parts = URLComponents(url: endpoint, resolvingAgainstBaseURL: false) else { return nil }
        parts.scheme = parts.scheme == "wss" ? "https" : "http"
        guard let url = parts.url else { return nil }
        var request = URLRequest(url: url)
        request.setValue("application/nostr+json", forHTTPHeaderField: "Accept")
        let session = RelaySocket.makeSession()
        defer { session.invalidateAndCancel() }
        let (bytes, response) = try await session.bytes(for: request)
        guard (response as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        var data = Data()
        for try await byte in bytes {
            guard data.count < 65_536 else { return nil }
            data.append(byte)
        }
        let info = try JSONDecoder().decode(Self.self, from: data)
        guard info.supported_nips.contains(42), info.supported_nips.contains(59),
              info.limitation.auth_required, info.limitation.payment_required != true,
              info.limitation.max_message_length.map({ $0 > 0 }) ?? true else { return nil }
        return info
    }
}

private struct Frame: Decodable {
    let type: String
    let ref: String
    var event: SignedNostrEvent?
    var accepted: Bool?
    var reason: String?
    var detail: JSONValue?

    init(from decoder: any Decoder) throws {
        var values = try decoder.unkeyedContainer()
        type = try values.decode(String.self)
        ref = (try? values.decode(String.self)) ?? ""
        switch type {
        case "EVENT": event = try values.decode(SignedNostrEvent.self)
        case "OK":
            accepted = try values.decode(Bool.self)
            reason = try values.decode(String.self)
        case "CLOSED":
            reason = try values.decode(String.self)
            if !values.isAtEnd { detail = try values.decode(JSONValue.self) }
        default: break
        }
    }
}

private enum Stop: Error { case policy }

package actor RelayChat {
    package nonisolated let updates: AsyncStream<ChatUpdate>
    private let output: AsyncStream<ChatUpdate>.Continuation
    private let wire: ChatWire
    private let relays: [URL]
    private var worker: Task<Void, Never>?
    private var socket: RelaySocket?
    private var subscription: String?
    private var generation = UUID()
    private var stopping = false
    private var ready = false
    private var live = false
    private var discovered: (URL, RelayInfo)?
    private var sending = false
    private var turns: [String: Turn] = [:]
    private var pending: [String: String] = [:]
    private var outerSeen = RecentIDs()
    private var rumorSeen = RecentIDs()

    private struct Turn {
        var run: ChatRun?
    }

    private struct RecentIDs {
        private var ids = Set<String>()
        private var ring: [String] = []
        private var cursor = 0
        mutating func insert(_ id: String) -> Bool {
            guard ids.insert(id).inserted else { return false }
            if ring.count == 4096 {
                ids.remove(ring[cursor]); ring[cursor] = id
                cursor = (cursor + 1) % 4096
            } else { ring.append(id) }
            return true
        }
    }

    package init(daemon: String, session: String, relays: [URL], signer: ChatSigner, loopback: Bool = false) throws {
        #if !METIQ_EXPERIMENTAL_RELAY_CHAT
        guard loopback else { throw ChatFailure.configuration }
        #endif
        guard NostrKey.valid(daemon), NostrKey.valid(signer.pubkey), chatID(session),
              (1...4).contains(relays.count), Set(relays).count == relays.count,
              relays.allSatisfy({ url in
                  (try? signerRelayURL(url.absoluteString)) == url &&
                      (loopback ? url.scheme == "ws" : url.scheme == "wss")
              }) else { throw ChatFailure.configuration }
        wire = ChatWire(signer: signer, daemon: daemon, session: session)
        self.relays = relays
        (updates, output) = AsyncStream.makeStream(bufferingPolicy: .bufferingNewest(1024))
    }

    package func start() {
        guard worker == nil, !stopping else { return }
        worker = Task { await run() }
    }

    package func stop() async {
        guard !stopping else { await worker?.value; return }
        stopping = true; ready = false; generation = UUID()
        if let socket, let subscription { try? await socket.send(["CLOSE", subscription]) }
        socket?.close(normal: true)
        worker?.cancel()
        await worker?.value
        output.finish()
    }

    package func send(_ text: String) async throws -> String {
        guard ready, !stopping, !sending, turns.count < 1024, pending.count < 64, let socket else { throw ChatFailure.notReady }
        guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, text.utf8.count <= 4096 else { throw ChatFailure.invalidEvent }
        sending = true
        defer { sending = false }
        let epoch = generation, message = UUID().uuidString
        let outer = try await wire.wrap(text, message: message)
        try Task.checkCancellation()
        guard ready, generation == epoch, !stopping else { throw ChatFailure.notReady }
        let event = try JSONSerialization.jsonObject(with: JSONEncoder().encode(outer))
        turns[message] = Turn()
        pending[outer.id] = message
        do { try await socket.send(["EVENT", event]) }
        catch {
            // Delivery is ambiguous. Retain correlation, but do not resend.
            pending.removeValue(forKey: outer.id)
            output.yield(.publication(message, false, "Delivery unconfirmed"))
            socket.close()
        }
        return message
    }

    private func run() async {
        defer { output.yield(.stopped); output.finish() }
        var failures = 0
        var selected: (URL, RelayInfo)?
        while !Task.isCancelled, !stopping {
            do {
                if let (url, info) = selected ?? discovered {
                    try await connect(url, info: info, discover: false)
                } else {
                    var latest: SignedNostrEvent?
                    for url in relays {
                        try Task.checkCancellation()
                        guard let info = try? await RelayInfo.fetch(url), !stopping else { continue }
                        if relays.count == 1 {
                            try await connect(url, info: info, discover: true)
                            return
                        }
                        if let list = try? await discover(url, info: info), Self.newer(list, than: latest) {
                            latest = list
                        }
                    }
                    guard !stopping else { return }
                    guard let latest else { return }
                    for url in relays where Self.inbox(latest, includes: url) {
                        if let info = try? await RelayInfo.fetch(url) { selected = (url, info); break }
                    }
                    guard let (url, info) = selected else { return }
                    try await connect(url, info: info, discover: false)
                }
            } catch is Stop { await reset(); return }
            catch {
                await reset()
                guard !stopping, !Task.isCancelled else { return }
                failures = live ? 1 : min(failures + 1, 7)
                live = false
                output.yield(.disconnected)
                do { try await Task.sleep(for: .milliseconds(250 * (1 << (failures - 1)))) }
                catch { return }
            }
        }
    }

    private func open(_ url: URL, info: RelayInfo) -> RelaySocket {
        let ws = RelaySocket(url, maxMessage: info.limitation.max_message_length, receiveLimit: 256 * 1024, resourceTimeout: 7 * 86400)
        socket = ws
        return ws
    }

    private func reset() async {
        let ws = socket
        socket = nil; subscription = nil; ready = false; generation = UUID()
        for message in pending.values { output.yield(.publication(message, false, "Delivery unconfirmed")) }
        pending.removeAll()
        await ws?.finish()
    }

    private func next(_ ws: RelaySocket) async throws -> Frame {
        while !stopping {
            try Task.checkCancellation()
            let data = try await ws.receive()
            if data.count <= 256 * 1024, let frame = try? JSONDecoder().decode(Frame.self, from: data) { return frame }
        }
        throw CancellationError()
    }

    private func watchdog(_ ws: RelaySocket) -> Task<Void, Never> {
        Task {
            do { try await Task.sleep(for: .seconds(15)); ws.close() }
            catch { }
        }
    }

    private func authenticate(_ ws: RelaySocket, url: URL, challenge: String? = nil) async throws {
        // The watchdog only bounds waits on the relay. Signing may wait on a
        // NIP-46 remote signer for human approval, so it is not time-bounded.
        var deadline = watchdog(ws)
        defer { deadline.cancel() }
        var challenge = challenge
        while challenge == nil {
            let frame = try await next(ws)
            if frame.type == "AUTH" { challenge = frame.ref }
        }
        deadline.cancel()
        guard let challenge, (1...1024).contains(challenge.utf8.count) else { throw Stop.policy }
        let unsigned = UnsignedNostrEvent(kind: 22242, content: "", tags: [["relay", url.absoluteString], ["challenge", challenge]])
        let signed = try await wire.signer.sign(unsigned)
        guard signed.pubkey == wire.signer.pubkey, signed.valid(),
              signed.id == (try unsigned.digest(author: wire.signer.pubkey)).nostrHex else { throw Stop.policy }
        try await ws.send(["AUTH", JSONSerialization.jsonObject(with: JSONEncoder().encode(signed))])
        deadline = watchdog(ws)
        while true {
            let frame = try await next(ws)
            if frame.type == "OK", frame.ref == signed.id {
                guard frame.accepted == true else {
                    output.yield(.closed(frame.reason ?? "", nil))
                    throw Stop.policy
                }
                return
            }
            if frame.type == "AUTH" { throw Stop.policy }
        }
    }

    private static func newer(_ event: SignedNostrEvent, than old: SignedNostrEvent?) -> Bool {
        guard let old else { return true }
        return event.event.created_at > old.event.created_at || (event.event.created_at == old.event.created_at && event.id < old.id)
    }

    private static func inbox(_ list: SignedNostrEvent, includes url: URL) -> Bool {
        list.event.tags.contains { $0 == ["r", url.absoluteString] || $0 == ["r", url.absoluteString, "read"] }
    }

    private func discover(_ url: URL, info: RelayInfo) async throws -> SignedNostrEvent {
        let ws = open(url, info: info)
        do {
            try await authenticate(ws, url: url)
            let list = try await readList(ws)
            await reset()
            return list
        } catch {
            await reset()
            throw error
        }
    }

    private func readList(_ ws: RelaySocket) async throws -> SignedNostrEvent {
        let id = UUID().uuidString, deadline = watchdog(ws)
        defer { deadline.cancel() }
        subscription = id
        try await ws.send(["REQ", id, ["kinds": [10002], "authors": [wire.daemon], "limit": 1] as [String: Any]])
        var latest: SignedNostrEvent?
        while true {
            let frame = try await next(ws)
            if frame.type == "AUTH" { throw ChatFailure.unavailable }
            guard frame.ref == id else { continue }
            switch frame.type {
            case "EVENT":
                if let event = frame.event, event.pubkey == wire.daemon, event.event.kind == 10002,
                   (0...nostrNow() + 300).contains(event.event.created_at), event.valid(), Self.newer(event, than: latest) {
                    latest = event
                }
            case "EOSE":
                subscription = nil
                try await ws.send(["CLOSE", id])
                guard let latest else { throw Stop.policy }
                return latest
            case "CLOSED": try didClose(frame)
            default: break
            }
        }
    }

    private func connect(_ url: URL, info: RelayInfo, discover: Bool) async throws {
        let ws = open(url, info: info)
        try await authenticate(ws, url: url)
        if discover {
            guard Self.inbox(try await readList(ws), includes: url) else { throw Stop.policy }
            discovered = (url, info)
        }
        let id = UUID().uuidString
        subscription = id
        try await ws.send(["REQ", id, ["kinds": [1059], "#p": [wire.signer.pubkey], "since": nostrNow() - chatWindow, "limit": 256] as [String: Any]])
        ready = true; output.yield(.ready)
        while true {
            let frame = try await next(ws)
            switch frame.type {
            case "AUTH":
                // A new challenge supersedes readiness. Start over on a fresh
                // connection instead of sending against the old authorization.
                throw ChatFailure.unavailable
            case "EOSE" where frame.ref == id:
                if !live { live = true; output.yield(.live) }
            case "EVENT" where frame.ref == id:
                if let event = frame.event { await receive(event) }
            case "OK":
                if let message = pending.removeValue(forKey: frame.ref), let accepted = frame.accepted {
                    output.yield(.publication(message, accepted, frame.reason ?? ""))
                }
            case "CLOSED" where frame.ref == id: try didClose(frame)
            default: break
            }
        }
    }

    private func didClose(_ frame: Frame) throws {
        subscription = nil
        let reason = frame.reason ?? ""
        output.yield(.closed(reason, frame.detail))
        let prefix = reason.split(separator: ":", maxSplits: 1).first
        if prefix == "restricted" || prefix == "blocked" || prefix == "invalid" { throw Stop.policy }
        throw ChatFailure.unavailable
    }

    private func receive(_ outer: SignedNostrEvent) async {
        let now = nostrNow()
        guard outer.event.kind == 1059, outer.event.tags == [["p", wire.signer.pubkey]],
              ChatWire.current(outer.event, now: now), outer.valid(), outerSeen.insert(outer.id),
              let (id, run) = try? await wire.unwrap(outer, now: now), !stopping,
              rumorSeen.insert(id), let turn = turns[run.message_id] else { return }
        if let previous = turn.run {
            guard previous.run_id == run.run_id, !previous.terminal,
                  run.terminal || run.seq > previous.seq else { return }
        }
        turns[run.message_id]?.run = run
        output.yield(.run(run))
    }
}
