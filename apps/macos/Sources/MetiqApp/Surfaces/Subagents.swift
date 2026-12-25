import SwiftUI
import MetiqKit

enum SubagentRPC {
    static let list = SurfaceRPC(.feature_subagent_read, .method_subagents_list)
    static let steer = SurfaceRPC(.feature_subagent_controls, .method_subagents_steer)
    static let stop = SurfaceRPC(.feature_subagent_controls, .method_subagents_stop)
}

private struct SubagentRow: Identifiable, Sendable {
    let id, parent, child, status, summary: String
    let generation, depth: Int64

    init(_ value: JSONValue, parent: String) throws {
        guard let id = value["run_id"]?.string, !id.isEmpty,
              let child = value["session_id"]?.string, !child.isEmpty,
              let status = value["status"]?.string,
              let summary = value["message"]?.string,
              let generation = value["generation"]?.integer, generation > 0,
              let depth = value["depth"]?.integer, depth >= 0,
              value["parent_session_id"]?.string == parent else { throw GatewayFailure.protocolViolation }
        self.id = id; self.parent = parent; self.child = child; self.status = status
        self.summary = summary; self.generation = generation; self.depth = depth
    }

    var target: [String: JSONValue] {
        ["parent_session_id": .string(parent), "run_id": .string(id), "generation": .integer(generation)]
    }
}

struct SubagentPanel: View {
    let context: DaemonContext
    @Binding var session: String
    @State private var sessionInput = ""
    @State private var revision = 0
    @State private var busy = false
    @State private var notice = ""
    @State private var steerTarget: SubagentRow?
    @State private var stopTarget: SubagentRow?
    @State private var message = ""
    @State private var urgent = true
    @State private var stopping = false

    private var canControl: Bool { context.availability(.feature_subagent_controls) == .available }

    var body: some View {
        Section("Subagents") {
            if context.availability(.feature_subagent_read) == .available {
                TextField("Parent Session Key", text: $sessionInput)
                    .onChange(of: session, initial: true) { sessionInput = session }
                Button("Open Session") { session = sessionInput.trimmingCharacters(in: .whitespacesAndNewlines) }
                if !session.isEmpty {
                    let parent = session
                    SurfaceRead(context, SubagentRPC.list, revision: context.subagentRevision + revision,
                                params: ["parent_session_id": .string(parent)], decode: { payload in
                        guard let records = payload["records"]?.array else { throw GatewayFailure.protocolViolation }
                        let rows = try records.map { try SubagentRow($0, parent: parent) }
                        guard Set(rows.map(\.id)).count == rows.count else { throw GatewayFailure.protocolViolation }
                        return rows
                    }) { rows in
                        if rows.isEmpty { Text("No subagents for this session") }
                        ForEach(rows) { row in
                            VStack(alignment: .leading) {
                                Text(row.summary).font(.headline)
                                Text("\(row.status) · Depth \(row.depth) · \(row.child)").foregroundStyle(.secondary)
                                if row.status == "running" {
                                    HStack {
                                        Button("Steer…") { message = ""; urgent = true; steerTarget = row }
                                        Button("Stop…", role: .destructive) { stopTarget = row; stopping = true }
                                    }.buttonStyle(.borderless).disabled(busy || !canControl)
                                }
                            }
                        }
                    }.id(parent)
                }
                if !notice.isEmpty { Text(notice) }
            } else { Text("Subagents are unavailable on this connection.") }
        }
        .sheet(item: $steerTarget) { row in
            Form {
                TextField("Steering Message", text: $message, axis: .vertical).lineLimit(3...8)
                Toggle("Urgent", isOn: $urgent)
                HStack {
                    Button("Cancel") { steerTarget = nil }.keyboardShortcut(.cancelAction)
                    Button("Send") {
                        let params = row.target.merging(["text": .string(message), "priority": .string(urgent ? "urgent" : "normal")]) { _, new in new }
                        steerTarget = nil
                        Task { await submit(SubagentRPC.steer, row: row, params: params) }
                    }.keyboardShortcut(.defaultAction)
                        .disabled(!canControl || busy || message.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || message.utf8.count > 65_536)
                }
            }.padding().frame(minWidth: 380)
        }
        .confirmationDialog("Stop this subagent?", isPresented: $stopping, presenting: stopTarget) { row in
            Button("Stop Subagent", role: .destructive) { Task { await submit(SubagentRPC.stop, row: row, params: row.target) } }
        }
    }

    @MainActor private func submit(_ rpc: SurfaceRPC, row: SubagentRow, params: [String: JSONValue]) async {
        guard canControl, !busy, row.parent == session, let fence = context.fence else { return }
        busy = true
        defer { busy = false }
        do {
            let reply = try await context.surfaceCall(rpc, params: params, fence: fence)
            let flag = rpc.method == SubagentRPC.steer.method ? "queued" : "cancellation_requested"
            guard reply["run_id"]?.string == row.id, reply[flag]?.bool == true else { throw GatewayFailure.protocolViolation }
            if row.parent == session { notice = flag == "queued" ? "Steering queued." : "Stop requested." }
        } catch {
            if context.fence == fence, row.parent == session { notice = errorText(error) }
        }
        if context.fence == fence, row.parent == session { revision += 1 }
    }
}
