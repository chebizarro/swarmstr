import Testing
@testable import MetiqApp
import MetiqKit

struct MemoryTests {
    @MainActor @Test func MemoryForgetRequiresConfirmation() async throws {
        let target = try #require(MemoryData.Session(.object([
            "agentId": .string("main"), "sessionId": .string("session-1"),
            "key": .string("agent:main:dm"), "displayName": .string("Project Notes")
        ])))
        #expect(target.label == "Project Notes (agent:main:dm, session-1)")
        var sent: [[String: JSONValue]] = []
        func send(_ params: [String: JSONValue]) async throws -> JSONValue {
            sent.append(params)
            return .object(["status": .string("complete")])
        }
        let cancelled = try await target.forget(confirmed: false, current: true, send: send)
        let stale = try await target.forget(confirmed: true, current: false, send: send)
        #expect(cancelled == nil && stale == nil && sent.isEmpty)
        let confirmed = try await target.forget(confirmed: true, current: true, send: send)
        #expect(confirmed?["status"]?.string == "complete")
        #expect(sent == [["agentId": .string("main"), "sessionKey": .string("agent:main:dm"), "sessionId": .string("session-1")]])
    }

    @Test func summaryAndSearchUseCurrentReferences() throws {
        let reference: JSONValue = .object(["id": .string("head"), "providerId": .string("metiq"), "revision": .string("revision")])
        let browse = try #require(MemoryData.Record(.object([
            "id": .string("head"), "reference": reference, "summary": .string("brief"),
            "scope": .string("agent"), "type": .string("fact"), "tags": .array([.string("work")])
        ]), search: false))
        #expect(browse.reference == reference)
        #expect(browse.summary == "brief" && browse.metadata == "agent · fact · work")
        let search = try #require(MemoryData.Record(.object(["memory_id": .string("head"), "text": .string("hit")]), search: true))
        #expect(search.reference == .object(["id": .string("head"), "providerId": .string("metiq")]))
    }
}
