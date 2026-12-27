import Testing
@testable import MetiqApp
import MetiqKit

struct MemoryGraphTests {
    private func ref(_ id: String) -> [String: JSONValue] { ["kind": .string("lineage"), "id": .string(id)] }

    private func node(_ id: String) -> JSONValue {
        .object(ref(id).merging(["record": .object([
            "id": .string("version-" + id), "lineageId": .string(id),
            "reference": .object(["id": .string("version-" + id)])
        ])]) { _, new in new })
    }

    private func edge(_ target: String, revision: String = "r1") -> JSONValue {
        .object(["id": .string("link"), "revision": .string(revision), "type": .string("related_to"),
                 "source": .object(ref("a")), "target": .object(ref(target))])
    }

    private func page(_ nodes: [JSONValue], _ edges: [JSONValue], next: String? = nil) -> JSONValue {
        var page: [String: JSONValue] = ["nodes": .array(nodes), "edges": .array(edges), "truncated": .bool(false)]
        page["nextCursor"] = next.map(JSONValue.string)
        return .object(page)
    }

    @Test func MemoryGraphHidesEdgeToInvisibleRecord() throws {
        var graph = MemoryGraphData()
        try graph.append(page([node("a"), .object(ref("hidden"))], [edge("hidden")]))
        #expect(graph.nodes.map(\.id.id) == ["a"])
        #expect(graph.visibleEdges.isEmpty)
    }

    @Test func MemoryGraphPagesLargeNeighbourhood() throws {
        var graph = MemoryGraphData()
        try graph.append(page([node("a")] + (1...29).map { node(String($0)) }, [], next: "snapshot"))
        #expect(graph.cursor == "snapshot")
        try graph.append(page([.object(ref("a")), node("b")], [edge("b")]))
        #expect(graph.nodes.count == 31)
        #expect(graph.visibleEdges.count == 1)
        #expect(graph.cursor == nil)
    }

    @MainActor @Test func MemoryLinkRequiresAdmin() async {
        for method: DesktopContract.Method in [.method_memory_link_put, .method_memory_link_remove] {
            await #expect(throws: GatewayFailure.permissionDenied) {
                try await MemoryGraphData.write(method, [:], allowed: false) { _, _ in
                    Issue.record("Read-only grant sent a link mutation")
                    return .null
                }
            }
        }
    }

    @MainActor @Test func MemoryLinkEditSupersedesNotRewrites() async throws {
        var old = MemoryGraphData()
        try old.append(page([node("a"), node("b")], [edge("b")]))
        let first = try #require(old.visibleEdges.first)
        var request = first.mutation; request["confidence"] = .floating(0.5)
        let reply = try await MemoryGraphData.write(.method_memory_link_put, request, allowed: true) { method, fields in
            #expect(method == .method_memory_link_put)
            #expect(fields == ["id": .string("link"), "expectedRevision": .string("r1"), "confidence": .floating(0.5)])
            return .object(["edge": edge("b", revision: "r2")])
        }
        let stored = try #require(reply["edge"])
        var refreshed = MemoryGraphData()
        try refreshed.append(page([node("a"), node("b")], [stored]))
        #expect(refreshed.visibleEdges.first?.revision == "r2")
        #expect(old.visibleEdges.first?.revision == "r1")
    }
}
