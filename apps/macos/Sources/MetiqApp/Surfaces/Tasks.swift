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
            default: tasks
            }
        }
        .formStyle(.grouped)
        .sheet(item: $editor) { model in
            TaskEditor(model: model, canSave: allowed(model.task == nil ? TaskRPC.create : TaskRPC.update)) { fields in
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
                    try surfaceRows(reply, key: "tasks", id: "task_id") { $0["title"]?.string }
                }) { rows in
                    let byID = Dictionary(uniqueKeysWithValues: rows.map { ($0.id, $0) })
                    ForEach(order.ids.compactMap { byID[$0] }) { row in
                        HStack {
                            Button(row.detail) { selected = row.id }.buttonStyle(.borderless)
                            Spacer()
                            if context.availability(.feature_task_order) == .available {
                                Button { context.taskVisualOrder.move(row.id, by: -1) } label: { Image(systemName: "arrow.up") }
                                    .accessibilityLabel("Move \(row.detail) up").disabled(order.ids.first == row.id)
                                Button { context.taskVisualOrder.move(row.id, by: 1) } label: { Image(systemName: "arrow.down") }
                                    .accessibilityLabel("Move \(row.detail) down").disabled(order.ids.last == row.id)
                            }
                        }
                    }
                    if rows.isEmpty { Text("No tasks") }
                    Color.clear.frame(height: 0).onChange(of: rows, initial: true) {
                        context.taskVisualOrder.reconcile(rows.map(\.id))
                        if let selected, byID[selected] == nil { self.selected = nil }
                    }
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

    @ViewBuilder private func taskDetail(_ task: JSONValue, runs: [JSONValue], id: String) -> some View {
        let status = task["status"]?.string ?? ""
        Text(task["title"]?.string ?? id).font(.headline)
        Text(task["instructions"]?.string ?? "").textSelection(.enabled)
        LabeledContent("Status", value: status)
        LabeledContent("Agent", value: task["assigned_agent"]?.string ?? "Unassigned")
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
        if allowed(TaskRPC.update), task["current_run_id"]?.string?.isEmpty != false, ["pending", "planned", "ready", "blocked"].contains(status) {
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
                            GroupBox(card.title) { Text(card.subtitle).frame(maxWidth: .infinity, alignment: .leading) }
                        }
                    }.id(boardSession)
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
        guard let id = task["task_id"]?.string, let base = task["revision"], let fence = context.fence,
              !busy, allowed(TaskRPC.update) else { return }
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
            let draft = try await edits.save(target: target, base: base, originals: task.object ?? [:], changes: changes, now: nowMS())
            guard context.fence == fence else { return }
            let outcome = try await edits.submit(target, reviewed: draft, now: nowMS()) { method, params in
                guard method == TaskRPC.update.method.rawValue, let params = params.object else { throw GatewayFailure.unsupported }
                return try await context.surfaceCall(TaskRPC.update, params: params, fence: fence, preserveRejection: true)
            }
            if context.fence == fence { notice = outcome.state == .applied ? "" : "Task edit: \(outcome.state.rawValue)." }
        } catch { if context.fence == fence { notice = errorText(error) } }
        if context.fence == fence { revision += 1 }
    }
}

private struct BoardCard: Sendable {
    let id: String
    let title: String
    let subtitle: String

    init?(_ widget: JSONValue) {
        guard let id = widget["name"]?.string, let kind = widget["contentKind"]?.string else { return nil }
        self.id = id
        title = widget["title"]?.string ?? id
        switch kind {
        case "plugin": subtitle = widget["pluginKind"]?.string ?? "Plugin widget"
        case "html", "mcp-app", "canvas-doc": subtitle = "This \(kind) widget requires a later desktop version."
        default: subtitle = "Unsupported widget."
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
