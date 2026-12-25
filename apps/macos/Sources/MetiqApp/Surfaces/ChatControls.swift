import SwiftUI
import MetiqKit

struct ChatControls: View {
    let store: WorkspaceState
    @State private var presented = false

    var body: some View {
        if let context = store.context, let fence = store.fence, let session = store.session,
           store.allows(.feature_mcp_app_read) {
            McpAppsSurface(context: context, fence: fence.connection, session: session).id(fence)
        }
        if store.allows(.feature_session_controls), let fence = store.fence, let session = store.session, let context = store.context {
            Button("Model and Thinking…") { presented = true }
                .sheet(isPresented: $presented) {
                    ChatOverrides(store: store, context: context, fence: fence, session: session)
                }
                .onChange(of: fence) { presented = false }
        }
    }
}

private struct ChatOverrides: View {
    let store: WorkspaceState
    let context: DaemonContext
    let fence: WorkspaceState.Fence
    let session: String
    @State private var model: String?
    @State private var thinking: String?
    @State private var busy = false
    @State private var status: String?
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        Form {
            Text("Changes apply to future turns in \(session).")
            SurfaceRead(context, SurfaceRPC(.feature_session_controls, .method_models_list), decode: {
                try surfaceRows($0, key: "models", id: "id") { $0["id"]?.string }
            }) { rows in
                Picker("Model", selection: $model) {
                    Text("Keep current setting").tag(nil as String?)
                    Text("Use agent default").tag(Optional(""))
                    ForEach(rows) { row in Text(verbatim: row.detail).tag(Optional(row.id)) }
                }
            }
            Picker("Thinking", selection: $thinking) {
                Text("Keep current setting").tag(nil as String?)
                ForEach(["inherit", "off", "minimal", "low", "medium", "high", "xhigh", "max", "adaptive"], id: \.self) {
                    Text($0.capitalized).tag(Optional($0))
                }
            }
            if let status { Text(status) }
            HStack {
                Button("Close") { dismiss() }
                Button("Apply to Session") { Task { await apply() } }
                    .disabled(busy || (model == nil && thinking == nil) || !store.matches(fence))
            }
        }.formStyle(.grouped).frame(minWidth: 420, minHeight: 260)
    }

    private func apply() async {
        guard store.matches(fence), !busy else { return }
        var patch = [String: JSONValue]()
        if let model { patch["model"] = .string(model) }
        if let thinking { patch["thinking_level"] = .string(thinking) }
        guard !patch.isEmpty else { return }
        busy = true
        defer { busy = false }
        do {
            let reply = try await context.surfaceCall(SurfaceRPC(.feature_session_controls, .method_sessions_patch),
                params: ["key": .string(session), "meta": .object(patch)], fence: fence.connection)
            guard store.matches(fence) else { return }
            guard reply["ok"]?.bool == true, reply["session"]?["session_id"]?.string == session else { throw GatewayFailure.protocolViolation }
            store.refreshHistory()
            status = "Session settings saved"
        } catch {
            if store.matches(fence) { status = errorText(error) }
        }
    }
}
