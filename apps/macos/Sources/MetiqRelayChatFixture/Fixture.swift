import Foundation
import MetiqIdentity
import MetiqKit

// Only this standalone test driver contains the fixed Linux fixture identity.
@main struct Fixture {
    enum Failure: Error { case trace }

    static func main() async throws {
        let args = CommandLine.arguments
        guard args.count == 4, let relay = URL(string: args[2]),
              let secret = Data(nostrHex: String(repeating: "0", count: 63) + "1", count: 32) else { throw Failure.trace }
        let key = try NostrKey(secret: secret)
        let signer = ChatSigner(pubkey: key.pubkey, sign: { try SignedNostrEvent($0, key: key) },
                                encrypt: { try NIP44.encrypt($1, key: key.conversation(with: $0)) },
                                decrypt: {
                                    let data = try NIP44.decrypt($1, key: key.conversation(with: $0))
                                    guard let text = String(data: data, encoding: .utf8) else { throw Failure.trace }
                                    return text
                                })
        let mode = args[1]
        let chat = try RelayChat(daemon: args[3], session: "session-a", relays: [relay], signer: signer, loopback: true)
        await chat.start()
        var message: String?, live = false, rejected = false, accepted = false, closed = false, extended = false, denied = false
        var snapshots: [String] = []
        for await update in chat.updates {
            switch update {
            case .ready where mode == "exchange" || mode == "cleanup":
                guard message == nil else { throw Failure.trace }
                message = try await chat.send(#"hello "Go" ☃"#)
            case .live:
                live = true
                if mode == "cleanup" { await chat.stop() }
            case .publication(let id, let ok, let reason):
                guard id == message else { throw Failure.trace }
                rejected = !ok && reason == "rate-limited: fixture rejects the ACK"
                accepted = ok && reason == "stored: relay only"
            case .run(let run):
                guard run.message_id == message else { throw Failure.trace }
                snapshots.append("\(run.seq):\(run.status):\(run.text)")
            case .closed(let reason, let detail):
                closed = reason == "restricted: policy fixture: preserve suffix"
                if reason == "rate-limited: reconnect fixture", detail?.string == "extended parameter" { extended = true }
                if reason == "restricted: second socket denied" { denied = true }
            default: break
            }
        }
        switch mode {
        case "exchange":
            guard live, rejected, closed, snapshots == ["1:status:", "4:delta:draft", "3:final:hello back"] else { throw Failure.trace }
        case "cleanup":
            guard live, accepted else { throw Failure.trace }
        case "reconnect":
            guard extended, denied, !live, message == nil else { throw Failure.trace }
        case "ineligible":
            guard message == nil, !live else { throw Failure.trace }
        default: throw Failure.trace
        }
    }
}
