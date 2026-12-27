import SwiftUI
import MetiqKit

enum MemoryData {
    static let controls: [DesktopContract.Method] = [.method_memory_list, .method_memory_search, .method_memory_status,
        .method_memory_put, .method_memory_record_forget, .method_memory_intents_arm, .method_memory_intents_cancel]
    static let methods = controls + [.method_memory_get, .method_sessions_list]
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

    var body: some View {
        Form {
            if allows(.method_memory_status) {
                Section("Memory Status") {
                    Text(verbatim: health)
                    Button("Refresh Status") { perform { try await status() } }
                }
            }
            browser
            if allows(.method_memory_put) { editor }
            if allows(.method_sessions_list) && (allows(.method_memory_intents_arm) || allows(.method_memory_intents_cancel)) { sessionActions }
            if !notice.isEmpty { Text(verbatim: notice) }
        }
        .formStyle(.grouped).disabled(operation != nil)
        .overlay(alignment: .topTrailing) { if operation != nil { ProgressView().controlSize(.small).padding() } }
        .onAppear { if allows(.method_memory_status) { perform { try await status() } } }
        .onDisappear {
            operation?.cancel(); operation = nil; clearResults()
            sessions = []; selected = nil; forgetTarget = nil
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

    @ViewBuilder private var browser: some View {
        if allows(.method_memory_search) || allows(.method_memory_list) {
            Section("Find Memories") {
                if allows(.method_memory_search) {
                    TextField("Search query", text: $query)
                    Button("Search") { load(search: true, params: ["query": .string(clean(query))]) }.disabled(clean(query).isEmpty)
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
                ForEach(records) { row in
                    VStack(alignment: .leading) {
                        if allows(.method_memory_get) { Button(row.name) { open(row) } }
                        else { Text(verbatim: row.name) }
                        Text(verbatim: row.metadata).foregroundStyle(.secondary)
                        Text(verbatim: row.summary).textSelection(.enabled)
                    }
                }
            }
        }
        if let record, let fullText {
            Section("Current Record") {
                LabeledContent("Record", value: record.name)
                Text(verbatim: fullText).textSelection(.enabled)
                if let opened, allows(.method_memory_record_forget) {
                    Button("Forget Record…", role: .destructive) { forgetTarget = opened }
                }
                if partial { Text("Text is truncated; editing is unavailable.") }
                if !partial, allows(.method_memory_put) { Button("Edit Text") { draft = fullText; editing = true } }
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
            defer { if !Task.isCancelled { operation = nil } }
            do { try await action() }
            catch { if !Task.isCancelled && context.fence == fence { notice = errorText(error) } }
        }
    }
    private func status() async throws {
        let reply = try await call(.method_memory_status)
        health = [reply["status"]?.string, reply["authority"]?.string].compactMap { $0 }.joined(separator: " · ")
    }
    private func clearDetail() { record = nil; opened = nil; fullText = nil; partial = false; editing = false; draft = ""; subject = "" }
    private func clearResults() { clearDetail(); records = []; next = nil; selectors = [:] }

    private func load(search: Bool, params: [String: JSONValue], cursor: String? = nil) {
        perform {
            clearResults()
            var request = params
            request["limit"] = .integer(30)
            if let cursor { request["cursor"] = .string(cursor) }
            let reply = try await call(search ? .method_memory_search : .method_memory_list, request)
            guard let rows = reply[search ? "results" : "records"]?.array else { throw GatewayFailure.protocolViolation }
            var seen = Set<String>()
            records = rows.compactMap { MemoryData.Record($0, search: search) }.filter { seen.insert($0.id).inserted }
            selectors = params; next = search ? nil : reply["nextCursor"]?.string
            if records.isEmpty { notice = "No memories found." }
            else if reply["truncated"]?.bool == true { notice = "Results are truncated. Narrow the filters." }
        }
    }
    private func open(_ row: MemoryData.Record) {
        perform {
            clearDetail()
            let reply = try await call(.method_memory_get, ["reference": row.reference])
            guard reply["status"]?.string == "ok", reply["reference"]?["id"]?.string == row.id,
                  let text = reply["text"]?.string else { notice = "The current record is unavailable. Browse or search again."; return }
            record = row; fullText = text
            opened = MemoryData.ForgetTarget(id: row.id, name: row.name,
                revision: reply["reference"]?["revision"]?.string, agent: reply["agentId"]?.string)
            partial = reply["truncated"]?.bool == true || reply["nextFrom"] != nil
        }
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
