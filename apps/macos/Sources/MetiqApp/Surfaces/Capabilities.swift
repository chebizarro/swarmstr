import MetiqKit
import SwiftUI
import UniformTypeIdentifiers

enum CapabilityData {
    static func cancelAuthorizationParams(_ row: JSONValue) -> [String: JSONValue]? {
        guard row["flowState"]?.string == "pending",
              let name = row["serverName"]?.string, !name.isEmpty,
              let flow = row["flowId"]?.string, !flow.isEmpty else { return nil }
        return ["server": .string(name), "flowId": .string(flow)]
    }

    static func list(_ value: JSONValue, _ key: String) throws -> [JSONValue] {
        guard let rows = value[key]?.array, rows.allSatisfy({ $0.object != nil }) else {
            throw GatewayFailure.protocolViolation
        }
        return rows
    }

    static func presentation(_ value: JSONValue) -> String? {
        switch value["presentation"]?.string ?? "" {
        case "", "card": "Card"
        case "full-bleed": "Full Bleed"
        case "frameless": "Frameless"
        default: nil
        }
    }

    static func authorizationURL(_ value: String, expected: String) -> URL? {
        func endpoint(_ raw: String) -> URLComponents? {
            guard raw.utf8.allSatisfy({ $0 > 32 && $0 < 127 && $0 != 92 }),
                  let url = URLComponents(string: raw), url.scheme?.lowercased() == "https",
                  url.user == nil, url.password == nil, let host = url.host, !host.isEmpty,
                  url.percentEncodedHost == host, url.fragment == nil else { return nil }
            return url
        }
        guard let url = endpoint(value), let descriptor = endpoint(expected),
              url.host?.lowercased() == descriptor.host?.lowercased(),
              (url.port ?? 443) == (descriptor.port ?? 443) else { return nil }
        return url.url
    }

    @MainActor static func upload(slug: String, url: URL, send: (SurfaceRPC, [String: JSONValue]) async throws -> JSONValue) async throws -> JSONValue {
        let scoped = url.startAccessingSecurityScopedResource()
        defer { if scoped { url.stopAccessingSecurityScopedResource() } }
        let file = try FileHandle(forReadingFrom: url)
        defer { try? file.close() }
        let size = try file.seekToEnd()
        guard size > 0, size <= 256 * 1024 * 1024 else { throw GatewayFailure.invalidRequest }
        try file.seek(toOffset: 0)
        let feature = DesktopContract.Feature.feature_skills_upload
        let receipt = try await send(.init(feature, .method_skills_upload_begin), [
            "kind": .string("skill-archive"), "slug": .string(slug), "sizeBytes": .integer(Int64(size))
        ])
        guard let id = receipt["uploadId"]?.string, !id.isEmpty, receipt["receivedBytes"]?.integer == 0 else {
            throw GatewayFailure.protocolViolation
        }
        var offset: UInt64 = 0
        while offset < size {
            try Task.checkCancellation()
            guard let data = try file.read(upToCount: Int(min(192 * 1024, size - offset))), !data.isEmpty else {
                throw GatewayFailure.invalidRequest
            }
            let ack = try await send(.init(feature, .method_skills_upload_chunk), [
                "uploadId": .string(id), "offset": .integer(Int64(offset)), "dataBase64": .string(data.base64EncodedString())
            ])
            offset += UInt64(data.count)
            guard ack["uploadId"]?.string == id, ack["receivedBytes"]?.integer == Int64(offset) else {
                throw GatewayFailure.protocolViolation
            }
        }
        try Task.checkCancellation()
        let result = try await send(.init(feature, .method_skills_upload_commit), ["uploadId": .string(id)])
        guard result["uploadId"]?.string == id, result["receivedBytes"]?.integer == Int64(size),
              result["verdicts"]?["blockedCount"]?.integer != nil else { throw GatewayFailure.protocolViolation }
        return result
    }
}

struct CapabilitiesSurface: View {
    let context: DaemonContext
    @State private var revision = 0
    @State private var running = false
    @State private var visible = false
    @State private var feedback = ""
    @State private var pluginQuery = ""
    @State private var skillQuery = ""
    @State private var catalogResults: [Bool: CatalogResults] = [:]
    @State private var pluginID = ""
    @State private var pluginPath = ""
    @State private var pluginGit = false
    @Environment(\.openURL) private var openURL
    @State private var slug = ""
    @State private var choosingArchive = false
    @State private var uploadFence: DaemonContext.Fence?
    @State private var uploadSlug = ""
    @State private var mcpName = ""
    @State private var mcpEndpoint = ""
    @State private var pending: Action?
    @State private var denied: Set<DesktopContract.Method> = []

    private struct CatalogResults {
        let fence: DaemonContext.Fence
        let rows: [JSONValue]
    }

    private struct Action {
        let title: String
        let rpc: SurfaceRPC
        let params: [String: JSONValue]
        let warning: String?
        let fence: DaemonContext.Fence
    }

    var body: some View {
        Form {
            if running { ProgressView() }
            if !feedback.isEmpty { Text(feedback).textSelection(.enabled) }
            plugins
            skills
            mcp
            if let fence = context.fence, context.availability(.feature_mcp_app_read) == .available {
                Section("MCP Apps") { McpAppsSurface(context: context, fence: fence).id(fence) }
            }
        }
        .formStyle(.grouped)
        .onAppear { visible = true }
        .onDisappear { visible = false }
        .confirmationDialog(pending?.title ?? "", isPresented: Binding(
            get: { pending != nil }, set: { if !$0 { pending = nil } }), titleVisibility: .visible) {
            if let pending { Button(pending.title, role: .destructive) { perform(pending) } }
            Button("Cancel", role: .cancel) {}
        } message: { Text(pending?.warning ?? "") }
        .fileImporter(isPresented: $choosingArchive, allowedContentTypes: [.zip, .gzip]) { result in
            guard let fence = uploadFence, context.fence == fence else { return }
            switch result {
            case .success(let url): upload(url, slug: uploadSlug, fence: fence)
            case .failure: feedback = "The archive could not be opened."
            }
        }
    }

    @ViewBuilder private var plugins: some View {
        Section("Plugins") {
            SurfaceRead(context, .init(.feature_plugins_read, .method_plugins_list), revision: revision,
                        decode: { try CapabilityData.list($0, "plugins") }) { rows in
                if rows.isEmpty { Text("No plugins") }
                ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                    if let id = row["id"]?.string {
                        let enabled = row["enabled"]?.bool
                        LabeledContent(row["name"]?.string ?? id, value: row["status"]?.string ?? id)
                        if let enabled {
                            button(enabled ? "Disable" : "Enable", .feature_plugins_edit, .method_plugins_setEnabled,
                                   ["pluginId": .string(id), "enabled": .bool(!enabled)],
                                   warning: enabled ? "Disabling this plugin may interrupt its tools." : nil)
                        }
                        button("Update", .feature_plugins_edit, .method_plugins_update, ["plugin_ids": .array([.string(id)])])
                        button("Remove…", .feature_plugins_edit, .method_plugins_uninstall, ["plugin_id": .string(id)],
                               warning: "The daemon can delete a local plugin source even if it reports otherwise. Back up the source before removing this plugin.")
                    }
                }
            }
            catalog(skills: false)
            TextField("Plugin ID", text: $pluginID).disabled(!allows(.feature_plugins_edit, .method_plugins_install))
            Picker("Source", selection: $pluginGit) {
                Text("Path on Daemon").tag(false)
                Text("Git Repository").tag(true)
            }.disabled(!allows(.feature_plugins_edit, .method_plugins_install))
            TextField(pluginGit ? "Repository URL" : "Plugin path on daemon", text: $pluginPath)
                .disabled(!allows(.feature_plugins_edit, .method_plugins_install))
            button("Install Plugin…", .feature_plugins_edit, .method_plugins_install, [
                "plugin_id": .string(wireTrim(pluginID)), "install": .object([
                    "source": .string(pluginGit ? "git" : "path"), (pluginGit ? "url" : "sourcePath"): .string(wireTrim(pluginPath))
                ])
            ], ready: !wireTrim(pluginID).isEmpty && !wireTrim(pluginPath).isEmpty,
               warning: "Install only plugins from a source you trust. This can replace an existing install.")
            button("Reload Plugins", .feature_plugins_edit, .method_plugins_refresh)
        }
        Section("Plugin Descriptors") {
            SurfaceRead(context, .init(.feature_plugins_read, .method_plugins_uiDescriptors), revision: revision,
                        decode: { try CapabilityData.list($0, "descriptors") }) { rows in
                if rows.isEmpty { Text("No contributed descriptors") }
                ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                    if let layout = CapabilityData.presentation(row), let id = row["id"]?.string {
                        let title = row["title"]?.string ?? id
                        let detail = row["description"]?.string ?? ""
                        switch layout {
                        case "Card": GroupBox(title) { Text(detail) }
                        case "Full Bleed": VStack(alignment: .leading) { Text(title).font(.headline); Text(detail) }
                        default: LabeledContent(title, value: detail)
                        }
                    }
                }
            }
        }
    }

    private var skills: some View {
        Section("Skills") {
            SurfaceRead(context, .init(.feature_skills_read, .method_skills_status), revision: revision,
                        decode: { try CapabilityData.list($0, "skills") }) { rows in
                if rows.isEmpty { Text("No skills") }
                ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                    if let id = row["skillKey"]?.string, let name = row["name"]?.string {
                        LabeledContent(name, value: row["status"]?.string ?? "")
                        if let disabled = row["disabled"]?.bool {
                            button(disabled ? "Enable" : "Disable", .feature_skills_edit, .method_skills_update,
                                   ["skill_key": .string(id), "enabled": .bool(disabled)],
                                   warning: disabled ? nil : "Disabling this skill may interrupt workflows.")
                        }
                        ForEach(Array((row["install"]?.array ?? []).enumerated()), id: \.offset) { _, option in
                            if let installID = option["id"]?.string {
                                button(option["label"]?.string ?? "Install Dependency", .feature_skills_edit, .method_skills_install,
                                       ["name": .string(name), "install_id": .string(installID)],
                                       warning: "The daemon will run the selected dependency installer.")
                            }
                        }
                    }
                }
            }
            catalog(skills: true)
            TextField("Archive slug", text: $slug).disabled(!allows(.feature_skills_upload, .method_skills_upload_begin))
            Button("Upload Skill Archive…") {
                uploadFence = context.fence
                uploadSlug = wireTrim(slug)
                choosingArchive = true
            }.disabled(!allows(.feature_skills_upload, .method_skills_upload_begin) || wireTrim(slug).isEmpty)
        }
    }

    @ViewBuilder private func catalog(skills: Bool) -> some View {
        let feature: DesktopContract.Feature = skills ? .feature_skills_read : .feature_plugins_read
        let method: DesktopContract.Method = skills ? .method_skills_search : .method_plugins_search
        TextField(skills ? "Search skills" : "Search plugins", text: skills ? $skillQuery : $pluginQuery)
            .disabled(!allows(feature, method))
        Button(skills ? "Search Skills" : "Search Plugins") {
            guard let fence = context.fence, allows(feature, method) else { return }
            let query = wireTrim(skills ? skillQuery : pluginQuery)
            catalogResults[skills] = nil
            feedback = ""
            running = true
            context.launch {
                defer { running = false }
                do {
                    let reply = try await context.surfaceCall(.init(feature, method),
                        params: ["query": .string(query), "limit": .integer(20)], fence: fence)
                    guard visible, context.fence == fence else { return }
                    catalogResults[skills] = .init(fence: fence, rows: try CapabilityData.list(reply, "results"))
                } catch {
                    guard visible, context.fence == fence else { return }
                    if (error as? GatewayFailure) == .permissionDenied { denied.insert(method) }
                    feedback = errorText(error)
                }
            }
        }.disabled(!allows(feature, method))
        if let results = catalogResults[skills], context.fence == results.fence {
            if results.rows.isEmpty { Text("No catalog matches") }
            ForEach(Array(results.rows.enumerated()), id: \.offset) { _, row in
                if let id = row[skills ? "skillKey" : "id"]?.string, !id.isEmpty {
                    LabeledContent(row[skills ? "displayName" : "name"]?.string ?? id,
                                   value: row["description"]?.string ?? "")
                    if !skills, row["catalogId"]?.string == id,
                       let revision = row["catalogRevision"]?.string, !revision.isEmpty {
                        button("Install Plugin…", .feature_plugin_catalog_install, .method_plugins_install,
                               ["catalog_id": .string(id), "catalog_revision": .string(revision)], warning: "Install \(id) from the daemon's configured catalog source?")
                    } else if skills {
                        ForEach(Array((row["install"]?.array ?? []).enumerated()), id: \.offset) { _, option in
                            if let installID = option["id"]?.string, !installID.isEmpty,
                               let revision = option["catalogRevision"]?.string, !revision.isEmpty {
                                let label = option["label"]?.string ?? installID
                                button("Install Dependency…", .feature_skill_catalog_install, .method_skills_install,
                                       ["skill_key": .string(id), "install_id": .string(installID), "catalog_revision": .string(revision)],
                                       warning: "Run the daemon's dependency installer \(label) for \(id)?")
                            }
                        }
                    }
                }
            }
        }
    }

    @ViewBuilder private var mcp: some View {
        Section("MCP Servers") {
            SurfaceRead(context, .init(.feature_mcp_read, .method_mcp_list), revision: revision,
                        decode: { try CapabilityData.list($0, "servers") }) { rows in
                if rows.isEmpty { Text("No MCP servers") }
                ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                    if let name = row["name"]?.string {
                        LabeledContent(name, value: row["state"]?.string ?? "Configured")
                        let target: [String: JSONValue] = ["server": .string(name)]
                        button("Test", .feature_mcp_edit, .method_mcp_test, target)
                        button("Reconnect", .feature_mcp_edit, .method_mcp_reconnect, target)
                        button("Remove…", .feature_mcp_edit, .method_mcp_remove, target,
                               warning: "This removes the server configuration from the daemon.")
                        if row["oauth_configured"]?.bool == true {
                            if context.profile.transport == .local,
                               let expected = row["oauth"]?["authorize_url"]?.string {
                                Button("Authorize in Browser") { authorize(name, expected: expected) }
                                    .disabled(!allows(.feature_mcp_oauth, .method_mcp_auth_start))
                            } else {
                                Text("Browser authorization is available only for a local daemon.")
                            }
                        }
                    }
                }
            }
            TextField("Server name", text: $mcpName).disabled(!allows(.feature_mcp_edit, .method_mcp_put))
            TextField("Server endpoint", text: $mcpEndpoint).disabled(!allows(.feature_mcp_edit, .method_mcp_put))
            button("Save HTTP Server…", .feature_mcp_edit, .method_mcp_put, [
                "server": .string(wireTrim(mcpName)), "config": .object([
                    "url": .string(wireTrim(mcpEndpoint)), "type": .string("http")
                ])
            ], ready: !wireTrim(mcpName).isEmpty && !wireTrim(mcpEndpoint).isEmpty,
               warning: "This saves the endpoint on the daemon and can replace an existing server with the same name.")
        }
        Section("MCP Authorization") {
            SurfaceRead(context, .init(.feature_mcp_oauth, .method_mcp_authStatus), revision: revision,
                        decode: { try CapabilityData.list($0, "servers") }) { rows in
                if rows.isEmpty { Text("No configured OAuth servers") }
                ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                    if let name = row["serverName"]?.string {
                        LabeledContent(name, value: row["flowState"]?.string ?? row["state"]?.string ?? "Unknown")
                        if row["state"]?.string == "authorized" && row["flowState"]?.string != "pending" {
                            button("Refresh Credential", .feature_mcp_oauth, .method_mcp_auth_refresh,
                                   ["server": .string(name)])
                            button("Clear Credential…", .feature_mcp_oauth, .method_mcp_auth_clear,
                                   ["server": .string(name)], warning: "This removes the daemon's saved credential for this server.")
                        }
                        if let params = CapabilityData.cancelAuthorizationParams(row) {
                            button("Cancel Authorization", .feature_mcp_oauth, .method_mcp_auth_cancel, params)
                        }
                    }
                }
            }
        }
    }

    private func authorize(_ server: String, expected: String) {
        let feature = DesktopContract.Feature.feature_mcp_oauth
        let method = DesktopContract.Method.method_mcp_auth_start
        guard context.profile.transport == .local, allows(feature, method), let fence = context.fence else { return }
        guard CapabilityData.authorizationURL(expected, expected: expected) != nil else {
            feedback = "The authorization descriptor does not contain a valid HTTPS origin."
            return
        }
        running = true
        feedback = ""
        context.launch {
            defer { running = false; revision += 1 }
            do {
                let result = try await context.surfaceCall(.init(feature, method), params: ["server": .string(server)], fence: fence)
                guard result["ok"]?.bool == true, result["server"]?.string == server,
                      let flow = result["flowId"]?.string, !flow.isEmpty else { throw GatewayFailure.protocolViolation }
                guard let raw = result["authorize_url"]?.string,
                      let url = CapabilityData.authorizationURL(raw, expected: expected) else {
                    _ = try? await context.surfaceCall(.init(feature, .method_mcp_auth_cancel),
                        params: ["server": .string(server), "flowId": .string(flow)], fence: fence)
                    feedback = "The authorization URL failed validation. No browser was opened."
                    return
                }
                guard context.fence == fence, !Task.isCancelled else { return }
                guard visible else {
                    _ = try? await context.surfaceCall(.init(feature, .method_mcp_auth_cancel),
                        params: ["server": .string(server), "flowId": .string(flow)], fence: fence)
                    return
                }
                openURL(url) { accepted in
                    guard context.fence == fence else { return }
                    feedback = accepted ? "Continue in the browser, then refresh authorization status." :
                        "The browser did not open. Cancel authorization or check its status."
                }
            } catch {
                if (error as? GatewayFailure) == .permissionDenied { denied.insert(method) }
                feedback = errorText(error)
            }
        }
    }

    private func allows(_ feature: DesktopContract.Feature, _ method: DesktopContract.Method) -> Bool {
        !running && !denied.contains(method) && context.availability(feature) == .available
    }

    private func button(_ title: String, _ feature: DesktopContract.Feature, _ method: DesktopContract.Method,
                        _ params: [String: JSONValue] = [:], ready: Bool = true, warning: String? = nil) -> some View {
        Button(title) {
            guard let fence = context.fence, allows(feature, method) else { return }
            let action = Action(title: title, rpc: .init(feature, method), params: params, warning: warning, fence: fence)
            if warning != nil { pending = action } else { perform(action) }
        }.disabled(!allows(feature, method) || !ready)
    }

    private func perform(_ action: Action) {
        guard context.fence == action.fence, allows(action.rpc.feature, action.rpc.method) else { return }
        running = true
        feedback = ""
        context.launch {
            defer { running = false }
            do {
                let reply = try await context.surfaceCall(action.rpc, params: action.params, fence: action.fence)
                guard reply["ok"]?.bool == true else {
                    feedback = reply["message"]?.string ?? reply["error"]?.string ?? "The daemon did not confirm the operation."
                    return
                }
                switch action.rpc.method {
                case .method_plugins_uninstall:
                    feedback = "Removed from the daemon. It reported deletedFiles: \(reply["deletedFiles"]?.bool?.description ?? "unknown"). This is not proof that the source was preserved."
                case .method_mcp_auth_cancel:
                    feedback = "Daemon authorization state: \(reply["flowState"]?.string ?? "unknown")."
                case .method_plugins_update:
                    feedback = (reply["outcomes"]?.array ?? []).compactMap { $0["message"]?.string }.joined(separator: "\n")
                    if feedback.isEmpty { feedback = "The daemon did not return an update outcome." }
                default: feedback = "The daemon confirmed the operation."
                }
                revision += 1
            } catch {
                if (error as? GatewayFailure) == .permissionDenied { denied.insert(action.rpc.method) }
                feedback = errorText(error)
            }
        }
    }

    private func upload(_ url: URL, slug: String, fence: DaemonContext.Fence) {
        guard allows(.feature_skills_upload, .method_skills_upload_begin) else { return }
        running = true
        feedback = ""
        context.launch {
            defer { running = false }
            do {
                let result = try await CapabilityData.upload(slug: slug, url: url) { rpc, params in
                    try await context.surfaceCall(rpc, params: params, fence: fence)
                }
                let blocked = result["verdicts"]?["blockedCount"]?.integer ?? 0
                feedback = "Archive staged and scanned, not installed. Blocked findings: \(blocked)."
            } catch {
                if (error as? GatewayFailure) == .permissionDenied { denied.insert(.method_skills_upload_begin) }
                feedback = errorText(error)
            }
        }
    }
}
