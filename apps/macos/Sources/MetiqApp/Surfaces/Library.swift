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
        let previewable: Bool
    }

    static func preview(_ payload: JSONValue, id: String) throws -> String {
        guard payload["artifact"]?["id"]?.string == id,
              payload["artifact"]?["mimeType"]?.string == "text/plain",
              payload["encoding"]?.string == "base64", let encoded = payload["data"]?.string,
              encoded.utf8.count <= 87_384, let bytes = Data(base64Encoded: encoded),
              bytes.count <= 65_536, let text = String(data: bytes, encoding: .utf8) else {
            throw GatewayFailure.protocolViolation
        }
        return text
    }

    static func details(_ payload: JSONValue) throws -> Artifact {
        guard let artifact = payload["artifact"], let id = artifact["id"]?.string else {
            throw GatewayFailure.protocolViolation
        }
        var rows = [SurfaceRow(id: "Artifact", detail: artifact["title"]?.string ?? id)]
        if let type = artifact["mimeType"]?.string { rows.append(.init(id: "Type", detail: type)) }
        if let size = artifact["sizeBytes"]?.integer { rows.append(.init(id: "Size", detail: "\(size) bytes")) }
        let previewable = artifact["mimeType"]?.string == "text/plain" &&
            (0...65_536).contains(artifact["sizeBytes"]?.integer ?? -1)
        return Artifact(rows: rows, previewable: previewable)
    }
}

struct ArtifactLibrary: View {
    let context: DaemonContext
    @State private var selected: SurfaceRow?

    var body: some View {
        Form {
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
                    if artifact.previewable {
                        SurfaceRead(context, LibraryData.download, params: ["artifactId": .string(row.id)],
                                    decode: { try LibraryData.preview($0, id: row.id) }) {
                            Text(verbatim: $0).textSelection(.enabled).font(.system(.body, design: .monospaced))
                        }
                    }
                }
                Button("Done") { selected = nil }
            }.formStyle(.grouped).padding()
        }
        .onChange(of: context.fence) { selected = nil }
    }
}
