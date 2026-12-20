import Foundation
import Testing
@testable import MetiqKit
import MetiqIdentity

@Test func relayChatStrictRunSchema() throws {
    let good = #"{"v":1,"message_id":"m01","session":"session-a","run_id":"r01","seq":3,"state":"final","text":"snow ☃"}"#
    #expect(try decodeChatRun(Data(good.utf8)).text == "snow ☃")
    for bad in [
        good.replacingOccurrences(of: #""v":1"#, with: #""v":2"#),
        good.replacingOccurrences(of: #""v":1"#, with: #""v":1,"\u0076":1"#),
        good.replacingOccurrences(of: #""v":1"#, with: #""v":1,"extra":1"#),
        good.replacingOccurrences(of: #""v":1"#, with: #""v":null"#),
        good.replacingOccurrences(of: #""seq":3"#, with: #""seq":3.0"#),
        good.replacingOccurrences(of: #""seq":3"#, with: #""seq":9007199254740992"#),
        good.replacingOccurrences(of: #""final""#, with: #""status""#),
        good.replacingOccurrences(of: "session-a", with: "session/a"),
        good.dropLast() + ",}",
    ] {
        #expect(throws: ChatFailure.self) { try decodeChatRun(Data(bad.utf8)) }
    }
}

@Test func relayChatOnlyAllowsLoopbackForFixtureTransport() throws {
    let key = try NostrKey()
    let signer = ChatSigner(pubkey: key.pubkey, sign: { _ in throw ChatFailure.invalidEvent },
                            encrypt: { _, _ in throw ChatFailure.invalidEvent },
                            decrypt: { _, _ in throw ChatFailure.invalidEvent })
    for raw in ["ws://example.test", "wss://127.0.0.1", "ws://127.0.0.1/?token=test"] {
        let endpoint = try #require(URL(string: raw))
        #expect(throws: ChatFailure.self) {
            try RelayChat(daemon: key.pubkey, session: "session-a", relays: [endpoint], signer: signer, loopback: true)
        }
    }
    #if !METIQ_EXPERIMENTAL_RELAY_CHAT
    let endpoint = try #require(URL(string: "wss://example.test"))
    #expect(throws: ChatFailure.self) {
        try RelayChat(daemon: key.pubkey, session: "session-a", relays: [endpoint], signer: signer)
    }
    #endif
}
