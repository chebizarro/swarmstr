import AppKit
import SwiftUI
import MetiqKit

enum LibraryData {
    static let list = SurfaceRPC(.feature_artifact_library, .method_artifacts_list)
    static let open = SurfaceRPC(.feature_artifact_library, .method_artifacts_get)

    static let download = SurfaceRPC(.feature_artifact_library, .method_artifacts_download)

    static func artifacts(_ payload: JSONValue) throws -> [SurfaceRow] {
        try surfaceRows(payload, key: "artifacts", id: "id") { $0["title"]?.string ?? $0["id"]?.string }
    }

    struct Artifact: Sendable {
        let rows: [SurfaceRow]
        let previewMime: String?
    }

    static func downloadBytes(_ payload: JSONValue, id: String) throws -> Data {
        let limit = 16 << 20 // artifacts.Store.MaxBlobBytes
        guard payload["artifact"]?["id"]?.string == id,
              payload["encoding"]?.string == "base64", let encoded = payload["data"]?.string,
              encoded.utf8.count <= ((limit + 2) / 3) * 4,
              let bytes = Data(base64Encoded: encoded), bytes.count <= limit,
              Int64(bytes.count) == payload["artifact"]?["sizeBytes"]?.integer else {
            throw GatewayFailure.protocolViolation
        }
        return bytes
    }

    static func preview(_ payload: JSONValue, id: String, mime: String = "text/plain") throws -> String {
        guard payload["artifact"]?["id"]?.string == id,
              previewMime(payload["artifact"]?["mimeType"]?.string) == mime,
              payload["encoding"]?.string == "base64", let encoded = payload["data"]?.string,
              encoded.utf8.count <= 87_384, let bytes = Data(base64Encoded: encoded),
              bytes.count <= 65_536, let text = String(data: bytes, encoding: .utf8) else {
            throw GatewayFailure.protocolViolation
        }
        return text
    }

    private static func previewMime(_ raw: String?) -> String? {
        raw?.split(separator: ";", maxSplits: 1).first.map { $0.trimmingCharacters(in: .whitespaces).lowercased() }
    }

    static func details(_ payload: JSONValue) throws -> Artifact {
        guard let artifact = payload["artifact"], let id = artifact["id"]?.string else {
            throw GatewayFailure.protocolViolation
        }
        var rows = [SurfaceRow(id: "Artifact", detail: artifact["title"]?.string ?? id)]
        if let type = artifact["mimeType"]?.string { rows.append(.init(id: "Type", detail: type)) }
        if let size = artifact["sizeBytes"]?.integer { rows.append(.init(id: "Size", detail: "\(size) bytes")) }
        let mime = previewMime(artifact["mimeType"]?.string)
        let previewable = ["text/plain", "text/html"].contains(mime ?? "") &&
            (0...65_536).contains(artifact["sizeBytes"]?.integer ?? -1)
        return Artifact(rows: rows, previewMime: previewable ? mime : nil)
    }
}

struct DesktopLibrary: View {
    let context: DaemonContext

    var body: some View {
        TabView {
            ArtifactLibrary(context: context).tabItem { Text("Artifacts") }
            if let fence = context.fence, context.syncAllows(.method_memory_sync_status) {
                MemorySyncView(context: context, fence: fence).id(fence).tabItem { Text("Memory Sync") }
            }
            if let fence = context.fence, MemoryData.controls.contains(where: { context.memoryAllows($0) }) {
                MemoryBrowser(context: context, fence: fence).id(fence).tabItem { Text("Memory") }
            }
        }
    }
}

struct ArtifactLibrary: View {
    let context: DaemonContext
    @State private var selected: SurfaceRow?

    var body: some View {
        Form {
            Section("Canvases") { CanvasLibrary(context: context) }
            Section("Artifacts") {
                SurfaceRead(context, LibraryData.list, decode: LibraryData.artifacts) { rows in
                    if rows.isEmpty { Text("No artifacts found.") }
                    ForEach(rows) { row in
                        LabeledContent(row.detail) { Button("Open…") { selected = row } }
                    }
                }
            }
        }
        .formStyle(.grouped)
        .sheet(item: $selected) { row in
            Form {
                SurfaceRead(context, LibraryData.open, params: ["artifactId": .string(row.id)], decode: {
                    guard $0["artifact"]?["id"]?.string == row.id else { throw GatewayFailure.protocolViolation }
                    return try LibraryData.details($0)
                }) { artifact in
                    ForEach(artifact.rows) { LabeledContent($0.id, value: $0.detail) }
                    ArtifactDownload(context: context, artifactID: row.id)
                    if let mime = artifact.previewMime {
                        SurfaceRead(context, LibraryData.download, params: ["artifactId": .string(row.id)],
                                    decode: { try LibraryData.preview($0, id: row.id, mime: mime) }) { preview in
                            if mime == "text/html" { StaticHTMLDocument(html: preview) }
                            else { Text(verbatim: preview).textSelection(.enabled).font(.system(.body, design: .monospaced)) }
                        }
                    }
                }
                Button("Done") { selected = nil }
            }.formStyle(.grouped).padding()
        }
        .onChange(of: context.fence) { selected = nil }
    }
}

private struct ArtifactDownload: View {
    let context: DaemonContext
    let artifactID: String
    @State private var operation: UUID?
    @State private var status: String?
    @State private var panel: NSSavePanel?

    var body: some View {
        HStack {
            Button("Save Artifact…") { operation = UUID() }
                .disabled(operation != nil || context.availability(.feature_artifact_library) != .available)
            if operation != nil {
                ProgressView().controlSize(.small)
                Button("Cancel Download") { cancel() }
            }
            if let status { Text(status).foregroundStyle(.secondary) }
        }
        .task(id: operation) {
            guard let id = operation, let fence = context.fence else { return }
            await save(operation: id, fence: fence)
        }
        .onDisappear { cancel() }
    }

    private func cancel() {
        operation = nil
        panel?.cancel(nil)
        panel = nil
    }

    private func save(operation id: UUID, fence: DaemonContext.Fence) async {
        status = nil
        let picker = NSSavePanel()
        picker.nameFieldStringValue = "Artifact"
        panel = picker
        defer {
            if operation == id { operation = nil; panel = nil }
        }
        let choice = await picker.begin()
        guard choice == .OK, let url = picker.url, !Task.isCancelled,
              operation == id, context.fence == fence else { return }
        panel = nil
        do {
            let reply = try await context.surfaceCall(LibraryData.download, params: ["artifactId": .string(artifactID)], fence: fence)
            let bytes = try LibraryData.downloadBytes(reply, id: artifactID)
            try Task.checkCancellation()
            guard operation == id, context.fence == fence else { return }
            // Atomic replacement is the commit point; no partial destination
            // is created if the user cancels or the daemon refuses the RPC.
            try bytes.write(to: url, options: .atomic)
            status = "Artifact saved."
        } catch {
            guard !Task.isCancelled, operation == id, context.fence == fence else { return }
            status = errorText(error)
        }
    }
}
