import SwiftUI
import MetiqKit

enum OverviewData {
    static let health = SurfaceRPC(.feature_daemon_health, .method_health)
    static let status = SurfaceRPC(.feature_daemon_health, .method_status)
    static let usage = SurfaceRPC(.feature_usage, .method_usage_status)

    static func healthRows(_ payload: JSONValue) throws -> [SurfaceRow] {
        guard let ok = payload["ok"]?.bool else { throw GatewayFailure.protocolViolation }
        return [.init(id: "Health", detail: ok ? "Healthy" : "Unhealthy")]
    }

    static func statusRows(_ payload: JSONValue) throws -> [SurfaceRow] {
        guard let uptime = payload["uptime_seconds"]?.integer else { throw GatewayFailure.protocolViolation }
        return [.init(id: "Daemon Uptime", detail: "\(uptime) s")]
    }

    static func usageRows(_ payload: JSONValue) throws -> [SurfaceRow] {
        guard let totals = payload["totals"]?.object else { throw GatewayFailure.protocolViolation }
        return [("control_calls", "Control Calls"), ("chat_aborts", "Chat Aborts"),
                ("dm_inbound", "Messages Received"), ("dm_outbound", "Messages Sent")].compactMap { key, label in
            totals[key]?.integer.map { .init(id: label, detail: String($0)) }
        }
    }
}

struct OverviewMetrics: View {
    let context: DaemonContext

    var body: some View {
        GroupBox("Daemon Health") {
            SurfaceRead(context, OverviewData.health, revision: context.healthRevision, decode: OverviewData.healthRows) { fields($0) }
            SurfaceRead(context, OverviewData.status, revision: context.healthRevision, decode: OverviewData.statusRows) { fields($0) }
        }
        GroupBox("Usage") {
            SurfaceRead(context, OverviewData.usage, decode: OverviewData.usageRows) { fields($0) }
        }
    }

    private func fields(_ rows: [SurfaceRow]) -> some View {
        ForEach(rows) { LabeledContent($0.id, value: $0.detail) }
    }
}
