import Testing
@testable import MetiqApp
import MetiqKit

struct MemoryTests {
    @MainActor @Test func MemoryForgetRequiresConfirmation() async throws {
        let target = MemoryData.ForgetTarget(id: "version-1", name: "Project Notes", revision: "rev", agent: "main")
        #expect(target.label == "Project Notes (version-1)")
        var sent: [[String: JSONValue]] = []
        func send(_ params: [String: JSONValue]) async throws -> JSONValue {
            sent.append(params)
            return .object(["id": .string("version-1"), "lineageForgotten": .bool(true)])
        }
        let cancelled = try await target.forget(confirmed: false, current: true, send: send)
        let stale = try await target.forget(confirmed: true, current: false, send: send)
        #expect(cancelled == nil && stale == nil && sent.isEmpty)
        let confirmed = try await target.forget(confirmed: true, current: true, send: send)
        #expect(confirmed?["lineageForgotten"]?.bool == true)
        #expect(sent == [["id": .string("version-1"), "expectedRevision": .string("rev"), "agentId": .string("main")]])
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
