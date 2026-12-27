import SwiftUI
import MetiqKit

struct TaskVisualOrder {
    private(set) var ids: [String] = []

    mutating func reconcile(_ authoritative: [String]) {
        let present = Set(authoritative)
        ids.removeAll { !present.contains($0) }
        let existing = Set(ids)
        ids.append(contentsOf: authoritative.filter { !existing.contains($0) })
    }

    mutating func move(_ id: String, by offset: Int) {
        guard let from = ids.firstIndex(of: id), ids.indices.contains(from + offset) else { return }
        ids.swapAt(from, from + offset)
    }
}

enum TaskRPC {
    static let list = SurfaceRPC(.feature_task_read, .method_tasks_list)
    static let detail = SurfaceRPC(.feature_task_read, .method_tasks_get)
    static let create = SurfaceRPC(.feature_task_actions, .method_tasks_create)
    static let cancel = SurfaceRPC(.feature_task_actions, .method_tasks_cancel)
    static let resume = SurfaceRPC(.feature_task_actions, .method_tasks_resume)
    static let update = SurfaceRPC(.feature_task_edit, .method_tasks_update)
    static let plan = SurfaceRPC(.feature_plan_read, .method_plans_get)
    static let board = SurfaceRPC(.feature_board_read, .method_board_get)
    static let boardData = SurfaceRPC(.feature_board_native_data, .method_board_data_read)
    static let boardAction = SurfaceRPC(.feature_board_native_action, .method_board_action)
    static let boardGrant = SurfaceRPC(.feature_board_native_grant, .method_board_widget_grant)
    static let suggestions = SurfaceRPC(.feature_task_suggestions, .method_taskSuggestions_list)
    static let accept = SurfaceRPC(.feature_task_suggestions, .method_taskSuggestions_accept)
    static let dismiss = SurfaceRPC(.feature_task_suggestions, .method_taskSuggestions_dismiss)
}

struct TasksSurface: View {
    let context: DaemonContext
    @State private var selected: String?
    private var order: TaskVisualOrder { context.taskVisualOrder }
    @State private var tab = "Tasks"
    @State private var boardInput = ""
    @State private var boardSession = ""
    @State private var subagentSession = ""
    @State private var planInput = ""
    @State private var planID = ""
    @State private var editor: TaskEditor.Model?
    @State private var cancelID: String?
    @State private var busy = false
    @State private var notice = ""
    @State private var revision = 0
    @State private var savedTasks: [JSONValue] = []
    @State private var agentIDs: [String] = []
    @State private var pendingRows: [DesktopPendingEdits.Edit] = []

    private var offlineEditing: Bool { context.fence == nil && context.pendingEdits != nil }

    var body: some View {
        Form {
            Picker("View", selection: $tab) {
                ForEach(["Tasks", "Plans", "Subagents", "Boards", "Suggestions"], id: \.self) { Text($0) }
            }.pickerStyle(.segmented)
            if !notice.isEmpty { Text(notice) }
            switch tab {
            case "Plans": plans
            case "Subagents":
                SubagentPanel(context: context, session: $subagentSession)
            case "Boards": boards
            case "Suggestions": suggestions
            default:
                if context.fence == nil { offlineTasks }
                else { tasks }
            }
        }
        .formStyle(.grouped)
        .task(id: context.taskRevision + revision + context.pendingEditRevision) { await readSavedTasks() }
        .sheet(item: $editor) { model in
            TaskEditor(model: model, canSave: model.task == nil ? allowed(TaskRPC.create) : allowed(TaskRPC.update) || offlineEditing) { fields in
                if let task = model.task { await save(task, fields: fields) }
                else { await perform(TaskRPC.create, ["task": .object(fields)]) }
                editor = nil
            }
        }
        .confirmationDialog("Cancel this task?", isPresented: Binding(
            get: { cancelID != nil }, set: { if !$0 { cancelID = nil } })) {
            Button("Cancel Task", role: .destructive) {
                if let id = cancelID { Task { await perform(TaskRPC.cancel, ["task_id": .string(id)]) } }
            }
        }
    }

    private var tasks: some View {
        Group {
            Section("Tasks") {
                if allowed(TaskRPC.create) { Button("New Task…") { editor = .init(task: nil) }.disabled(busy) }
                SurfaceRead(context, TaskRPC.list, revision: context.taskRevision + revision,
                            params: ["limit": .integer(500)], decode: { reply in
                    _ = try surfaceRows(reply, key: "tasks", id: "task_id") { $0["title"]?.string }
                    return reply["tasks"]?.array ?? []
                }) { rows in
                    let byID = Dictionary(uniqueKeysWithValues: rows.compactMap { row in row["task_id"]?.string.map { ($0, row) } })
                    ForEach(order.ids.filter { byID[$0] != nil }, id: \.self) { id in
                        let title = byID[id]?["title"]?.string ?? id
                        HStack {
                            Button(title) { selected = id }.buttonStyle(.borderless)
                            Spacer()
                            if context.availability(.feature_task_order) == .available {
                                Button { context.taskVisualOrder.move(id, by: -1) } label: { Image(systemName: "arrow.up") }
                                    .accessibilityLabel("Move \(title) up").disabled(order.ids.first == id)
                                Button { context.taskVisualOrder.move(id, by: 1) } label: { Image(systemName: "arrow.down") }
                                    .accessibilityLabel("Move \(title) down").disabled(order.ids.last == id)
                            }
                        }
                    }
                    if rows.isEmpty { Text("No tasks") }
                    Color.clear.frame(height: 0).onChange(of: rows, initial: true) {
                        context.taskVisualOrder.reconcile(rows.compactMap { $0["task_id"]?.string })
                        if let selected, byID[selected] == nil { self.selected = nil }
                    }.task(id: rows) { await cacheTasks(rows) }
                }
            }
            if let selected {
                Section("Task Details") {
                    SurfaceRead(context, TaskRPC.detail, revision: context.taskRevision + revision,
                                params: ["task_id": .string(selected)], decode: { $0 }) { reply in
                        if let task = reply["task"], task["task_id"]?.string == selected {
                            taskDetail(task, runs: reply["runs"]?.array ?? [], id: selected)
                        }
                    }.id(selected)
                }
            }
        }
    }

    private var offlineTasks: some View {
        Group {
            Section("Saved Tasks / Offline") {
                if !offlineEditing { Text("Connect to a daemon to edit tasks. No offline editor is available.") }
                else if savedTasks.isEmpty { Text("No saved tasks.") }
                ForEach(savedTasks.compactMap { task in task["task_id"]?.string }, id: \.self) { id in
                    Button(savedTasks.first { $0["task_id"]?.string == id }?["title"]?.string ?? id) { selected = id }
                }
            }
            if let selected, let task = savedTasks.first(where: { $0["task_id"]?.string == selected }) {
                Section("Task Details") { taskDetail(task, runs: [], id: selected) }
            }
        }
    }

    private func cacheTasks(_ rows: [JSONValue]) async {
        guard context.fence != nil, context.pendingEdits != nil, !Task.isCancelled else { return }
        let keys = ["task_id", "title", "instructions", "revision", "status", "current_run_id", "assigned_agent", "dependencies"]
        let safe = rows.prefix(500).compactMap { value -> JSONValue? in
            guard let task = value.object else { return nil }
            return .object(task.filter { keys.contains($0.key) })
        }
        do { try await context.cache?.save(.tasks, projection: .array(safe)) }
        catch { if !Task.isCancelled { notice = "Could not refresh the saved task snapshot." } }
    }

    private func readSavedTasks() async {
        if context.fence == nil {
            savedTasks = (try? await context.cache?.saved(.tasks))?.array ?? []
        }
        agentIDs = await context.workspaceAgents()
        pendingRows = (try? await context.pendingEdits?.list().filter { $0.state != .applied }) ?? []
    }

    @ViewBuilder private func taskDetail(_ task: JSONValue, runs: [JSONValue], id: String) -> some View {
        let status = task["status"]?.string ?? ""
        let pending = pendingRows.first { $0.target == .task(id) }
        Text(task["title"]?.string ?? id).font(.headline)
        PendingEditField(context: context, target: .task(id), field: "title", row: pending)
        Text(task["instructions"]?.string ?? "").textSelection(.enabled)
        PendingEditField(context: context, target: .task(id), field: "instructions", row: pending)
        LabeledContent("Status", value: status)
        let agent = task["assigned_agent"]?.string
        LabeledContent("Agent", value: agent.map { context.fence == nil && !agentIDs.contains($0) ? "\($0) (not in saved catalog)" : $0 } ?? "Unassigned")
        LabeledContent("Dependencies", value: task["dependencies"]?.array?.compactMap(\.string).joined(separator: ", ") ?? "None")
        LabeledContent("Authority", value: task["authority"]?["autonomy_mode"]?.string ?? "Not specified")
        ForEach(Array(runs.enumerated()), id: \.offset) { _, run in
            LabeledContent(run["run_id"]?.string ?? "Attempt", value: run["status"]?.string ?? "Unknown")
        }
        if let plan = task["plan_id"]?.string, allowed(TaskRPC.plan) {
            Button("View Plan") { planInput = plan; planID = plan; tab = "Plans" }
        }
        if let session = task["session_id"]?.string, allowed(TaskRPC.board) {
            Button("View Board") { boardInput = session; boardSession = session; tab = "Boards" }
        }
        if let session = task["session_id"]?.string, context.availability(.feature_subagent_read) == .available {
            Button("View Subagents") { subagentSession = session; tab = "Subagents" }
        }
        if allowed(TaskRPC.update) || offlineEditing, task["current_run_id"]?.string?.isEmpty != false, ["pending", "planned", "ready", "blocked"].contains(status) {
            Button("Edit Task…") { editor = .init(task: task) }.disabled(busy)
        }
        if allowed(TaskRPC.resume), ["pending", "planned", "ready", "blocked", "failed"].contains(status) {
            Button("Resume Task") { Task { await perform(TaskRPC.resume, ["task_id": .string(id)]) } }.disabled(busy)
        }
        if allowed(TaskRPC.cancel), !["completed", "cancelled"].contains(status) {
            Button("Cancel Task…", role: .destructive) { cancelID = id }.disabled(busy)
        }
    }

    private var plans: some View {
        Section("Plan") {
            if allowed(TaskRPC.plan) {
                TextField("Plan ID", text: $planInput)
                Button("Open Plan") { planID = planInput.trimmingCharacters(in: .whitespacesAndNewlines) }
                if !planID.isEmpty {
                    SurfaceRead(context, TaskRPC.plan, revision: context.taskRevision,
                                params: ["plan_id": .string(planID)], decode: { $0 }) { result in
                        if let plan = result["plan"], plan["plan_id"]?.string == planID {
                            Text(plan["title"]?.string ?? planID).font(.headline)
                            Text(plan["status"]?.string ?? "Unknown")
                            ForEach(Array((plan["steps"]?.array ?? []).enumerated()), id: \.offset) { _, step in
                                Text(step["title"]?.string ?? "Step")
                            }
                            let decisions = result["approvals"]?.array?.compactMap { $0["decision"]?.string } ?? []
                            LabeledContent("Decisions", value: decisions.isEmpty ? "No decisions recorded" : decisions.joined(separator: ", "))
                        }
                    }.id(planID)
                }
            } else { Text("Plans are unavailable on this connection.") }
        }
    }

    private var boards: some View {
        Section("Board") {
            if allowed(TaskRPC.board) {
                TextField("Session Key", text: $boardInput)
                Button("Open Board") { boardSession = boardInput.trimmingCharacters(in: .whitespacesAndNewlines) }
                if !boardSession.isEmpty {
                    SurfaceRead(context, TaskRPC.board, revision: context.boardRevision,
                                params: ["sessionKey": .string(boardSession)], decode: { reply in
                        guard reply["sessionKey"]?.string == boardSession else { throw GatewayFailure.protocolViolation }
                        return (reply["widgets"]?.array ?? []).compactMap(BoardCard.init)
                    }) { cards in
                        if cards.isEmpty { Text("No widgets") }
                        ForEach(cards, id: \.id) { card in
                            GroupBox(card.title) {
                                if let widget = card.native {
                                    NativeBoardCard(context: context, session: boardSession, widget: widget)
                                } else if let id = card.canvasID {
                                    CanvasDocument(context: context, id: id)
                                } else if let widget = card.html {
                                    NativeBoardCard(context: context, session: boardSession, widget: widget)
                                    BoardHTMLDocument(context: context, widget: widget).id(widget["viewTicket"]?.string)
                                } else {
                                    Text(card.subtitle).frame(maxWidth: .infinity, alignment: .leading)
                                }
                            }
                        }
                    }.id(BoardSelection(session: boardSession, revision: context.boardRevision))
                }
            } else { Text("Boards are unavailable on this connection.") }
        }
    }

    private var suggestions: some View {
        Section("Suggestions") {
            SurfaceRead(context, TaskRPC.suggestions, revision: context.suggestionRevision + revision,
                        decode: { $0["suggestions"]?.array ?? [] }) { rows in
                if rows.isEmpty { Text("No suggestions") }
                ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                    if let id = row["id"]?.string {
                        VStack(alignment: .leading) {
                            Text(row["title"]?.string ?? id).font(.headline)
                            Text(row["tldr"]?.string ?? "")
                            HStack {
                                if allowed(TaskRPC.accept) { Button("Accept") { Task { await perform(TaskRPC.accept, ["taskId": .string(id)]) } } }
                                if allowed(TaskRPC.dismiss) { Button("Dismiss") { Task { await perform(TaskRPC.dismiss, ["taskId": .string(id)]) } } }
                            }.buttonStyle(.borderless).disabled(busy)
                        }
                    }
                }
            }
        }
    }

    private func allowed(_ rpc: SurfaceRPC) -> Bool { context.availability(rpc.feature) == .available }

    @MainActor private func perform(_ rpc: SurfaceRPC, _ params: [String: JSONValue]) async {
        guard !busy, let fence = context.fence, allowed(rpc) else { return }
        busy = true
        defer { busy = false }
        do {
            _ = try await context.surfaceCall(rpc, params: params, fence: fence)
            notice = ""
        } catch { if context.fence == fence { notice = errorText(error) } }
        if context.fence == fence { revision += 1 }
    }

    @MainActor private func save(_ task: JSONValue, fields: [String: JSONValue]) async {
        let fence = context.fence
        guard let id = task["task_id"]?.string, let base = task["revision"],
              !busy, allowed(TaskRPC.update) || offlineEditing else { return }
        let changes = fields.filter { task[$0.key] != $0.value }
        guard !changes.isEmpty else { return }
        if context.cache?.enabled != true {
            await perform(TaskRPC.update, ["task_id": .string(id), "expected_revision": base, "changes": .object(changes)])
            return
        }
        busy = true
        defer { busy = false }
        do {
            guard let edits = context.cache?.pendingEdits else { throw GatewayFailure.closed }
            let target = DesktopPendingEdits.Target.task(id)
            _ = try await edits.save(target: target, base: base, originals: task.object ?? [:], changes: changes, now: nowMS())
            context.pendingEditRevision += 1
            if context.fence == fence { notice = "Task edit saved for review. Nothing was submitted." }
        } catch { if context.fence == fence { notice = errorText(error) } }
        if context.fence == fence { revision += 1 }
    }
}

private struct BoardSelection: Hashable {
    let session: String
    let revision: Int
}

private struct BoardCard: Sendable {
    let id: String
    let title: String
    let subtitle: String
    let native: JSONValue?
    let canvasID: String?
    let html: JSONValue?

    init?(_ widget: JSONValue) {
        guard let id = widget["name"]?.string, let kind = widget["contentKind"]?.string else { return nil }
        self.id = id
        native = kind == "native-descriptor" && widget["nativeDescriptor"]?.object != nil ? widget : nil
        canvasID = kind == "canvas-doc" ? widget["canvasDocId"]?.string : nil
        html = kind == "html" ? widget : nil
        title = widget["title"]?.string ?? id
        switch kind {
        case "plugin": subtitle = widget["pluginKind"]?.string ?? "Plugin widget"
        case "canvas-doc": subtitle = "Canvas reference is unavailable."
        case "mcp-app": subtitle = "This MCP app widget requires a later desktop version."
        default: subtitle = "Unsupported widget."
        }
    }
}

enum NativeBoardRPC {
    static func actionParams(widget: JSONValue, action: String) -> [String: JSONValue]? {
        guard widget["grantState"]?.string == "granted",
              let ticket = widget["viewTicket"]?.string, !ticket.isEmpty,
              widget["nativeDescriptor"]?["actionVerbs"]?.array?.contains(.string(action)) == true else { return nil }
        return ["ticket": .string(ticket), "action": .string(action)]
    }

    static func bindingText(_ reply: JSONValue) throws -> String {
        guard let value = reply["result"] else { throw GatewayFailure.protocolViolation }
        if let string = value.string { return string }
        return String(decoding: try JSONEncoder().encode(value), as: UTF8.self)
    }
}

private struct NativeBoardCard: View {
    let context: DaemonContext
    let session: String
    let widget: JSONValue
    @State private var confirm = false
    @State private var busy = false
    @State private var status: String?

    private var state: String { widget["grantState"]?.string ?? "" }
    private var ticket: String? { state == "granted" ? widget["viewTicket"]?.string : nil }
    private var revoke: Bool { state == "granted" }

    var body: some View {
        let descriptor = widget["nativeDescriptor"]
        let actions = descriptor?["actionVerbs"]?.array?.compactMap(\.string) ?? []
        let bindings = descriptor?["dataBindings"]?.array?.compactMap(\.string) ?? []
        let actionAllowed = context.availability(TaskRPC.boardAction.feature) == .available
        let grantAllowed = context.availability(TaskRPC.boardGrant.feature) == .available
        let summary = (widget["declaredSummary"]?.array?.compactMap(\.string) ?? []).joined(separator: "\n")
        let revision = context.boardRevision
        VStack(alignment: .leading, spacing: 8) {
            if let description = descriptor?["description"]?.string { Text(description) }
            if let ticket {
                ForEach(bindings, id: \.self) { binding in
                    SurfaceRead(context, TaskRPC.boardData, params: ["ticket": .string(ticket), "bindingId": .string(binding)],
                                decode: NativeBoardRPC.bindingText) { value in
                        LabeledContent(binding) { Text(value).textSelection(.enabled) }
                    }.id(ticket + binding)
                }
            } else if !bindings.isEmpty || !actions.isEmpty {
                Text(state == "rejected" ? "Access was denied or revoked." : "This widget requires approval.")
            }
            if !actions.isEmpty && !actionAllowed { Text("Actions are unavailable with the current permissions or daemon.") }
            ForEach(actions, id: \.self) { action in
                let params = NativeBoardRPC.actionParams(widget: widget, action: action)
                Button(action) {
                    guard let params else { return }
                    submit(TaskRPC.boardAction, params: params, revision: revision)
                }.disabled(params == nil || !actionAllowed || busy)
            }
            if state == "pending" || revoke {
                Button(revoke ? "Revoke Access" : "Review Access") { confirm = true }
                    .disabled(!grantAllowed || busy)
                if !grantAllowed { Text("Only an operator with approval permission can change access.") }
            }
            if let status { Text(status) }
        }
        .confirmationDialog(revoke ? "Revoke widget access?" : "Allow widget access?", isPresented: $confirm, titleVisibility: .visible) {
            Button(revoke ? "Revoke Access" : "Grant Access", role: revoke ? .destructive : nil) {
                guard let name = widget["name"], let instance = widget["instanceId"],
                      let widgetRevision = widget["revision"] else { return }
                submit(TaskRPC.boardGrant, params: ["sessionKey": .string(session), "name": name,
                       "instance_id": instance, "revision": widgetRevision, "decision": .string(revoke ? "rejected" : "granted")],
                       revision: revision)
            }
            Button("Cancel", role: .cancel) {}
        } message: { Text(summary) }
    }

    private func submit(_ rpc: SurfaceRPC, params: [String: JSONValue], revision: Int) {
        guard !busy, context.boardRevision == revision, let fence = context.fence else { return }
        busy = true
        status = nil
        Task {
            defer { busy = false }
            do {
                _ = try await context.surfaceCall(rpc, params: params, fence: fence)
            } catch {
                if context.fence == fence && context.boardRevision == revision { status = errorText(error) }
            }
        }
    }
}

private struct TaskEditor: View {
    struct Model: Identifiable { let id = UUID(); let task: JSONValue? }
    @Environment(\.dismiss) private var dismiss
    @State private var title: String
    @State private var instructions: String
    @State private var saving = false
    let canSave: Bool
    let save: ([String: JSONValue]) async -> Void

    init(model: Model, canSave: Bool, save: @escaping ([String: JSONValue]) async -> Void) {
        _title = State(initialValue: model.task?["title"]?.string ?? "")
        _instructions = State(initialValue: model.task?["instructions"]?.string ?? "")
        self.canSave = canSave
        self.save = save
    }

    var body: some View {
        Form {
            TextField("Title", text: $title)
            TextField("Instructions", text: $instructions, axis: .vertical).lineLimit(4...10)
            HStack {
                Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction)
                Button("Save") {
                    saving = true
                    Task { await save(["title": .string(title), "instructions": .string(instructions)]) }
                }.keyboardShortcut(.defaultAction)
                    .disabled(!canSave || saving || title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ||
                              instructions.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }.padding().frame(minWidth: 380)
    }
}
