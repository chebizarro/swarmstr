import SwiftUI
import MetiqKit

enum TenancyRPC {
    static let selfProfile = SurfaceRPC(.feature_user_badge, .method_users_self)
    static let users = SurfaceRPC(.feature_user_roles, .method_users_list)
    static let role = SurfaceRPC(.feature_user_roles, .method_users_setRole)
    static let agents = SurfaceRPC(.feature_agents_read, .method_agents_list)
    static let create = SurfaceRPC(.feature_agent_session_picker, .method_sessions_create)

    static func name(_ profile: JSONValue) -> String? {
        guard let id = profile["id"]?.string, !id.isEmpty else { return nil }
        return profile["displayName"]?.string ?? id
    }
}

struct TenancySection: View {
    let context: DaemonContext
    @State private var revision = 0
    @State private var roleName = ""
    @State private var editing: SurfaceRow?
    @State private var saving = false
    @State private var status: String?

    var body: some View {
        Section("Daemon Identity") {
            SurfaceRead(context, TenancyRPC.selfProfile, decode: { result in
                guard let profile = result["profile"], let name = TenancyRPC.name(profile) else {
                    throw GatewayFailure.protocolViolation
                }
                return [name, profile["role"]?.string].compactMap { $0 }.joined(separator: " · ")
            }) { badge in
                LabeledContent("Signed In As", value: badge)
                LabeledContent("Effective Scopes", value: context.grant?.scopes.sorted().joined(separator: ", ") ?? "")
            }
        }
        if context.grant?.scopes.contains("operator.admin") == true {
            Section("Users and Roles") {
                Text("Roles limit permissions. Use separate daemons and state directories to isolate mutually untrusted users.")
                SurfaceRead(context, TenancyRPC.users, revision: revision, decode: {
                    try surfaceRows($0, key: "profiles", id: "id") { profile in
                        TenancyRPC.name(profile).map { $0 + " · " + (profile["role"]?.string ?? "No Role") }
                    }
                }) { rows in
                    if rows.isEmpty { Text("No Users") }
                    ForEach(rows) { row in
                        LabeledContent(row.detail) {
                            Button("Edit Role…") { roleName = ""; editing = row }.disabled(saving)
                        }
                    }
                }.disabled(saving)
                if saving { ProgressView() }
                if let status { Text(status) }
            }
            .alert("Set User Role", isPresented: Binding(get: { editing != nil }, set: { if !$0 { editing = nil } }),
                   presenting: editing) { row in
                TextField("Configured role name", text: $roleName)
                Button("Save") { save(row, role: wireTrim(roleName)) }.disabled(wireTrim(roleName).isEmpty)
                Button("Clear Role", role: .destructive) { save(row, role: nil) }
                Button("Cancel", role: .cancel) {}
            } message: { row in
                Text("Change the role for \(row.detail). Clearing a role can revoke access when role enforcement is enabled.")
            }
        }
    }

    private func save(_ row: SurfaceRow, role: String?) {
        guard !saving, let fence = context.fence else { return }
        saving = true
        status = nil
        context.launch {
            defer { saving = false; revision += 1 }
            do {
                let result = try await context.surfaceCall(TenancyRPC.role,
                    params: ["profileId": .string(row.id), "role": role.map(JSONValue.string) ?? .null], fence: fence)
                guard result["profile"]?["id"]?.string == row.id else { throw GatewayFailure.protocolViolation }
                status = "Role saved."
            } catch { status = errorText(error) }
        }
    }
}

struct AgentSessionPicker: View {
    let workspace: WorkspaceState
    let context: DaemonContext
    @State private var filter = ""
    @State private var creating = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading) {
            SurfaceRead(context, TenancyRPC.agents, decode: {
                try surfaceRows($0, key: "agents", id: "agent_id") { $0["name"]?.string ?? $0["agent_id"]?.string }
            }) { agents in
                TextField("Filter agents", text: $filter)
                let filtered = agents.filter { filter.isEmpty || $0.id.localizedStandardContains(filter) || $0.detail.localizedStandardContains(filter) }
                Picker("Agent for New Session", selection: Binding(get: { filtered.contains { $0.id == workspace.agent } ? workspace.agent : nil }, set: {
                    workspace.selectAgent($0)
                })) {
                    Text("Select an Agent").tag(String?.none)
                    ForEach(filtered) { Text($0.detail).tag(Optional($0.id)) }
                }
                Button("Create Session") { create() }
                    .disabled(creating || !workspace.allows(.feature_agent_session_picker) || !filtered.contains { $0.id == workspace.agent })
                if filtered.isEmpty { Text("No Matching Agents") }
                if let error { Text(error) }
            }
        }.padding().frame(width: 320)
    }

    private func create() {
        guard let origin = workspace.fence, let agent = workspace.agent, !creating else { return }
        creating = true
        error = nil
        context.launch {
            defer { creating = false }
            do { try await workspace.createSession(agent: agent, origin: origin) }
            catch { self.error = errorText(error) }
        }
    }
}
