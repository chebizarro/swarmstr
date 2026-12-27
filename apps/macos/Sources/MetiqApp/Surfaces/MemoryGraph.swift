import SwiftUI
import MetiqKit

struct MemoryGraphData {
    static let writableTypes = ["related_to", "supports", "refines", "part_of", "caused_by", "contradicts"]
    static let types = writableTypes + ["supersedes", "derived_from", "mentions"]

    struct Ref: Hashable {
        let kind: String, id: String
        init?(_ value: JSONValue?) {
            guard let kind = value?["kind"]?.string, let id = value?["id"]?.string, !id.isEmpty else { return nil }
            self.kind = kind; self.id = id
        }
        var json: JSONValue { .object(["kind": .string(kind), "id": .string(id)]) }
    }

    struct Node: Identifiable {
        let id: Ref, name: String, record: MemoryData.Record?
    }

    struct Edge: Identifiable {
        let id: String, revision: String, type: String, source: Ref, target: Ref
        let confidence: JSONValue?
        var mutation: [String: JSONValue] { ["id": .string(id), "expectedRevision": .string(revision)] }
        var editable: Bool { MemoryGraphData.writableTypes.contains(type) }
    }

    private(set) var nodes: [Node] = []
    private var edges: [Edge] = []
    private(set) var cursor: String?
    private(set) var truncated = false
    var visibleEdges: [Edge] {
        let admitted = Set(nodes.map(\.id))
        return edges.filter { admitted.contains($0.source) && admitted.contains($0.target) }
    }

    mutating func append(_ page: JSONValue) throws {
        guard let nodes = page["nodes"]?.array, let edges = page["edges"]?.array,
              let truncated = page["truncated"]?.bool else { throw GatewayFailure.protocolViolation }
        var known = Set(self.nodes.map(\.id))
        for row in nodes {
            guard let key = Ref(row), !known.contains(key) else { continue }
            if key.kind == "lineage", let raw = row["record"], raw["lineageId"]?.string == key.id,
               let record = MemoryData.Record(raw, search: false) {
                self.nodes.append(.init(id: key, name: record.name, record: record))
            } else if key.kind == "entity", let name = row["label"]?.string {
                self.nodes.append(.init(id: key, name: name, record: nil))
            } else { continue }
            known.insert(key)
        }
        var seen = Set(self.edges.map(\.id))
        for row in edges {
            guard let id = row["id"]?.string, let revision = row["revision"]?.string, let type = row["type"]?.string,
                  let source = Ref(row["source"]), let target = Ref(row["target"]), seen.insert(id).inserted else { continue }
            self.edges.append(.init(id: id, revision: revision, type: type, source: source, target: target, confidence: row["confidence"]))
        }
        cursor = page["nextCursor"]?.string
        self.truncated = self.truncated || truncated
    }

    @MainActor static func write(_ method: DesktopContract.Method, _ params: [String: JSONValue], allowed: Bool,
                      send: (DesktopContract.Method, [String: JSONValue]) async throws -> JSONValue) async throws -> JSONValue {
        guard allowed else { throw GatewayFailure.permissionDenied }
        return try await send(method, params)
    }
}

struct MemoryGraphSection: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence
    let open: (MemoryData.Record) -> Void
    @State private var graph = MemoryGraphData()
    @State private var selectors: [String: JSONValue]?
    @State private var task: Task<Void, Never>?
    @State private var pending = false
    @State private var notice = ""
    @State private var scope = ""
    @State private var tag = ""
    @State private var link = ""
    @State private var src: MemoryGraphData.Ref?
    @State private var dst: MemoryGraphData.Ref?
    @State private var kind = "related_to"
    @State private var evidence: [JSONValue] = []
    @State private var evidenceCursor: String?
    @State private var selected: MemoryGraphData.Edge?
    @State private var remove: MemoryGraphData.Edge?
    @State private var confidence = ""

    var body: some View {
        Section("Memory Graph") {
            Picker("Link Type", selection: $link) {
                Text("Any Link Type").tag("")
                ForEach(MemoryGraphData.types, id: \.self) { Text(verbatim: $0).tag($0) }
            }
            Picker("Graph Scope", selection: $scope) {
                Text("Any Scope").tag("")
                ForEach(MemoryData.scopes, id: \.self) { Text(verbatim: $0).tag($0) }
            }
            TextField("Graph Tag", text: $tag)
            Button("Show Graph") { query(nil) }
            if let selectors, let cursor = graph.cursor {
                Button("More Graph Results") { run { try await read(selectors, cursor: cursor) } }
            }
            if graph.truncated { Text("Graph is truncated. Narrow the filters or focus a record.") }
            if !graph.nodes.isEmpty {
                diagram
                ForEach(Array(graph.nodes.enumerated()), id: \.element.id) { i, node in
                    HStack {
                        Text("\(i + 1). \(node.name)")
                        if let record = node.record { Button("Open") { open(record) }.accessibilityLabel("Open \(node.name)") }
                        Button("Focus") { query(node.id) }.accessibilityLabel("Focus graph on \(node.name)")
                    }
                }
                ForEach(graph.visibleEdges) { edge in
                    Button("\(name(edge.source)) → \(edge.type) → \(name(edge.target))") {
                        run { try await inspect(edge) }
                    }
                }
                if context.memoryAllows(.method_memory_link_put) { addControls }
            } else if selectors != nil && task == nil { Text("No records in this graph.") }
            if let selected { edgeControls(selected) }
            if !notice.isEmpty { Text(verbatim: notice) }
        }
        .disabled(task != nil)
        .onChange(of: context.memoryRevision) { _, _ in
            guard selectors != nil else { return }
            graph = .init(); clearEvidence(); pending = true; refresh()
        }
        .onDisappear { task?.cancel(); task = nil; pending = false; selectors = nil; graph = .init(); clearEvidence() }
        .confirmationDialog("Remove this link?", isPresented: Binding(get: { remove != nil }, set: { if !$0 { remove = nil } }),
                            presenting: remove) { edge in
            Button("Remove Link", role: .destructive) {
                guard selected?.revision == edge.revision else { return }
                run { try await mutate(.method_memory_link_remove, edge.mutation) }
            }
        }
    }

    private var diagram: some View {
        let nodes = graph.nodes, edges = graph.visibleEdges
        let columns = 5
        return Canvas { context, size in
            let points = Dictionary(uniqueKeysWithValues: nodes.enumerated().map {
                ($0.element.id, CGPoint(x: size.width * (CGFloat($0.offset % columns) + 0.5) / CGFloat(columns),
                                        y: CGFloat($0.offset / columns) * 44 + 22))
            })
            for edge in edges {
                guard let source = points[edge.source], let target = points[edge.target] else { continue }
                var path = Path(); path.move(to: source); path.addLine(to: target)
                context.stroke(path, with: .color(.secondary.opacity(0.45)), lineWidth: 1.5)
            }
            for (i, node) in nodes.enumerated() {
                guard let point = points[node.id] else { continue }
                let dot = CGRect(x: point.x - 13, y: point.y - 13, width: 26, height: 26)
                context.fill(Path(ellipseIn: dot), with: .color(.accentColor))
                context.draw(Text("\(i + 1)").font(.caption2).foregroundStyle(.white), at: point)
            }
        }
        .frame(height: CGFloat((nodes.count + columns - 1) / columns) * 44)
        .accessibilityHidden(true)
    }

    private var addControls: some View {
        let records = graph.nodes.filter { $0.record != nil }
        return Group {
            Picker("Source Record", selection: $src) {
                Text("Select a Record").tag(nil as MemoryGraphData.Ref?)
                ForEach(records) { Text(verbatim: $0.name).tag(Optional($0.id)) }
            }
            Picker("Target Record", selection: $dst) {
                Text("Select a Record").tag(nil as MemoryGraphData.Ref?)
                ForEach(records) { Text(verbatim: $0.name).tag(Optional($0.id)) }
            }
            Picker("New Link Type", selection: $kind) {
                ForEach(MemoryGraphData.writableTypes, id: \.self) { Text(verbatim: $0).tag($0) }
            }
            Button("Add Link") {
                if let src, let dst, src != dst {
                    run { try await mutate(.method_memory_link_put, ["sourceId": .string(src.id), "targetId": .string(dst.id), "type": .string(kind)]) }
                }
            }.disabled(src == nil || dst == nil || src == dst ||
                       !records.contains(where: { $0.id == src }) || !records.contains(where: { $0.id == dst }))
        }
    }

    private func edgeControls(_ edge: MemoryGraphData.Edge) -> some View {
        Group {
            Text("Link Evidence").font(.headline)
            if evidence.isEmpty { Text("No admitted evidence.") }
            ForEach(Array(evidence.enumerated()), id: \.offset) { _, item in
                Text("\(item["role"]?.string ?? ""): \(item["version_id"]?.string ?? "")")
            }
            if let evidenceCursor { Button("More Evidence") { run { try await readEvidence(edge, cursor: evidenceCursor) } } }
            if edge.editable && context.memoryAllows(.method_memory_link_put) {
                TextField("Link Confidence (0–1)", text: $confidence)
                Button("Save Confidence") {
                    guard let value = Double(confidence), (0...1).contains(value) else { return }
                    var params = edge.mutation; params["confidence"] = .floating(value)
                    run { try await mutate(.method_memory_link_put, params) }
                }.disabled(!(Double(confidence).map { (0...1).contains($0) } ?? false))
            }
            if edge.editable && context.memoryAllows(.method_memory_link_remove) {
                Button("Remove Link…", role: .destructive) { remove = edge }
            }
        }
    }

    private func name(_ ref: MemoryGraphData.Ref) -> String { graph.nodes.first { $0.id == ref }?.name ?? "" }

    private func run(_ action: @escaping @MainActor () async throws -> Void) {
        guard task == nil, context.fence == fence else { return }
        notice = ""
        task = Task { @MainActor in
            defer { if !Task.isCancelled { task = nil; refresh() } }
            do { try await action() }
            catch { if !Task.isCancelled && context.fence == fence { notice = errorText(error) } }
        }
    }

    private func query(_ root: MemoryGraphData.Ref?) {
        var fields: [String: JSONValue] = ["limit": .integer(30)]
        if let root { fields["root"] = root.json }
        for (key, value) in [("scopes", scope), ("tags", tag.trimmingCharacters(in: .whitespacesAndNewlines)), ("linkTypes", link)]
            where !value.isEmpty { fields[key] = .array([.string(value)]) }
        src = nil; dst = nil
        let request = fields
        run { try await read(request) }
    }

    private func clearEvidence() { evidence = []; evidenceCursor = nil; selected = nil; remove = nil }

    private func refresh() {
        guard task == nil, pending, let selectors else { return }
        pending = false
        run { try await read(selectors) }
    }

    private func read(_ fields: [String: JSONValue], cursor: String? = nil) async throws {
        selectors = fields
        if cursor == nil { graph = .init(); clearEvidence() }
        var request = fields
        request["cursor"] = cursor.map(JSONValue.string)
        let revision = context.memoryRevision
        do {
            let reply = try await context.memoryCall(.method_memory_graph_get, request, fence: fence)
            guard revision == context.memoryRevision else { pending = true; return }
            try graph.append(reply)
        } catch where cursor != nil && MemoryData.stale(error) {
            try await read(fields)
        }
    }

    private func inspect(_ edge: MemoryGraphData.Edge) async throws {
        clearEvidence(); selected = edge
        confidence = (try? edge.confidence?.decode(Double.self)).map { String($0) } ?? ""
        if context.memoryAllows(.method_memory_graph_link_evidence) { try await readEvidence(edge) }
    }

    private func readEvidence(_ edge: MemoryGraphData.Edge, cursor: String? = nil) async throws {
        if cursor == nil { evidence = []; evidenceCursor = nil }
        var request: [String: JSONValue] = ["linkId": .string(edge.id), "limit": .integer(30)]
        request["cursor"] = cursor.map(JSONValue.string)
        let revision = context.memoryRevision
        do {
            let reply = try await context.memoryCall(.method_memory_graph_link_evidence, request, fence: fence)
            guard revision == context.memoryRevision else { return }
            guard let items = reply["items"]?.array else { throw GatewayFailure.protocolViolation }
            evidence += items
            evidenceCursor = reply["nextCursor"]?.string
        } catch where cursor != nil && MemoryData.stale(error) { try await readEvidence(edge) }
    }

    private func mutate(_ method: DesktopContract.Method, _ params: [String: JSONValue]) async throws {
        guard let selectors else { return }
        do {
            let reply = try await MemoryGraphData.write(method, params, allowed: context.memoryAllows(method)) {
                try await context.memoryCall($0, $1, fence: fence)
            }
            if method == .method_memory_link_remove {
                guard reply["removed"]?.bool == true, reply["id"] == params["id"] else { throw GatewayFailure.indeterminate }
            } else {
                guard let edge = reply["edge"], let revision = edge["revision"]?.string, !revision.isEmpty,
                      let id = edge["id"]?.string, !id.isEmpty else { throw GatewayFailure.indeterminate }
                if let expected = params["expectedRevision"] {
                    guard edge["id"] == params["id"], .string(revision) != expected else { throw GatewayFailure.indeterminate }
                }
            }
        } catch {
            graph = .init(); clearEvidence(); pending = true
            throw error
        }
        try await read(selectors)
    }
}
