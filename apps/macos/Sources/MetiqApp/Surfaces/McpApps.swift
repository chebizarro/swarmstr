import MetiqKit
import SwiftUI

struct McpAppReference: Identifiable, Equatable {
    let id: String
    let session: String
    let title: String
    let expiresAt: Date

    init?(_ payload: JSONValue) {
        guard let id = payload["viewId"]?.string, !id.isEmpty,
              let session = payload["sessionKey"]?.string, !session.isEmpty,
              let ms = payload["expiresAtMs"]?.integer else { return nil }
        let expiry = Date(timeIntervalSince1970: Double(ms) / 1000)
        guard expiry > .now else { return nil }
        self.id = id
        self.session = session
        title = [payload["serverName"]?.string, payload["toolName"]?.string].compactMap { $0 }.joined(separator: " / ")
        expiresAt = expiry
    }

    var params: [String: JSONValue] { ["sessionKey": .string(session), "viewId": .string(id)] }
}

@MainActor final class McpAppSession {
    private enum Phase { case loading, initializing, ready, closed }
    private var phase = Phase.loading
    private let app: McpAppReference
    private let payload: JSONValue
    let expiresAt: Date
    private let now: () -> Date
    private let available: (DesktopContract.Feature) -> Bool
    private let send: (SurfaceRPC, [String: JSONValue]) async throws -> JSONValue

    init(app: McpAppReference, payload: JSONValue, now: @escaping () -> Date = { .now }, available: @escaping (DesktopContract.Feature) -> Bool,
         send: @escaping (SurfaceRPC, [String: JSONValue]) async throws -> JSONValue) throws {
        guard let ms = payload["expiresAtMs"]?.integer else { throw GatewayFailure.protocolViolation }
        self.app = app
        self.payload = payload
        self.now = now
        self.available = available
        self.send = send
        expiresAt = min(app.expiresAt, Date(timeIntervalSince1970: Double(ms) / 1000))
        guard expiresAt > now() else { throw GatewayFailure.closed }
    }

    func close() { phase = .closed }
    private var active: Bool { phase != .closed && expiresAt > now() && available(.feature_mcp_app_read) }

    func dispatch(_ request: WebComponentBridge.Request) async -> Any? {
        func reply(_ body: [String: Any]) -> [String: Any]? {
            guard let id = request.id else { return nil }
            return ["jsonrpc": "2.0", "id": id].merging(body) { original, _ in original }
        }
        func failure(_ text: String) -> [String: Any]? { reply(["error": ["code": -32000, "message": text]]) }
        guard active else { return failure("View is unavailable or expired") }
        switch request.verb {
        case .initialize:
            guard phase == .loading, request.params["protocolVersion"] as? String == "2026-01-26" else {
                return failure("Unsupported MCP Apps initialization")
            }
            phase = .initializing
            var caps: [String: Any] = ["serverResources": [:]]
            if available(.feature_mcp_app_interactive) {
                if payload["messageSupported"]?.bool == true { caps["serverTools"] = [:] }
                if payload["updateModelContextSupported"]?.bool == true { caps["updateModelContext"] = [:] }
            }
            return reply(["result": ["protocolVersion": "2026-01-26", "hostInfo": ["name": "Metiq", "version": "1.0.0"],
                                      "hostCapabilities": caps, "hostContext": [:]]])
        case .initialized:
            guard phase == .initializing else { return nil }
            phase = .ready
            let input = (try? Self.foundation(payload["toolInput"] ?? .object([:]))) as? [String: Any] ?? [:]
            let text = payload["toolResult"]?.string ?? ""
            let fallback = ["content": [["type": "text", "text": text]], "isError": false] as [String: Any]
            let result = (try? Self.foundation(payload["toolResultPayload"] ?? .null)) as? [String: Any] ?? fallback
            return [
                ["jsonrpc": "2.0", "method": "ui/notifications/tool-input", "params": ["arguments": input]],
                ["jsonrpc": "2.0", "method": "ui/notifications/tool-result", "params": result]
            ]
        default: break
        }
        guard phase == .ready else { return failure("MCP App is not initialized") }
        guard available(request.verb.feature) else { return failure("Permission denied") }
        let method: DesktopContract.Method
        var params = app.params
        do {
            let raw = try JSONDecoder().decode(JSONValue.self, from: JSONSerialization.data(withJSONObject: request.params))
            switch request.verb {
            case .listTools: method = .method_mcp_app_listTools; params["cursor"] = raw["cursor"]
            case .listResources: method = .method_mcp_app_listResources; params["cursor"] = raw["cursor"]
            case .listTemplates: method = .method_mcp_app_listResourceTemplates; params["cursor"] = raw["cursor"]
            case .readResource: method = .method_mcp_app_readResource; params["uri"] = raw["uri"]
            case .callTool:
                guard payload["messageSupported"]?.bool == true else { return failure("View is read-only") }
                method = .method_mcp_app_callTool
                params["toolName"] = raw["name"]
                params["arguments"] = raw["arguments"]
            case .updateContext:
                guard payload["updateModelContextSupported"]?.bool == true else { return failure("View is read-only") }
                method = .method_mcp_app_updateModelContext
                params["content"] = raw["structuredContent"] == nil ? raw["content"] : raw
            default: return failure("Unsupported request")
            }
            let result = try await send(.init(request.verb.feature, method), params)
            guard active, available(request.verb.feature) else { return nil }
            return reply(["result": method == .method_mcp_app_updateModelContext ? [:] : try Self.foundation(result)])
        } catch { return active ? failure(errorText(error)) : nil }
    }

    private static func foundation(_ value: JSONValue) throws -> Any {
        try JSONSerialization.jsonObject(with: JSONEncoder().encode(value), options: .fragmentsAllowed)
    }
}

struct McpAppsSurface: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence
    var session: String? = nil
    @State private var selected: McpAppReference?
    @State private var component: WebComponentHost?
    @State private var bridge: McpAppSession?
    @State private var status: String?

    var body: some View {
        if context.availability(.feature_mcp_app_read) == .available && WebComponentHost.engineAvailable {
            let rows = context.mcpApps.filter { (session == nil || $0.session == session) && $0.expiresAt > .now }
            if !rows.isEmpty || status != nil || selected != nil {
                VStack(alignment: .leading) {
                    ForEach(rows) { app in
                        Button("Open MCP App: \(app.title)") { close(); selected = app }.disabled(selected == app)
                    }
                    if let selected {
                        HStack {
                            Text(selected.title).font(.headline)
                            Button("Close MCP App") { close() }
                        }
                        if let component { McpAppDocument(component: component).frame(minHeight: 240) }
                        else if status == nil { ProgressView() }
                    }
                    if let status { Text(status) }
                }
                .task(id: selected) { if let selected { await open(selected) } }
                .onDisappear { close() }
            }
        }
    }

    private func close() {
        bridge?.close()
        bridge = nil
        component = nil
        selected = nil
        status = nil
    }

    private func open(_ app: McpAppReference) async {
        do {
            let value = try await context.surfaceCall(.init(.feature_mcp_app_read, .method_mcp_app_view), params: app.params, fence: fence)
            try Task.checkCancellation()
            guard selected == app, let html = value["html"]?.string, !html.isEmpty else { throw GatewayFailure.protocolViolation }
            let session = try McpAppSession(app: app, payload: value, available: {
                context.fence == fence && context.availability($0) == .available
            }, send: { try await context.surfaceCall($0, params: $1, fence: fence) })
            let host = try await WebComponentHost.makeScripted(.mcp(html), grantedOrigins: [], authorize: { _ in
                context.fence == fence && context.availability(.feature_mcp_app_read) == .available
            }, handle: { await session.dispatch($0) })
            guard !Task.isCancelled, selected == app, context.fence == fence else { session.close(); return }
            guard let host, session.expiresAt > .now else { session.close(); throw GatewayFailure.unsupported }
            component = host
            bridge = session
            status = context.availability(.feature_mcp_app_interactive) == .available && value["messageSupported"]?.bool == true
                ? "Tool calls from this app require approval in the inbox." : "This MCP app is read-only."
            try await Task.sleep(for: .seconds(max(0, session.expiresAt.timeIntervalSinceNow)))
            if selected == app { close(); status = "The MCP app view expired." }
        } catch {
            if !Task.isCancelled && selected == app { close(); status = errorText(error) }
        }
    }
}

private struct McpAppDocument: NSViewRepresentable {
    let component: WebComponentHost
    func makeNSView(context: Context) -> NSView { component.view }
    func updateNSView(_ view: NSView, context: Context) {}
}
