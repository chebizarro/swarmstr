import Foundation
import NostrCore
import NostrSDK

// An actual Rust relay listener on loopback with an in-memory database. Use
// fresh test keys; no configured relay, account, or OS key store is involved.
let server = try LocalRelayBuilder().addr(ipAddr: "127.0.0.1")
    .nip42(opts: LocalRelayBuilderNip42(mode: .both)).build()
try await server.run()
defer { server.shutdown() }
let address = await server.url().description
let url = RelayURL(address)!
let relay = RelayConnection(url: url, config: RelayConnectionConfig(reconnect: nil))
let messages = await relay.messages()
let signer = EventSigner(keyPair: KeyPair())
let note = signer.sign(.textNote("isolated W5.7 probe"))
let subscription = SubscriptionID.random()
let filter = NostrCore.Filter(ids: [note.id], authors: [note.publicKey], kinds: [.textNote], limit: 1)

let gate = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
defer { gate.continuation.finish() }
await relay.setAuthenticationResponder { relayURL, challenge in
    // Wait for both rejections before signing, so the test cannot pass by
    // authenticating before the first publish or REQ reaches the relay.
    for await _ in gate.stream {
        return signer.sign(.clientAuthentication(relayURL: relayURL, challenge: challenge))
    }
    return nil
}

do {
    try await relay.connect()
    async let published: Void = relay.publish(note)
    try await relay.subscribe(id: subscription, filters: [filter])

    var incoming = messages.makeAsyncIterator()
    var challenge: String?
    var refusedPublish = false
    var refusedSubscription = false
    while challenge == nil || !refusedPublish || !refusedSubscription {
        guard let frame = await incoming.next() else { throw ProbeError.streamTerminated }
        switch frame {
        case let .ok(id, accepted, message) where id == note.id:
            guard !accepted, message.hasPrefix("auth-required:") else { throw ProbeError.unexpectedOK }
            refusedPublish = true
            print("OK false: auth-required")
        case let .closed(id, message) where id == subscription:
            guard message.hasPrefix("auth-required:") else { throw ProbeError.unexpectedClosed }
            refusedSubscription = true
            print("CLOSED: auth-required")
        case let .auth(value):
            guard !value.isEmpty else { throw ProbeError.emptyChallenge }
            challenge = value
            print("AUTH: challenge received")
        default: break
        }
    }

    gate.continuation.yield(())
    gate.continuation.finish()
    try await published

    var authAccepted = false
    var publishAccepted = false
    var eventReceived = false
    var eoseReceived = false
    while !authAccepted || !publishAccepted || !eoseReceived || !eventReceived {
        guard let frame = await incoming.next() else { throw ProbeError.streamTerminated }
        switch frame {
        // AUTH is the only other operation in this probe that generates OK.
        case let .ok(id, accepted, _) where id != note.id:
            guard accepted else { throw ProbeError.unexpectedOK }
            authAccepted = true
            print("AUTH OK true")
        case let .ok(id, accepted, _) where id == note.id:
            guard accepted else { throw ProbeError.unexpectedOK }
            publishAccepted = true
            print("Republish OK true")
        case let .event(id, event) where id == subscription:
            try event.verify()
            guard event.id == note.id else { throw ProbeError.unexpectedEvent }
            eventReceived = true
            print("EVENT: verified")
        case let .endOfStoredEvents(id) where id == subscription:
            eoseReceived = true
            print("EOSE: backfill complete")
        case let .closed(id, _) where id == subscription:
            throw ProbeError.unexpectedClosed
        default: break
        }
    }
    await relay.unsubscribe(id: subscription)
    guard await relay.activeSubscriptions().isEmpty else { throw ProbeError.subscriptionLeak }
    await relay.disconnect()
    print("PASS real relay: automatic publish and REQ recovery; not a signer run")
} catch {
    print("FAIL real relay: \(error); state: \(await relay.state)")
    await relay.disconnect()
    exit(1)
}

enum ProbeError: Error {
    case streamTerminated, unexpectedOK, unexpectedClosed, emptyChallenge, unexpectedEvent, subscriptionLeak
}
