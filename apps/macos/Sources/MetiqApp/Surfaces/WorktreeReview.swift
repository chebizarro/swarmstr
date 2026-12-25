import SwiftUI
import MetiqKit

/// The review RPC catalog intentionally contains no worktree lifecycle methods.
enum WorktreeReview {
    static let status = SurfaceRPC(.feature_worktree_review, .method_worktrees_status)
    static let diff = SurfaceRPC(.feature_worktree_review, .method_worktrees_diff)
    static let reads = [status, diff]

    static func highlight(_ patch: String) -> AttributedString {
        var output = AttributedString()
        for line in patch.split(separator: "\n", omittingEmptySubsequences: false).enumerated() {
            if line.offset > 0 { output += AttributedString("\n") }
            var span = AttributedString(String(line.element))
            if line.element.hasPrefix("@@") || line.element.hasPrefix("+++ ") || line.element.hasPrefix("--- ") {
                span.font = .system(.body, design: .monospaced).bold()
            } else if line.element.hasPrefix("+") { span.foregroundColor = .green }
            else if line.element.hasPrefix("-") { span.foregroundColor = .red }
            output += span
        }
        return output
    }
}

struct ManagedWorktrees: View {
    let context: DaemonContext
    @State private var selected: String?
    @State private var revision = 0
    @State private var repo = ""
    @State private var name = ""
    @State private var base = ""
    @State private var restoreID = ""
    @State private var receipt = ""
    @State private var pending: Action?
    @State private var busy = false

    private struct Action: Identifiable {
        let id = UUID()
        let title: String
        let detail: String
        let method: DesktopContract.Method
        let params: [String: JSONValue]
        let fence: DaemonContext.Fence
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                if context.availability(.feature_worktree_manage) == .available {
                    adminControls
                }
                if !receipt.isEmpty { Text(verbatim: receipt).textSelection(.enabled) }
                SurfaceRead(context, SurfaceRPC(.feature_worktree_list, .method_worktrees_list), revision: revision, decode: {
                    try surfaceRows($0, key: "worktrees", id: "id") { tree in
                        guard let branch = tree["branch"]?.string, let base = tree["baseRef"]?.string else { return nil }
                        return "\(tree["name"]?.string ?? branch) · \(branch) · Base: \(base)"
                    }
                }) { rows in
                    if rows.isEmpty { Text("No managed worktrees.") }
                    ForEach(rows) { row in
                        HStack {
                            if context.availability(.feature_worktree_review) == .available {
                                Button { selected = row.id } label: { Text(verbatim: row.detail) }
                            } else { Text(verbatim: row.detail) }
                            if context.availability(.feature_worktree_manage) == .available {
                                Button("Remove…", role: .destructive) {
                                    confirm("Remove Worktree?", "\(row.detail)\n\(row.id)\nUncommitted changes may prevent removal.", .method_worktrees_remove, ["id": .string(row.id)])
                                }.disabled(busy)
                            }
                        }
                    }
                    if let selected, rows.contains(where: { $0.id == selected }), let fence = context.fence,
                       context.availability(.feature_worktree_review) == .available {
                        Divider()
                        ReviewPane(context: context, fence: fence, id: selected).id(selected)
                    }
                }
            }.frame(maxWidth: .infinity, alignment: .leading).padding()
        }
        .onChange(of: context.fence) {
            pending = nil; selected = nil; restoreID = ""; receipt = ""; busy = false
            repo = ""; name = ""; base = ""
        }
        .confirmationDialog(pending?.title ?? "Confirm Worktree Action", isPresented: Binding(
            get: { pending != nil }, set: { if !$0 { pending = nil } }), titleVisibility: .visible, presenting: pending) { action in
            Button("Confirm", role: action.method == .method_worktrees_remove || action.method == .method_worktrees_gc ? .destructive : nil) {
                Task { await perform(action) }
            }
            Button("Cancel", role: .cancel) {}
        } message: { action in Text(verbatim: "\(context.profile.endpoint)\n\(action.detail)") }
    }

    private var adminControls: some View {
        GroupBox("Worktree Administration") {
            VStack(alignment: .leading) {
                TextField("Repository Path on Daemon", text: $repo)
                TextField("Name (Optional)", text: $name)
                TextField("Base Ref (Optional)", text: $base)
                Button("Create…") {
                    confirm("Create Worktree?", "Repository: \(repo)\nName: \(name.isEmpty ? "Automatic" : name)\nBase: \(base.isEmpty ? "HEAD" : base)", .method_worktrees_create,
                            ["repoRoot": .string(repo), "name": .string(name), "baseRef": .string(base)])
                }.disabled(busy || wireTrim(repo).isEmpty)
                TextField("Removed Worktree ID", text: $restoreID)
                HStack {
                    Button("Restore…") {
                        confirm("Restore Worktree?", restoreID, .method_worktrees_restore, ["id": .string(restoreID)])
                    }.disabled(busy || wireTrim(restoreID).isEmpty)
                    Button("Garbage Collect…") {
                        confirm("Garbage Collect Worktrees?", "Removed entries will no longer be available for restore.", .method_worktrees_gc, [:])
                    }.disabled(busy)
                }
            }.padding(4)
        }
    }

    private func confirm(_ title: String, _ detail: String, _ method: DesktopContract.Method, _ params: [String: JSONValue]) {
        guard let fence = context.fence, !busy else { return }
        pending = Action(title: title, detail: detail, method: method, params: params, fence: fence)
    }

    private func perform(_ action: Action) async {
        guard !busy, context.fence == action.fence else { return }
        busy = true
        defer { if context.fence == action.fence { busy = false } }
        do {
            let reply = try await context.surfaceCall(SurfaceRPC(.feature_worktree_manage, action.method), params: action.params, fence: action.fence)
            switch action.method {
            case .method_worktrees_remove:
                guard reply["removed"]?.bool == true, let id = action.params["id"]?.string else { throw GatewayFailure.protocolViolation }
                restoreID = id
                receipt = "Removed \(id). " + (reply["snapshotError"]?.string.map { "Snapshot failed: \($0)" }
                    ?? reply["snapshotRef"]?.string.map { "Snapshot: \($0)" } ?? "No snapshot returned.")
            case .method_worktrees_gc:
                guard let removed = reply["removed"]?.array else { throw GatewayFailure.protocolViolation }
                receipt = "Garbage collection removed \(removed.count) entries."
                if removed.contains(.string(restoreID)) { restoreID = "" }
            default:
                guard let id = reply["id"]?.string else { throw GatewayFailure.protocolViolation }
                receipt = action.method == .method_worktrees_create ? "Created \(id)." : "Restored \(id)."
            }
            selected = nil
            revision += 1
        } catch { if context.fence == action.fence { receipt = errorText(error) } }
    }
}

private struct ReviewPane: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence
    let id: String
    @State private var status: JSONValue?
    @State private var states: [JSONValue] = []
    @State private var statusCursor: String?
    @State private var statusFailure = ""
    @State private var statusBusy = false
    @State private var patches: [JSONValue] = []
    @State private var cursor: String?
    @State private var failure = ""
    @State private var busy = false

    var body: some View {
        VStack(alignment: .leading) {
            if let status {
                Text("\(status["branch"]?.string ?? "") · Ahead \(status["ahead"]?.integer ?? 0) · Behind \(status["behind"]?.integer ?? 0)")
                if states.isEmpty && statusCursor == nil { Text("No uncommitted changes.") }
                ForEach(Array(states.enumerated()), id: \.offset) { _, file in
                    Text(verbatim: "\(file["index"]?.string ?? "")\(file["worktree"]?.string ?? "")  \(file["path"]?.string ?? "")")
                }
            }
            if !statusFailure.isEmpty { Text(statusFailure) }
            if statusBusy { ProgressView() }
            if let statusCursor {
                Button("Load More Status Files") { Task { await loadStatus(statusCursor) } }.disabled(statusBusy)
            } else if status == nil && !statusFailure.isEmpty {
                Button("Reload Status") { Task { await loadStatus(nil) } }.disabled(statusBusy)
            }
            Text("Unified Diff").font(.headline)
            if !failure.isEmpty { Text(failure) }
            if busy { ProgressView() }
            ForEach(Array(patches.enumerated()), id: \.offset) { _, file in
                let path = file["path"]?.string ?? ""
                let note = file["binary"]?.bool == true ? " (Binary; patch omitted)" : file["truncated"]?.bool == true ? " (Truncated)" : ""
                DisclosureGroup {
                    if let patch = file["patch"]?.string, !patch.isEmpty {
                        ScrollView(.horizontal) { Text(WorktreeReview.highlight(patch)).font(.system(.body, design: .monospaced)).textSelection(.enabled) }
                    }
                } label: { Text(verbatim: path + note) }
            }
            if let cursor { Button("Load More Diff Files") { Task { await load(cursor) } }.disabled(busy) }
            if patches.isEmpty && !busy && failure.isEmpty { Text("No diff files.") }
            if patches.isEmpty && !busy && !failure.isEmpty { Button("Reload Diff") { Task { await load(nil) } } }
        }.task { await load(nil) }
         .task { await loadStatus(nil) }
    }

    private func loadStatus(_ start: String?) async {
        guard !statusBusy, context.fence == fence else { return }
        statusBusy = true; statusFailure = ""
        defer { statusBusy = false }
        do {
            var params: [String: JSONValue] = ["id": .string(id)]
            if let start { params["cursor"] = .string(start) }
            let page = try await context.surfaceCall(WorktreeReview.status, params: params, fence: fence)
            guard !Task.isCancelled, let files = page["files"]?.array else { throw GatewayFailure.protocolViolation }
            let next = page["cursor"]?.string
            guard (next != nil) == (page["truncated"]?.bool == true),
                  next == nil || (next != "" && next != start) else { throw GatewayFailure.protocolViolation }
            if start == nil { status = page; states = files } else { states += files }
            statusCursor = next
        } catch { if !Task.isCancelled { statusFailure = errorText(error) } }
    }

    private func load(_ start: String?) async {
        guard !busy, context.fence == fence else { return }
        busy = true; failure = ""
        defer { busy = false }
        do {
            var params: [String: JSONValue] = ["id": .string(id)]
            if let start { params["cursor"] = .string(start) }
            let page = try await context.surfaceCall(WorktreeReview.diff, params: params, fence: fence)
            guard !Task.isCancelled, let files = page["files"]?.array else { throw GatewayFailure.protocolViolation }
            let next = page["cursor"]?.string
            guard next == nil || next != start else { throw GatewayFailure.protocolViolation }
            if start == nil { patches = files } else { patches += files }
            cursor = next
        } catch { if !Task.isCancelled { failure = errorText(error) } }
    }
}
