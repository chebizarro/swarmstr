import SwiftUI
import MetiqKit

enum RoutineData {
    static let list = SurfaceRPC(.feature_routine_read, .method_cron_list)
    static let history = SurfaceRPC(.feature_routine_read, .method_cron_runs)
    static let run = SurfaceRPC(.feature_routine_run, .method_cron_run)

    static func jobs(_ payload: JSONValue) throws -> [SurfaceRow] {
        try surfaceRows(payload, key: "jobs", id: "id") {
            guard let schedule = $0["schedule"]?.string else { return nil }
            return schedule + ($0["enabled"]?.bool == false ? " (disabled)" : "")
        }
    }

    static func runs(_ payload: JSONValue) throws -> [SurfaceRow] {
        try surfaceRows(payload, key: "runs", id: "run_id") { $0["status"]?.string }
    }
}

struct Routines: View {
    let context: DaemonContext

    var body: some View {
        Form {
            Section("Scheduled Jobs") {
                SurfaceRead(context, RoutineData.list, revision: context.cronRevision,
                            params: ["limit": .integer(100)], decode: RoutineData.jobs) { jobs in
                    if jobs.isEmpty { Text("No scheduled jobs.") }
                    ForEach(jobs) { RoutineJob(context: context, job: $0) }
                }
            }
        }.formStyle(.grouped)
    }
}

private struct RoutineJob: View {
    let context: DaemonContext
    let job: SurfaceRow
    @State private var expanded = false
    @State private var confirmation: DaemonContext.Fence?
    @State private var status: String?
    @State private var busy = false
    @State private var refresh = 0

    var body: some View {
        DisclosureGroup(isExpanded: $expanded) {
            if expanded {
                Text("Run History").font(.headline)
                SurfaceRead(context, RoutineData.history, revision: context.cronRevision + refresh,
                            params: ["id": .string(job.id)], decode: RoutineData.runs) { runs in
                    if runs.isEmpty { Text("No runs recorded.") }
                    ForEach(runs) { LabeledContent($0.id, value: $0.detail) }
                }
                if context.availability(.feature_routine_run) == .available {
                    Button("Run Now…") { confirmation = context.fence }.disabled(busy)
                }
                if let status { Text(status) }
            }
        } label: {
            LabeledContent(job.id, value: job.detail)
        }
        .confirmationDialog("Run \(job.id) now?", isPresented: Binding(
            get: { confirmation != nil }, set: { if !$0 { confirmation = nil } }
        ), titleVisibility: .visible, presenting: confirmation) { fence in
            Button("Run Now") {
                busy = true
                status = nil
                context.launch {
                    defer { busy = false }
                    do {
                        try await context.runRoutine(job.id, fence: fence)
                        status = "Run recorded."
                        refresh += 1
                    } catch { status = errorText(error) }
                }
            }
            Button("Cancel", role: .cancel) {}
        } message: { _ in
            Text("This starts the job immediately and may change data or contact external services.")
        }
    }
}
