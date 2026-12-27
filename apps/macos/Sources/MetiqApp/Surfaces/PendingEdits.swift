import SwiftUI
import MetiqKit

struct PendingEditPrompt: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence
    @State private var rows: [DesktopPendingEdits.Edit] = []
    @State private var selected = Set<String>()
    @State private var visible = false
    @State private var busy = false
    @State private var actionTask: Task<Void, Never>?
    @State private var error = false

    var body: some View {
        Group {
            if !rows.isEmpty { Button("Review Pending Edits (\(rows.count))…") { visible = true } }
        }
        .task(id: context.pendingEditRevision) { await load() }
        .onDisappear { actionTask?.cancel() }
        .sheet(isPresented: $visible) {
            Form {
                Text("Review Pending Edits").font(.headline)
                Text("Nothing is submitted until Apply is chosen.")
                if error { Text("Operation not confirmed. Review the current pending edits.") }
                ForEach(rows) { row in
                    Section(row.target.resource) {
                        if row.state == .draft {
                            Toggle("Select Draft", isOn: Binding(get: { selected.contains(row.id) }, set: {
                                if $0 { selected.insert(row.id) } else { selected.remove(row.id) }
                            })).disabled(busy || !canApply(row))
                        }
                        ForEach(row.assignments.keys.sorted(), id: \.self) { field in
                            LabeledContent(field, value: pendingValue(row.assignments[field]))
                        }
                        if row.state == .conflict || row.failureCode == "schema_changed" {
                            PendingEditConflict(context: context, fence: fence, row: row).id(row.id + row.state.rawValue)
                        } else if row.state != .draft { Text("Status: \(row.state.rawValue)") }
                        Button("Discard Draft", role: .destructive) {
                            run { try await $0.discardFields(Set(row.assignments.keys), from: row, now: nowMS()) }
                        }.disabled(busy || row.state == .submitting)
                    }
                }
                HStack {
                    Button("Close") { visible = false }.keyboardShortcut(.cancelAction)
                    Button("Apply Selected") { apply(rows.filter { selected.contains($0.id) }) }
                        .disabled(busy || !rows.contains { selected.contains($0.id) && canApply($0) })
                    Button("Apply All Ready Drafts") { apply(rows) }.disabled(busy || !rows.contains(where: canApply))
                }
            }.padding().frame(minWidth: 520, minHeight: 300)
        }
    }

    private func canApply(_ row: DesktopPendingEdits.Edit) -> Bool {
        row.state == .draft && context.availability(row.target == .config ? SettingsRPC.patch.feature : TaskRPC.update.feature) == .available
    }

    private var rpc: DesktopPendingEdits.RPC {
        { method, params in try await context.pendingEditRPC(method, params: params, fence: fence) }
    }

    private func load() async {
        guard context.fence == fence, let edits = context.pendingEditsForReview else { rows = []; visible = false; return }
        do {
            let saved = try await edits.reviewOnConnect(now: nowMS(), rpc: rpc)
            guard !Task.isCancelled, context.fence == fence else { return }
            rows = saved; selected = []
            if context.claimPendingReview(fence: fence, hasRows: !saved.isEmpty) { visible = true }
        } catch {
            if !Task.isCancelled, context.fence == fence { self.error = true }
        }
    }

    private func apply(_ proposed: [DesktopPendingEdits.Edit]) {
        let ready = proposed.filter(canApply)
        run { edits in
            for row in ready {
                guard !Task.isCancelled, context.fence == fence else { return }
                let result = try await edits.submit(row.target, reviewed: row, now: nowMS(), rpc: rpc)
                if result.restartPending { context.configRestartPending = true }
                if result.state == .applied { context.pendingEditApplied(row.target) }
            }
        }
    }

    private func run(_ action: @escaping @MainActor (DesktopPendingEdits) async throws -> Void) {
        guard !busy, context.fence == fence, let edits = context.pendingEditsForReview else { return }
        busy = true; error = false
        actionTask = Task {
            defer { busy = false; context.pendingEditRevision += 1 }
            do { try await action(edits) } catch { self.error = true }
        }
    }
}

struct PendingEditField: View {
    let context: DaemonContext
    let target: DesktopPendingEdits.Target
    let field: String
    let row: DesktopPendingEdits.Edit?
    @State private var error = false

    var body: some View {
        if let row, let value = row.assignments[field] {
            LabeledContent("Pending \(field)", value: pendingValue(value))
            Button("Discard Pending \(field)", role: .destructive) {
                Task {
                    do {
                        guard let edits = context.pendingEdits else { return }
                        try await edits.discardFields([field], from: row, now: nowMS())
                        context.pendingEditRevision += 1
                    } catch { self.error = true }
                }
            }.disabled(row.state == .submitting)
            if error { Text("The pending edit could not be discarded.") }
        }
    }
}

private func pendingValue(_ value: JSONValue?) -> String {
    guard let value else { return "Unavailable" }
    if let text = value.string { return text }
    return (try? JSONEncoder().encode(value)).map { String(decoding: $0, as: UTF8.self) } ?? "Unavailable"
}

private struct PendingEditConflict: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence
    let row: DesktopPendingEdits.Edit
    @State private var base: JSONValue?
    @State private var values: [String: JSONValue] = [:]
    @State private var choices: [String: Bool] = [:]
    @State private var error = false
    @State private var busy = false

    var body: some View {
        if row.state == .conflict { Text("The daemon changed since this draft was saved.") }
        else { Text("The schema changed. Unavailable fields: \(row.body["invalid_fields"]?.array?.compactMap(\.string).joined(separator: ", ") ?? "")") }
        if error { Text("Could not review current values.") }
        if base != nil {
            ForEach(row.assignments.keys.sorted(), id: \.self) { field in
                LabeledContent("Original \(field)", value: pendingValue(row.body["originals"]?[field]))
                LabeledContent("Draft \(field)", value: pendingValue(row.assignments[field]))
                LabeledContent("Current \(field)", value: pendingValue(values[field]))
                Picker("Resolve \(field)", selection: Binding(get: { choices[field] }, set: { choices[field] = $0 })) {
                    Text("Choose…").tag(nil as Bool?)
                    Text("Keep Current").tag(false as Bool?)
                    Text("Use Draft").tag(true as Bool?)
                }
            }
            Button("Review and Rebase Draft") {
                guard !busy, context.fence == fence, let base, let edits = context.pendingEdits else { return }
                busy = true
                Task {
                    defer { busy = false }
                    do {
                        try await edits.revise(row, base: base, current: values, keep: Set(choices.filter(\.value).keys), now: nowMS())
                        context.pendingEditRevision += 1
                    } catch { self.error = true }
                }
            }.disabled(busy || choices.count != row.assignments.count)
        }
        Color.clear.frame(height: 0).task {
            do {
                let fresh = try await DesktopPendingEdits.current(row.target) { method, params in
                    try await context.pendingEditRPC(method, params: params, fence: fence)
                }
                base = fresh.0; values = fresh.1
            } catch { self.error = true }
        }
    }
}
