import AppKit
import MetiqKit
import SwiftUI

struct CanvasLibrary: View {
    let context: DaemonContext
    @State private var selected: String?

    var body: some View {
        SurfaceRead(context, .init(.feature_canvas_read, .method_canvas_list), revision: context.canvasRevision,
                    decode: { try surfaceRows($0, key: "canvases", id: "id") { $0["content_type"]?.string } }) { rows in
            if rows.isEmpty { Text("No canvases found.") }
            ForEach(rows) { row in
                LabeledContent(row.id) { Button("Open") { selected = row.id } }
            }
            if let selected, rows.contains(where: { $0.id == selected }) {
                CanvasDocument(context: context, id: selected).id(selected)
            }
        }.onChange(of: context.fence) { selected = nil }
    }
}

struct CanvasDocument: View {
    let context: DaemonContext
    let id: String

    var body: some View {
        SurfaceRead(context, .init(.feature_canvas_read, .method_canvas_get), revision: context.canvasRevision,
                    params: ["id": .string(id)], decode: { payload in
            guard let canvas = payload["canvas"], canvas["id"]?.string == id,
                  canvas["data"]?.string != nil else { throw GatewayFailure.protocolViolation }
            return canvas
        }) { canvas in
            let source = canvas["data"]?.string ?? ""
            switch canvas["content_type"]?.string {
            case "markdown":
                Text((try? AttributedString(markdown: source)) ?? AttributedString(source)).textSelection(.enabled)
            case "json":
                Text(verbatim: Self.prettyJSON(source)).font(.system(.body, design: .monospaced)).textSelection(.enabled)
            case "html": StaticHTMLDocument(html: source)
            default: Text("Unsupported canvas format.")
            }
        }
    }

    private static func prettyJSON(_ source: String) -> String {
        guard let value = try? JSONSerialization.jsonObject(with: Data(source.utf8), options: .fragmentsAllowed),
              let data = try? JSONSerialization.data(withJSONObject: value, options: [.prettyPrinted, .sortedKeys, .fragmentsAllowed]) else { return source }
        return String(decoding: data, as: UTF8.self)
    }
}

struct StaticHTMLDocument: View {
    let html: String
    @State private var host: WebComponentHost?
    @State private var unavailable = false

    var body: some View {
        Group {
            if let host { IsolatedDocumentView(host: host).frame(minHeight: 240).accessibilityLabel("HTML preview") }
            else if unavailable { Text("HTML preview is unavailable.") }
            else { ProgressView() }
        }.task(id: html) {
            host = nil
            unavailable = false
            let next = try? await WebComponentHost.makeStatic(html: html)
            guard !Task.isCancelled else { return }
            host = next
            unavailable = next == nil
        }.onDisappear { host = nil }
    }
}

struct SessionHTMLDocument: View {
    let context: DaemonContext
    let session: String
    let path: String
    let source: String
    @State private var html: String?
    @State private var failure = false

    var body: some View {
        Group {
            if let html { StaticHTMLDocument(html: html) }
            else if failure { Text("HTML preview is unavailable.") }
            else { ProgressView() }
        }.task(id: context.fence) {
            html = nil
            failure = false
            guard let fence = context.fence else { failure = true; return }
            let params: [String: JSONValue] = ["sessionKey": .string(session), "path": .string(path)]
            do {
                let reply = try await context.surfaceCall(.init(.feature_session_files, .method_sessions_files_preview),
                    params: params.merging(["html": .string(source)]) { _, new in new }, fence: fence)
                guard reply["status"]?.string == "ready", let id = reply["previewId"]?.string,
                      let bytes = reply["html"]?.string else { throw GatewayFailure.protocolViolation }
                // Native rendering uses returned bytes, not the sandbox URL. Release its unused lease now.
                _ = try await Task { try await context.surfaceCall(.init(.feature_session_files, .method_sessions_files_preview_release),
                    params: params.merging(["previewId": .string(id)]) { _, new in new }, fence: fence) }.value
                if !Task.isCancelled, context.fence == fence { html = bytes }
            } catch { if !Task.isCancelled { failure = true } }
        }
    }
}

struct IsolatedDocumentView: NSViewRepresentable {
    let host: WebComponentHost
    func makeNSView(context: Context) -> NSView { host.view }
    func updateNSView(_ view: NSView, context: Context) {}
}
