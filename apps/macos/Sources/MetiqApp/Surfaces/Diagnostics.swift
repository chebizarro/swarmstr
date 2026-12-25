import SwiftUI
import MetiqKit

enum DoctorData {
    static let report = SurfaceRPC(.feature_doctor, .method_diagnostics_doctor)

    static func checks(_ payload: JSONValue) throws -> [SurfaceRow] {
        try surfaceRows(payload, key: "checks", id: "id") { row in
            guard let id = row["id"]?.string, let status = row["status"]?.string,
                  let message = row["message"]?.string else { return nil }
            let remediation: String
            switch (id, status) {
            case (_, "pass"): remediation = ""
            case ("bootstrap", _): remediation = " Ask the daemon operator to check the bootstrap file and its permissions."
            case ("relays", _): remediation = " Configure the daemon’s read and write relays."
            case ("memory", _): remediation = " Check whether a local memory index is configured."
            case ("admin", _): remediation = " Check HTTP admin reachability from the daemon host."
            default: remediation = " Review this check with the daemon operator."
            }
            return "\(status.capitalized): \(message)\(remediation)"
        }
    }
}

struct DoctorChecks: View {
    let context: DaemonContext

    var body: some View {
        Section("Daemon Checks") {
            SurfaceRead(context, DoctorData.report, decode: DoctorData.checks) { checks in
                if checks.isEmpty { Text("No checks reported.") }
                ForEach(checks) { LabeledContent($0.id.capitalized, value: $0.detail) }
            }
        }
    }
}
