import SwiftUI
import MetiqKit

struct SessionChanges: View {
    let store: WorkspaceState
    let context: DaemonContext
    let fence: WorkspaceState.Fence
    let session: String
    @State private var selected: String?

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 8) {
                Text("Files Touched by This Session").font(.headline)
                Text("This list is not a Git diff.")
                SurfaceRead(context, SurfaceRPC(.feature_session_touched_files, .method_sessions_files_list),
                            params: ["sessionKey": .string(session)], decode: { payload in
                    guard payload["sessionKey"]?.string == session, let files = payload["files"]?.array else {
                        throw GatewayFailure.protocolViolation
                    }
                    return files
                }) { files in
                    if files.isEmpty { Text("No touched files reported.") }
                    ForEach(Array(files.enumerated()), id: \.offset) { _, file in
                        if let path = file["path"]?.string {
                            if file["missing"]?.bool == true { Text(verbatim: "\(path) (Unavailable)") }
                            else { Button { selected = path } label: { Text(verbatim: path) } }
                        }
                    }
                    if let selected, files.contains(where: { $0["path"]?.string == selected && $0["missing"]?.bool != true }) {
                        Divider()
                        Text(verbatim: selected).font(.headline)
                        SurfaceRead(context, SurfaceRPC(.feature_session_touched_files, .method_sessions_files_get),
                                    params: ["sessionKey": .string(session), "path": .string(selected)], decode: { payload in
                            guard payload["sessionKey"]?.string == session, let file = payload["file"], file["path"]?.string == selected else {
                                throw GatewayFailure.protocolViolation
                            }
                            return file["content"]?.string ?? ""
                        }) { text in
                            if ["html", "htm"].contains(URL(fileURLWithPath: selected).pathExtension.lowercased()) {
                                SessionHTMLDocument(context: context, session: session, path: selected, source: text).id(text)
                            } else {
                                Text(verbatim: text).font(.system(.body, design: .monospaced)).textSelection(.enabled)
                            }
                        }.id(selected)
                    }
                }
            }.frame(maxWidth: .infinity, alignment: .leading).padding()
        }.disabled(!store.matches(fence))
    }
}
