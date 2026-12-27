import SwiftUI
import MetiqKit

enum MemoryData {
    static let controls: [DesktopContract.Method] = [.method_memory_list, .method_memory_search, .method_memory_status,
        .method_memory_put, .method_memory_record_forget, .method_memory_intents_arm, .method_memory_intents_cancel]
    static let methods = controls + [.method_memory_get, .method_memory_graph_get, .method_memory_graph_link_evidence,
        .method_memory_link_put, .method_memory_link_remove, .method_sessions_list]
    static let scopes = ["agent", "user", "project", "local", "session", "team"]
    static let types = ["fact", "preference", "decision", "constraint", "episode", "tool_lesson", "summary", "artifact_ref", "feedback", "reference"]

    struct Record: Identifiable {
        let id: String, name: String, summary: String, metadata: String
        let reference: JSONValue
        init?(_ row: JSONValue, search: Bool) {
            guard let id = row[search ? "memory_id" : "id"]?.string, !id.isEmpty else { return nil }
            self.id = id
            name = [row["subject"]?.string, row["topic"]?.string].compactMap { $0 }.first { !$0.isEmpty } ?? id
            summary = row[search ? "text" : "summary"]?.string ?? ""
            metadata = ([row["scope"]?.string, row["type"]?.string].compactMap { $0 } +
                        (row["tags"]?.array?.compactMap(\.string) ?? [])).joined(separator: " · ")
            if search { reference = .object(["providerId": .string("metiq"), "id": .string(id)]) }
            else {
                guard let ref = row["reference"], ref["id"]?.string == id else { return nil }
                reference = ref
            }
        }
    }

    static func recent(_ filters: [String: JSONValue], cursor: String?) -> [String: JSONValue] {
        var request = filters
        request["order"] = .string("recent")
        request["limit"] = .integer(30)
        request["cursor"] = cursor.map(JSONValue.string)
        return request
    }

    static func stale(_ error: any Error) -> Bool {
        (error as? GatewayRejection)?.details?["code"]?.string == "MEMORY_CURSOR_STALE"
    }

    @MainActor static func pin(_ id: String, text: String, pinned: Bool,
                    send: ([String: JSONValue]) async throws -> JSONValue) async throws {
        let reply = try await send(["id": .string(id), "text": .string(text), "pinned": .bool(pinned)])
        guard reply["record"]?["id"]?.string == id, reply["record"]?["pinned"]?.bool == pinned,
              reply["previousId"] == nil else { throw GatewayFailure.indeterminate }
    }

    struct Session: Equatable {
        let id: String, key: String, agent: String, name: String
        init?(_ row: JSONValue) {
            guard let id = row["sessionId"]?.string, !id.isEmpty, let key = row["key"]?.string, !key.isEmpty,
                  let agent = row["agentId"]?.string, !agent.isEmpty else { return nil }
            self.id = id; self.key = key; self.agent = agent; name = row["displayName"]?.string ?? key
        }
        var label: String { "\(name) (\(key), \(id))" }
        var params: [String: JSONValue] { ["sessionId": .string(id), "sessionKey": .string(key), "agentId": .string(agent)] }

    }

    struct ForgetTarget: Equatable {
        let id: String
        let name: String
        let revision: String?
        let agent: String?

        var label: String { "\(name) (\(id))" }

        @MainActor func forget(confirmed: Bool, current: Bool,
                              send: ([String: JSONValue]) async throws -> JSONValue) async throws -> JSONValue? {
            guard confirmed, current else { return nil }
            var params: [String: JSONValue] = ["id": .string(id)]
            if let revision { params["expectedRevision"] = .string(revision) }
            if let agent { params["agentId"] = .string(agent) }
            return try await send(params)
        }
    }
}

struct MemoryBrowser: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence
    @State private var operation: Task<Void, Never>?
    @State private var notice = ""
    @State private var health = ""
    @State private var scope = ""
    @State private var type = ""
    @State private var tag = ""
    @State private var query = ""
    @State private var records: [MemoryData.Record] = []
    @State private var selectors: [String: JSONValue] = [:]
    @State private var recent = true
    @State private var refreshPending = false
    @State private var listTruncated = false
    @State private var versions: [MemoryData.Record] = []
    @State private var historyCursor: String?
    @State private var historyTruncated = false
    @State private var lineage: String?
    @State private var historical = false
    @State private var pinned: Bool?
    @State private var next: String?
    @State private var record: MemoryData.Record?
    @State private var fullText: String?
    @State private var partial = false
    @State private var editing = false
    @State private var draft = ""
    @State private var subject = ""
    @State private var sessions: [MemoryData.Session] = []
    @State private var selected: String?
    @State private var opened: MemoryData.ForgetTarget?
    @State private var forgetTarget: MemoryData.ForgetTarget?
    @State private var intentID = ""
    @State private var trigger = ""
    @State private var reminder = ""

    private typealias Method = DesktopContract.Method
    private func allows(_ method: Method) -> Bool { context.memoryAllows(method) }
    private var session: MemoryData.Session? { sessions.first { $0.key == selected } }

    @State private var showingGraph = false
    @State private var selection: String?

    var body: some View {
        VStack(spacing: 0) {
            if allows(.method_memory_graph_get) {
                Picker("Memory View", selection: $showingGraph) {
                    Text("Records").tag(false)
                    Text("Graph").tag(true)
                }.pickerStyle(.segmented).fixedSize().padding(8)
            }
            ZStack {
                NavigationSplitView {
                    recordList
                        .navigationSplitViewColumnWidth(min: 230, ideal: 285)
                } detail: {
                    recordDetail
                }
                .opacity(showingGraph ? 0 : 1)
                .accessibilityHidden(showingGraph)
                .allowsHitTesting(!showingGraph)
                .disabled(showingGraph)
                if allows(.method_memory_graph_get) {
                    MemoryGraphSection(context: context, fence: fence, isVisible: showingGraph) { row in
                        showingGraph = false
                        selection = row.id
                        open(row)
                    }
                    .opacity(showingGraph ? 1 : 0)
                    .accessibilityHidden(!showingGraph)
                    .allowsHitTesting(showingGraph)
                    .disabled(!showingGraph)
                }
            }
            if operation != nil { ProgressView("Loading Memory…").controlSize(.small).padding(8) }
            if !notice.isEmpty { Text(verbatim: notice).padding(8) }
        }
        .disabled(operation != nil)
        .onAppear {
            perform {
                if allows(.method_memory_list) { try await readRecent([:], cursor: nil) }
                if allows(.method_memory_status) { try await status() }
            }
        }
        .onChange(of: context.memoryRevision) { _, _ in
            guard recent, allows(.method_memory_list) else { return }
            next = nil; refreshPending = true; refreshRecent()
        }
        .onDisappear {
            operation?.cancel(); operation = nil; refreshPending = false; recent = true; clearResults()
            sessions = []; selected = nil; forgetTarget = nil; showingGraph = false
            health = ""; notice = ""; query = ""; tag = ""; trigger = ""; reminder = ""; intentID = ""
        }
        .alert("Forget Memory Record?", isPresented: Binding(get: { forgetTarget != nil },
                    set: { if !$0 { forgetTarget = nil } }), presenting: forgetTarget) { target in
            Button("Cancel", role: .cancel) { forget(target, confirmed: false) }
            Button("Forget Record", role: .destructive) { forget(target, confirmed: true) }
        } message: { target in
            Text("Forget the record \(target.label)? Forgetting the current version removes the entire lineage. This cannot be undone.")
        }
    }

    private var recordDetail: some View {
        Form {
            detail
            if record == nil && !editing {
                ContentUnavailableView("No Record Selected", systemImage: "doc.text",
                                       description: Text("Choose a memory to read its text and version history."))
            }
            if allows(.method_memory_put) { editor }
            if allows(.method_memory_status) {
                Section("Memory Status") {
                    Text(verbatim: health)
                    Button("Refresh Status") { perform { try await status() } }
                }
            }
            if allows(.method_sessions_list) && (allows(.method_memory_intents_arm) || allows(.method_memory_intents_cancel)) { sessionActions }
        }.formStyle(.grouped)
    }

    @ViewBuilder private var recordList: some View {
        if allows(.method_memory_search) {
            browsePane.searchable(text: $query, placement: .sidebar, prompt: "Search Memory")
                .onSubmit(of: .search, search)
        } else { browsePane }
    }

    private func search() {
        guard !clean(query).isEmpty else { return }
        load(search: true, params: ["query": .string(clean(query))])
    }

    private var browsePane: some View {
        VStack(spacing: 0) {
            VStack(alignment: .leading, spacing: 8) {
                if allows(.method_memory_search) {
                    Button("Search", action: search).disabled(clean(query).isEmpty)
                }
                if allows(.method_memory_list) {
                    Picker("Scope", selection: $scope) {
                        Text("Any Scope").tag("")
                        ForEach(MemoryData.scopes, id: \.self) { Text(verbatim: $0).tag($0) }
                    }
                    Picker("Type", selection: $type) {
                        Text("Any Type").tag("")
                        ForEach(MemoryData.types, id: \.self) { Text(verbatim: $0).tag($0) }
                    }
                    TextField("Tag", text: $tag)
                    Button("Browse") {
                        var fields: [String: JSONValue] = [:]
                        for (key, value) in [("scopes", scope), ("types", type), ("tags", clean(tag))] where !value.isEmpty {
                            fields[key] = .array([.string(value)])
                        }
                        load(search: false, params: fields)
                    }
                    if let next { Button("Next Page") { load(search: false, params: selectors, cursor: next) } }
                }
                if listTruncated { Label("Results are truncated. Narrow the filters.", systemImage: "exclamationmark.triangle") }
            }.padding(10)
            Divider()
            List(records, selection: Binding(get: { selection }, set: { id in
                selection = id
                guard let row = records.first(where: { $0.id == id }),
                      allows(.method_memory_get), allows(.method_memory_graph_get) else { return }
                open(row)
            })) { row in
                VStack(alignment: .leading, spacing: 3) {
                    Text(verbatim: row.name).font(.headline)
                    Text(verbatim: row.metadata).font(.caption).foregroundStyle(.secondary)
                    Text(verbatim: row.summary).lineLimit(2)
                }
                .padding(.vertical, 4)
                .accessibilityElement(children: .combine)
                .tag(row.id)
            }
            .overlay {
                if records.isEmpty && operation == nil {
                    ContentUnavailableView("No Memories", systemImage: "tray",
                                           description: Text("Browse recent records or try a different search."))
                }
            }
        }
    }

    @ViewBuilder private var detail: some View {
        if let record, let fullText {
            Section(historical ? "Historical Version" : "Current Record") {
                Text(verbatim: record.name).font(.title2.bold())
                Text(verbatim: fullText).textSelection(.enabled)
                if partial { Label("Text is truncated; editing is unavailable.", systemImage: "exclamationmark.triangle") }
                HStack {
                if let opened, allows(.method_memory_record_forget) {
                    Button("Forget Record…", role: .destructive) { forgetTarget = opened }
                }
                if !partial, !historical, allows(.method_memory_put) {
                    Button("Edit Text") { draft = fullText; editing = true }
                    if let pinned {
                        Button(pinned ? "Unpin" : "Pin") {
                            perform {
                                try await MemoryData.pin(record.id, text: fullText, pinned: !pinned) {
                                    try await call(.method_memory_put, $0)
                                }
                                self.pinned = !pinned
                            }
                        }
                    }
                }
                }
            }
        }
        if let lineage {
            Section("Version History") {
                Button("Open Current Version") { perform { try await openHead(lineage) } }
                ForEach(versions) { version in
                    Button("\(version.name) (\(version.id))") {
                        perform { try await openVersion(version, lineage: lineage) }
                    }
                }
                if let historyCursor {
                    Button("More Versions") { perform { try await readHistory("lineage", lineage, cursor: historyCursor) } }
                }
                if historyTruncated { Text("Version history is truncated.") }
            }
        }
    }

    private var editor: some View {
        Section("Editor") {
            Button("Add Memory") { clearDetail(); editing = true }
            if editing {
                if record == nil { TextField("Subject", text: $subject) }
                TextEditor(text: $draft).frame(minHeight: 120).accessibilityLabel("Memory text")
                HStack {
                    Button("Cancel") { editing = false; draft = ""; subject = "" }
                    Button("Save Memory") { save() }.disabled(clean(draft).isEmpty)
                }
            }
        }
    }

    private var sessionActions: some View {
        Section("Session Memory") {
            Button("Load Sessions") { loadSessions() }
            Picker("Session", selection: $selected) {
                Text("Select a Session").tag(nil as String?)
                ForEach(sessions, id: \.key) { Text(verbatim: $0.label).tag(Optional($0.key)) }
            }
            if allows(.method_memory_intents_arm) || allows(.method_memory_intents_cancel) {
                Text("Standing Intents for Your Nostr DM Session").font(.headline)
                TextField("Intent ID", text: $intentID)
                if allows(.method_memory_intents_arm) {
                    TextField("Trigger", text: $trigger)
                    TextField("Reminder", text: $reminder)
                    Button("Arm Intent") { intent(.method_memory_intents_arm) }
                        .disabled(session == nil || [intentID, trigger, reminder].contains { clean($0).isEmpty })
                }
                if allows(.method_memory_intents_cancel) {
                    Button("Cancel Intent") { intent(.method_memory_intents_cancel) }.disabled(session == nil || clean(intentID).isEmpty)
                }
            }
        }
    }

    private func clean(_ text: String) -> String { text.trimmingCharacters(in: .whitespacesAndNewlines) }
    private func call(_ method: Method, _ params: [String: JSONValue] = [:]) async throws -> JSONValue {
        try await context.memoryCall(method, params, fence: fence)
    }
    private func perform(_ action: @escaping @MainActor () async throws -> Void) {
        guard operation == nil, context.fence == fence else { return }
        notice = ""
        operation = Task { @MainActor in
            defer { if !Task.isCancelled { operation = nil; refreshRecent() } }
            do { try await action() }
            catch { if !Task.isCancelled && context.fence == fence { notice = errorText(error) } }
        }
    }
    private func status() async throws {
        let reply = try await call(.method_memory_status)
        health = [reply["status"]?.string, reply["authority"]?.string].compactMap { $0 }.joined(separator: " · ")
    }
    private func clearDetail() {
        clearText(); versions = []; lineage = nil; historyCursor = nil; historyTruncated = false
    }
    private func clearText() {
        record = nil; opened = nil; fullText = nil; partial = false; historical = false; pinned = nil
        editing = false; draft = ""; subject = ""
    }
    private func clearResults() {
        clearDetail(); selection = nil; records = []; next = nil; selectors = [:]; listTruncated = false
    }

    private func refreshRecent() {
        guard refreshPending, operation == nil, recent else { return }
        refreshPending = false
        let filters = selectors
        perform { try await readRecent(filters, cursor: nil) }
    }

    private func readRecent(_ filters: [String: JSONValue], cursor: String?) async throws {
        selectors = filters
        if cursor == nil { records = []; next = nil; listTruncated = false }
        let revision = context.memoryRevision
        let reply: JSONValue
        do { reply = try await call(.method_memory_list, MemoryData.recent(filters, cursor: cursor)) }
        catch where cursor != nil && MemoryData.stale(error) {
            try await readRecent(filters, cursor: nil)
            return
        }
        guard revision == context.memoryRevision else { refreshPending = true; return }
        guard let rows = reply["records"]?.array else { throw GatewayFailure.protocolViolation }
        var seen = Set(records.map(\.id))
        records += rows.compactMap { MemoryData.Record($0, search: false) }.filter { seen.insert($0.id).inserted }
        next = reply["nextCursor"]?.string
        listTruncated = listTruncated || reply["truncated"]?.bool == true
        if records.isEmpty { notice = "No memories found." }
    }

    private func load(search: Bool, params: [String: JSONValue], cursor: String? = nil) {
        perform {
            recent = !search; refreshPending = false
            if !search {
                try await readRecent(params, cursor: cursor)
                return
            }
            clearResults()
            var request = params
            request["limit"] = .integer(30)
            let reply = try await call(.method_memory_search, request)
            guard let rows = reply["results"]?.array else { throw GatewayFailure.protocolViolation }
            var seen = Set<String>()
            records = rows.compactMap { MemoryData.Record($0, search: true) }.filter { seen.insert($0.id).inserted }
            listTruncated = reply["truncated"]?.bool == true
            if records.isEmpty { notice = "No memories found." }
        }
    }

    private func graphRoot(_ kind: String, _ id: String) -> JSONValue {
        .object(["kind": .string(kind), "id": .string(id)])
    }

    private func readHistory(_ kind: String, _ id: String, cursor: String? = nil) async throws {
        if cursor == nil { versions = []; historyCursor = nil; historyTruncated = false }
        var request: [String: JSONValue] = ["root": graphRoot(kind, id), "history": .bool(true), "limit": .integer(30)]
        if let cursor { request["cursor"] = .string(cursor) }
        let reply: JSONValue
        do { reply = try await call(.method_memory_graph_get, request) }
        catch where cursor != nil && MemoryData.stale(error) {
            try await readHistory(kind, id)
            return
        }
        guard let nodes = reply["nodes"]?.array else { throw GatewayFailure.protocolViolation }
        var seen = Set(versions.map(\.id))
        versions += nodes.compactMap { $0["record"].flatMap { MemoryData.Record($0, search: false) } }
            .filter { seen.insert($0.id).inserted }
        lineage = kind == "lineage" ? id : nodes.compactMap { $0["record"]?["lineageId"]?.string }.first
        historyCursor = reply["nextCursor"]?.string
        historyTruncated = historyTruncated || reply["truncated"]?.bool == true
    }

    private func open(_ row: MemoryData.Record) {
        perform {
            clearDetail()
            try await readHistory("record", row.id)
            guard let lineage else { notice = "Record unavailable."; return }
            try await openHead(lineage)
        }
    }

    private func head(_ lineage: String) async throws -> JSONValue? {
        let reply = try await call(.method_memory_graph_get, ["root": graphRoot("lineage", lineage), "limit": .integer(1)])
        return reply["nodes"]?.array?.first { $0["kind"]?.string == "lineage" && $0["id"]?.string == lineage }?["record"]
    }

    private func openHead(_ lineage: String) async throws {
        clearText()
        guard let detail = try await head(lineage), let row = MemoryData.Record(detail, search: false) else {
            notice = "Current record unavailable."; return
        }
        try await readText(row, historical: false, pinned: detail["pinned"]?.bool)
    }

    private func openVersion(_ row: MemoryData.Record, lineage: String) async throws {
        clearText()
        let current = try await head(lineage)
        if let current, current["id"]?.string == row.id, let head = MemoryData.Record(current, search: false) {
            try await readText(head, historical: false, pinned: current["pinned"]?.bool)
        } else {
            try await readText(row, historical: true, pinned: nil)
        }
    }

    private func readText(_ row: MemoryData.Record, historical: Bool, pinned: Bool?) async throws {
        var request = ["reference": row.reference]
        if historical { request["history"] = .bool(true) }
        let reply = try await call(.method_memory_get, request)
        guard reply["status"]?.string == "ok", reply["reference"]?["id"]?.string == row.id,
              let text = reply["text"]?.string else { notice = "Record unavailable. Browse or search again."; return }
        record = row; fullText = text; self.historical = historical; self.pinned = pinned
        opened = MemoryData.ForgetTarget(id: row.id, name: row.name,
            revision: reply["reference"]?["revision"]?.string, agent: reply["agentId"]?.string)
        partial = reply["truncated"]?.bool == true || reply["nextFrom"] != nil
    }

    private func save() {
        let text = clean(draft), name = clean(subject), expected = record?.id
        guard editing, !text.isEmpty else { return }
        perform {
            var params: [String: JSONValue] = ["text": .string(text)]
            if let expected { params["id"] = .string(expected) }
            else if !name.isEmpty { params["subject"] = .string(name) }
            let reply = try await call(.method_memory_put, params)
            guard let stored = reply["record"]?["id"]?.string, !stored.isEmpty else { throw GatewayFailure.indeterminate }
            clearResults(); notice = "Memory saved. Browse or search to see the current record."
        }
    }
    private func loadSessions() {
        perform {
            selected = nil; sessions = []
            let reply = try await call(.method_sessions_list, ["limit": .integer(100)])
            guard let rows = reply["sessions"]?.array else { throw GatewayFailure.protocolViolation }
            var keys = Set<String>()
            sessions = rows.compactMap(MemoryData.Session.init).filter { keys.insert($0.key).inserted }
            if sessions.isEmpty { notice = "No addressable sessions found." }
        }
    }
    private func forget(_ target: MemoryData.ForgetTarget, confirmed: Bool) {
        forgetTarget = nil
        // Match the version, revision and connection again after the dialog.
        perform {
            guard let reply = try await target.forget(confirmed: confirmed, current: target == opened,
                    send: { try await call(.method_memory_record_forget, $0) }) else { return }
            guard reply["id"]?.string == target.id, let retired = reply["lineageForgotten"]?.bool else {
                throw GatewayFailure.indeterminate
            }
            clearResults()
            notice = retired ? "Memory lineage forgotten." : "Memory version forgotten."
        }
    }
    private func intent(_ method: Method) {
        guard let session else { return }
        var params = session.params
        let id = clean(intentID)
        params["id"] = .string(id)
        if method == .method_memory_intents_arm {
            params["trigger"] = .string(clean(trigger)); params["reminder"] = .string(clean(reminder))
        }
        perform {
            let reply = try await call(method, params)
            guard reply["id"]?.string == id, let status = reply["status"]?.string else { throw GatewayFailure.indeterminate }
            trigger = ""; reminder = ""; notice = "Standing intent \(id): \(status)"
        }
    }
}
