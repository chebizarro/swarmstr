import SwiftUI
import MetiqKit

struct InboxExtras: View {
    let store: WorkspaceState
    let context: DaemonContext
    let fence: WorkspaceState.Fence

    private struct Request: Identifiable, Sendable {
        let id: String
        let raw: JSONValue
    }

    var body: some View {
        inbox(plugin: true)
        inbox(plugin: false)
    }

    private func inbox(plugin: Bool) -> some View {
        let revision = context.inboxRevision
        let feature: DesktopContract.Feature = plugin ? .feature_plugin_approvals : .feature_operator_input
        let rpc = SurfaceRPC(feature, plugin ? .method_plugin_approval_list : .method_operator_input_list)
        return Group {
            if store.allows(feature) {
                SurfaceRead(context, rpc, revision: revision, decode: { reply in
                    try rows(reply, plugin: plugin)
                }) { requests in
                    ForEach(requests) { request in
                        if plugin || store.session == nil || request.raw["sessionKey"]?.string == nil || request.raw["sessionKey"]?.string == store.session {
                            ExtraPrompt(raw: request.raw, plugin: plugin) { action, content in
                                try await resolve(request, action: action, content: content, list: rpc, plugin: plugin)
                            }
                        }
                    }
                }
            }
        }
    }

    private func rows(_ reply: JSONValue, plugin: Bool) throws -> [Request] {
        guard let entries = reply[plugin ? "approvals" : "pending"]?.array else { throw GatewayFailure.protocolViolation }
        let now = Int64(Date().timeIntervalSince1970 * 1000)
        let valid: [Request] = entries.compactMap { row in
            guard let id = row["id"]?.string, !id.isEmpty, row["expiresAtMs"]?.integer ?? 0 > now,
                  !plugin || row["status"]?.string == "pending" else { return nil }
            return Request(id: id, raw: row)
        }
        let counts = Dictionary(grouping: valid, by: \.id)
        return valid.filter { counts[$0.id]?.count == 1 }
    }

    private func resolve(_ request: Request, action: String, content: [String: JSONValue]?, list: SurfaceRPC,
                         plugin: Bool) async throws {
        guard store.matches(fence) else { throw GatewayFailure.closed }
        let latest = try await context.surfaceCall(list, params: [:], fence: fence.connection)
        guard store.matches(fence),
              try rows(latest, plugin: plugin).contains(where: { $0.id == request.id && $0.raw == request.raw }) else {
            throw GatewayFailure.closed
        }
        let rpc = SurfaceRPC(list.feature, plugin ? .method_plugin_approval_resolve : .method_operator_input_resolve)
        var params: [String: JSONValue] = ["id": .string(request.id), plugin ? "decision" : "action": .string(action)]
        if !plugin, let content { params["content"] = .object(content) }
        let result = try await context.surfaceCall(rpc, params: params, fence: fence.connection)
        guard plugin ? (result["id"]?.string == request.id && result["decision"]?.string == action) : result["ok"]?.bool == true else {
            throw GatewayFailure.protocolViolation
        }
        context.invalidateInbox()
    }
}

private struct ExtraPrompt: View {
    let raw: JSONValue
    let plugin: Bool
    let decide: (String, [String: JSONValue]?) async throws -> Void
    @State private var values: [String: String] = [:]
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        let kind = raw["kind"]?.string
        let mode = raw["mode"]?.string
        let form = !plugin && kind == "mcp-elicitation" && mode == "form"
        let fields = raw["schema"]?["properties"]?.object ?? [:]
        let supported = plugin || kind == "skill-warning" || (kind == "mcp-elicitation" && (mode == "url" || form) &&
            fields.count <= 32 && fields.values.allSatisfy { ["string", "boolean", "number", "integer"].contains($0["type"]?.string ?? "") })
        GroupBox(plugin ? "Plugin Approval" : "Operator Input") {
            VStack(alignment: .leading) {
                if let name = raw["pluginId"]?.string ?? raw["server"]?.string ?? raw["target"]?.string { Text(verbatim: name) }
                if let action = raw["action"]?.string ?? raw["tool"]?.string { Text(verbatim: action) }
                if let message = raw["reason"]?.string ?? raw["message"]?.string { Text(verbatim: message) }
                if let url = raw["url"]?.string { Text(verbatim: url).textSelection(.enabled) }
                if !supported { Text("This request type is unavailable.") }
                else {
                    if form {
                        ForEach(fields.keys.sorted(), id: \.self) { field in
                            let value = Binding(get: { values[field] ?? "" }, set: { values[field] = $0 })
                            if fields[field]?["format"]?.string == "password" || fields[field]?["writeOnly"]?.bool == true {
                                SecureField(field, text: value)
                            } else { TextField(field, text: value) }
                        }
                    }
                    HStack {
                        Button(plugin ? "Approve" : "Accept") { act(plugin ? "approve" : "accept", form: form, fields: fields) }
                        Button(plugin ? "Deny" : "Decline") { act(plugin ? "deny" : "decline", form: false, fields: [:]) }
                        if !plugin { Button("Cancel Request") { act("cancel", form: false, fields: [:]) } }
                    }.disabled(busy)
                }
                if let error { Text(error).foregroundStyle(.secondary) }
            }.frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private func act(_ action: String, form: Bool, fields: [String: JSONValue]) {
        guard !busy else { return }
        var content: [String: JSONValue] = [:]
        if form && action == "accept" {
            let required = Set(raw["schema"]?["required"]?.array?.compactMap(\.string) ?? [])
            for key in fields.keys {
                let value = values[key] ?? ""
                let type = fields[key]?["type"]?.string
                guard !value.isEmpty || (type == "string" && required.contains(key)) else { continue }
                switch type {
                case "integer": if let n = Int64(value) { content[key] = .integer(n) }
                case "number": if let n = Double(value), n.isFinite { content[key] = .floating(n) }
                case "boolean": if value == "true" || value == "false" { content[key] = .bool(value == "true") }
                default: content[key] = .string(value)
                }
                if content[key] == nil { error = "Enter a valid value for \(key)."; return }
            }
        }
        busy = true
        error = nil
        Task {
            defer { values = [:]; busy = false }
            do { try await decide(action, form && action == "accept" ? content : nil) }
            catch { self.error = errorText(error) }
        }
    }
}
