import Testing
import MetiqKit
@testable import MetiqApp

@Test func HistoryOlderPagePreservesCheckpoint() throws {
    func page(_ kind: String, _ cursor: String, _ text: String, before: String? = nil) throws -> ChatHistory {
        var reply: [String: JSONValue] = ["kind": .string(kind), "sessionKey": .string("s"),
            "deltaCursor": .string(cursor), "stateRevision": .object(["inFlightRun": .string(cursor)]),
            "messages": .array([.object(["entry_id": .string(text), "text": .string(text)])])]
        reply["olderCursor"] = before.map(JSONValue.string)
        return try ChatHistory(session: "s", payload: .object(reply), requestedCursor: kind == "delta")
    }
    var state = HistoryProjection()
    try state.apply(page("full", "latest", "two", before: "page"), requested: nil)
    let checkpoint = try #require(state.latest)
    try state.prepend(page("full", "older", "one"), requested: "page")
    #expect(state.latest?.cursor == "latest")
    #expect(state.latest?.stateRevision == checkpoint.stateRevision)
    let delta = try page("delta", "next", "three")
    let wrong = try page("full", "older", "one").reconciling(nil)
    #expect(throws: GatewayFailure.protocolViolation) { try state.apply(delta, requested: wrong) }
    try state.apply(delta, requested: checkpoint)
    #expect(state.display?.messages.compactMap { $0["text"]?.string } == ["one", "two", "three"])
}
