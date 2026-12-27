import Foundation
import Testing
@testable import MetiqApp
@testable import MetiqKit

struct ManagementSurfacesTests {
    @MainActor @Test func installerVersionSkew() async throws {
        let rpc = OverviewData.health
        let rule = try #require(DesktopContract.features[rpc.feature])
        func grant(_ version: String) throws -> GatewayGrant {
            let hello: [String: Any] = [
                "type": "hello-ok", "protocol": 4, "server": ["connId": "skew", "version": version],
                "auth": ["role": "operator", "scopes": rule.allScopes],
                "features": ["methods": rule.methods.map(\.rawValue), "events": rule.events.map(\.rawValue),
                             "methodDescriptors": rule.methods.map { ["name": $0.rawValue, "scope": DesktopContract.methods[$0]?.scope ?? ""] }],
            ]
            return try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: JSONSerialization.data(withJSONObject: hello)))
        }
        var dispatched = false
        let older = try grant("v0.9.0")
        await #expect(throws: GatewayFailure.unsupported) {
            try await rpc.call(grant: older, minimum: "v1.0.0") { _, _ in dispatched = true; return .null }
        }
        #expect(!dispatched)
        let newer = try grant("v1.1.0")
        _ = try await rpc.call(grant: newer, minimum: "v1.0.0") { _, _ in dispatched = true; return .null }
        #expect(dispatched)
    }

    // Phase-7 bindings; expand the method cases from the generated contract.
    @MainActor @Test(arguments: [
        DesktopContract.Feature.feature_typed_settings_read, .feature_typed_settings_edit, .feature_credentials, .feature_deferred_restart,
        .feature_channels_read, .feature_channels_live_status, .feature_device_management, .feature_node_management,
        .feature_plugins_read, .feature_plugins_edit, .feature_skills_read, .feature_skills_edit, .feature_skills_upload,
        .feature_mcp_read, .feature_mcp_edit, .feature_mcp_oauth,
        .feature_agents_read, .feature_user_badge, .feature_user_roles, .feature_agent_session_picker,
        .feature_task_read, .feature_task_actions, .feature_task_edit, .feature_plan_read, .feature_board_read,
        .feature_task_suggestions, .feature_subagent_read, .feature_subagent_controls,
        .feature_routine_read, .feature_routine_run, .feature_artifact_library, .feature_daemon_health, .feature_usage,
        .feature_doctor, .feature_approvals_read, .feature_approvals_decide,
    ])
    func g7FeatureMatrix(_ id: DesktopContract.Feature) async throws {
        let rule = try #require(DesktopContract.features[id])
        try #require(!rule.methods.isEmpty && rule.minimumDaemonBuild != nil)
        for method in rule.methods { try await featureMatrix(SurfaceRPC(id, method)) }
    }
    @MainActor @Test(arguments: [RoutineData.list, LibraryData.list, OverviewData.health, OverviewData.usage,
        DoctorData.report, RoutineData.run, SettingsRPC.schema, SettingsRPC.patch, SettingsRPC.set, SettingsRPC.restart,
        TenancyRPC.selfProfile, TenancyRPC.users, TenancyRPC.role, TenancyRPC.agents, TenancyRPC.create,
        SurfaceRPC(.feature_targeted_steering, .method_sessions_steerActive),
        SurfaceRPC(.feature_session_controls, .method_sessions_patch),
        SurfaceRPC(.feature_attachments, .method_agent),
        SurfaceRPC(.feature_plugin_approvals, .method_plugin_approval_resolve),
        SurfaceRPC(.feature_operator_input, .method_operator_input_resolve),
        SurfaceRPC(.feature_worktree_list, .method_worktrees_list), WorktreeReview.status, WorktreeReview.diff,
        SurfaceRPC(.feature_worktree_manage, .method_worktrees_create),
        SurfaceRPC(.feature_worktree_manage, .method_worktrees_remove),
        SurfaceRPC(.feature_worktree_manage, .method_worktrees_restore),
        SurfaceRPC(.feature_worktree_manage, .method_worktrees_gc),
        SurfaceRPC(.feature_session_touched_files, .method_sessions_files_list),
        SurfaceRPC(.feature_session_touched_files, .method_sessions_files_get),
        SurfaceRPC(.feature_canvas_read, .method_canvas_list), SurfaceRPC(.feature_canvas_read, .method_canvas_get),
        SurfaceRPC(.feature_canvas_delete_refresh, .method_canvas_get),
        SurfaceRPC(.feature_board_frame, .method_board_prompt_authorize), SurfaceRPC(.feature_board_frame, .method_board_data_read),
        SurfaceRPC(.feature_board_frame, .method_board_action), SurfaceRPC(.feature_board_frame, .method_board_event),
        SurfaceRPC(.feature_session_files, .method_sessions_files_preview), SurfaceRPC(.feature_session_files, .method_sessions_files_preview_release),
        TaskRPC.list, TaskRPC.detail, TaskRPC.create, TaskRPC.cancel, TaskRPC.resume, TaskRPC.update,
        TaskRPC.plan, TaskRPC.board, TaskRPC.boardData, TaskRPC.boardAction, TaskRPC.boardGrant, TaskRPC.suggestions, TaskRPC.accept, TaskRPC.dismiss,
        SubagentRPC.list, SubagentRPC.steer, SubagentRPC.stop])
    func featureMatrix(_ rpc: SurfaceRPC) async throws {
        let feature = try #require(DesktopContract.features[rpc.feature])
        let baseline = feature.minimumDaemonBuild ?? "v0.1.0-alpha.11"
        let minimum = baseline
        let descriptors = feature.methods.map { method in
            ["name": method.rawValue, "scope": DesktopContract.methods[method]?.scope ?? ""]
        }
        func grant(methods: [String], scopes: [String]) throws -> GatewayGrant {
            let hello: [String: Any] = [
                "type": "hello-ok", "protocol": 4, "server": ["connId": "matrix", "version": baseline],
                "auth": ["role": "operator", "scopes": scopes],
                "features": ["methods": methods, "events": feature.events.map(\.rawValue), "methodDescriptors": descriptors],
            ]
            return try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: JSONSerialization.data(withJSONObject: hello)))
        }
        let methods = feature.methods.map(\.rawValue)
        var dispatched = 0
        let missing = try grant(methods: methods.filter { $0 != rpc.method.rawValue }, scopes: feature.allScopes)
        await #expect(throws: GatewayFailure.unsupported) {
            try await rpc.call(grant: missing, minimum: minimum) { _, _ in dispatched += 1; return .null }
        }
        let noScope = try grant(methods: methods, scopes: [])
        await #expect(throws: GatewayFailure.permissionDenied) {
            try await rpc.call(grant: noScope, minimum: minimum) { _, _ in dispatched += 1; return .null }
        }
        #expect(dispatched == 0)
        let admitted = try grant(methods: methods, scopes: feature.allScopes)
        let denial = try JSONDecoder().decode(GatewayRejection.self, from: Data(#"{"code":"INVALID_REQUEST","message":"denied","details":{"code":"METHOD_ROLE_DENIED"}}"#.utf8))
        await #expect(throws: GatewayFailure.permissionDenied) {
            try await rpc.call(grant: admitted, minimum: minimum) { _, _ in dispatched += 1; throw denial }
        }
        #expect(dispatched == 1)
    }

    @MainActor @Test func NativeDescriptorUsesGrantedBoardActionAndDisplaysBinding() async throws {
        let pending: JSONValue = .object([
            "grantState": .string("pending"), "viewTicket": .string("stale"),
            "nativeDescriptor": .object(["actionVerbs": .array([.string("dash.advance")])])
        ])
        #expect(NativeBoardRPC.actionParams(widget: pending, action: "dash.advance") == nil)
        var widget = try #require(pending.object)
        widget["grantState"] = .string("granted")
        widget["viewTicket"] = .string("ticket")
        #expect(NativeBoardRPC.actionParams(widget: .object(widget), action: "dash.other") == nil)
        let params = try #require(NativeBoardRPC.actionParams(widget: .object(widget), action: "dash.advance"))
        let hello = try JSONDecoder().decode(Hello.self, from: Data(#"{"type":"hello-ok","protocol":4,"server":{"connId":"board","version":"v0.1.0-alpha.11.w75n1"},"auth":{"role":"operator","scopes":["operator.write"]},"features":{"methods":["board.action"],"methodDescriptors":[{"name":"board.action","scope":"operator.write"}]}}"#.utf8))
        _ = try await TaskRPC.boardAction.call(params: params, grant: try GatewayGrant(hello: hello), minimum: DesktopContract.features[TaskRPC.boardAction.feature]?.minimumDaemonBuild) { method, request in
            #expect(method == "board.action")
            #expect(request == .object(["ticket": .string("ticket"), "action": .string("dash.advance")]))
            return .object(["result": .null])
        }
        #expect(try NativeBoardRPC.bindingText(.object(["result": .integer(42)])) == "42")
    }

    @Test func ReviewPaneHasNoWriteAction() {
        #expect(WorktreeReview.reads.map(\.method) == [.method_worktrees_status, .method_worktrees_diff])
        #expect(Set(WorktreeReview.reads.map(\.method)).isDisjoint(with: DesktopContract.features[.feature_worktree_manage]!.methods))
        let patch = "--- a/file\n+++ b/file\n@@ -1 +1 @@\n-before\n+after\n"
        #expect(String(WorktreeReview.highlight(patch).characters) == patch)
    }

    @Test func TaskReorderDoesNotDispatch() {
        let daemonOrder = ["a", "b", "c"]
        var order = TaskVisualOrder()
        order.reconcile(daemonOrder)
        order.move("b", by: -1)
        order.reconcile(["a", "b", "d"])
        #expect(order.ids == ["b", "a", "d"])
        #expect(daemonOrder == ["a", "b", "c"])
    }

    @Test func w11Projections() throws {
        #expect(try RoutineData.jobs(trace("cron.list")).first?.id == "desktop-cron")
        #expect(try RoutineData.runs(trace("cron.runs", containing: "fixture-manual")).first?.detail == "ok")
        let artifacts = try LibraryData.artifacts(trace("artifacts.list", containing: "fixture.txt"))
        #expect(artifacts.first?.detail == "fixture.txt")
        #expect(try LibraryData.details(trace("artifacts.get", containing: "fixture.txt")).rows.contains(.init(id: "Size", detail: "15 bytes")))
        #expect(try OverviewData.healthRows(trace("health")).first?.detail == "Healthy")
        #expect(try OverviewData.statusRows(trace("status")).first?.detail == "0 s")
        #expect(try OverviewData.usageRows(trace("usage.status")).contains(.init(id: "Control Calls", detail: "30")))
    }

    @Test func artifactDownloadRequiresMatchingIdentityAndSize() throws {
        let reply: JSONValue = .object(["artifact": .object(["id": .string("selected"), "sizeBytes": .integer(1)]),
                                      "encoding": .string("base64"), "data": .string("/w==")])
        #expect(try LibraryData.downloadBytes(reply, id: "selected") == Data([255]))
        #expect(throws: GatewayFailure.protocolViolation) { try LibraryData.downloadBytes(reply, id: "other") }
        let truncated: JSONValue = .object(["artifact": .object(["id": .string("selected"), "sizeBytes": .integer(2)]),
                                           "encoding": .string("base64"), "data": .string("/w==")])
        #expect(throws: GatewayFailure.protocolViolation) { try LibraryData.downloadBytes(truncated, id: "selected") }
    }

    @Test func htmlArtifactRequiresMatchingMimeAndIdentity() throws {
        let html = "<p>Preview fixture</p>"
        let source = Data(html.utf8)
        let reply: JSONValue = .object([
            "artifact": .object(["id": .string("selected"), "sizeBytes": .integer(Int64(source.count)),
                                 "mimeType": .string("text/html; charset=utf-8")]),
            "encoding": .string("base64"), "data": .string(source.base64EncodedString())
        ])
        #expect(try LibraryData.details(reply).previewMime == "text/html")
        #expect(try LibraryData.preview(reply, id: "selected", mime: "text/html") == html)
        #expect(throws: GatewayFailure.protocolViolation) { try LibraryData.preview(reply, id: "selected") }
        #expect(throws: GatewayFailure.protocolViolation) { try LibraryData.preview(reply, id: "other", mime: "text/html") }
    }

    @MainActor @Test func boardFrameUsesOnlyThePairedOriginAndTheIssuedTicket() {
        let endpoint = "wss://daemon.invalid:9443/ws"
        let frame = "/__metiq__/board/session/widget/index.html?bt=fixture"
        #expect(BoardHTMLDocument.frame(frame, ticket: "fixture", endpoint: endpoint)?.absoluteString == "https://daemon.invalid:9443" + frame)
        #expect(BoardHTMLDocument.frame(frame, ticket: "different", endpoint: endpoint) == nil)
        #expect(BoardHTMLDocument.frame("https://other.invalid" + frame, ticket: "fixture", endpoint: endpoint) == nil)
        #expect(BoardHTMLDocument.frame("//other.invalid" + frame, ticket: "fixture", endpoint: endpoint) == nil)
    }

    @Test func doctorProjectionIncludesRemediation() throws {
        let payload = try JSONDecoder().decode(JSONValue.self, from: Data(#"{"checks":[{"id":"bootstrap","status":"fail","message":"Bootstrap file is missing or inaccessible."}]}"#.utf8))
        #expect(try DoctorData.checks(payload).first?.detail.contains("check the bootstrap file") == true)
    }

    private func trace(_ method: String, containing marker: String = "") throws -> JSONValue {
        var root = URL(fileURLWithPath: #filePath)
        for _ in 0..<5 { root.deleteLastPathComponent() }
        let directory = root.appendingPathComponent("docs/protocols/schema/gateway-v4/traces/desktop-w1.1/current")
        for file in try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil).sorted(by: { $0.path < $1.path }) {
            let lines = try String(contentsOf: file, encoding: .utf8).split(separator: "\n")
            for (request, reply) in zip(lines, lines.dropFirst()) {
                let request = try JSONDecoder().decode(JSONValue.self, from: Data(request.utf8))
                guard request["method"]?.string == method, marker.isEmpty || reply.contains(marker) else { continue }
                let response = try JSONDecoder().decode(JSONValue.self, from: Data(reply.utf8))
                if response["id"] == request["id"], let result = response["payload"] { return result }
            }
        }
        throw GatewayFailure.protocolViolation
    }
}
