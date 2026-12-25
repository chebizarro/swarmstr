import SwiftUI
import MetiqKit

struct SurfaceRPC {
    let feature: DesktopContract.Feature
    let method: DesktopContract.Method

    init(_ feature: DesktopContract.Feature, _ method: DesktopContract.Method) {
        self.feature = feature
        self.method = method
    }

    @MainActor func call(params: [String: JSONValue] = [:], grant: GatewayGrant?,
                         minimum: String?, preserveRejection: Bool = false, send: (String, JSONValue) async throws -> JSONValue?) async throws -> JSONValue {
        guard DesktopContract.features[feature]?.methods.contains(method) == true else { throw GatewayFailure.unsupported }
        switch FeatureAvailability(feature, grant: grant, minimum: minimum) {
        case .available: break
        case .denied: throw GatewayFailure.permissionDenied
        case .disconnected: throw GatewayFailure.closed
        case .unsupported: throw GatewayFailure.unsupported
        }
        do {
            guard let reply = try await send(method.rawValue, .object(params)) else { throw GatewayFailure.protocolViolation }
            return reply
        } catch let rejection as GatewayRejection {
            if preserveRejection { throw rejection }
            let reason = rejection.details?["code"]?.string ?? ""
            if ["NOT_LINKED", "NOT_PAIRED"].contains(rejection.code) ||
               ["METHOD_SCOPE_REQUIRED", "METHOD_ROLE_DENIED", "OPERATOR_ROLE_DENIED"].contains(reason) {
                throw GatewayFailure.permissionDenied
            }
            throw rejection
        }
    }
}

struct SurfaceRow: Identifiable, Equatable, Sendable {
    let id: String
    let detail: String
}

func surfaceRows(_ payload: JSONValue, key: String, id: String,
                 detail: (JSONValue) -> String?) throws -> [SurfaceRow] {
    guard let values = payload[key]?.array else { throw GatewayFailure.protocolViolation }
    var seen: Set<String> = []
    return try values.map {
        guard let identifier = $0[id]?.string, !identifier.isEmpty, seen.insert(identifier).inserted,
              let value = detail($0) else { throw GatewayFailure.protocolViolation }
        return SurfaceRow(id: identifier, detail: value)
    }
}

struct SurfaceRead<Value: Sendable, Content: View>: View {
    let context: DaemonContext
    let rpc: SurfaceRPC
    let revision: Int
    let params: [String: JSONValue]
    let decode: (JSONValue) throws -> Value
    let display: (Value) -> Content

    @State private var refresh = 0
    @State private var result: Value?
    @State private var failure: String?
    @State private var busy = false

    init(_ context: DaemonContext, _ rpc: SurfaceRPC, revision: Int = 0,
         params: [String: JSONValue] = [:], decode: @escaping (JSONValue) throws -> Value,
         @ViewBuilder display: @escaping (Value) -> Content) {
        self.context = context
        self.rpc = rpc
        self.revision = revision
        self.params = params
        self.decode = decode
        self.display = display
    }

    var body: some View {
        let availability = context.availability(rpc.feature)
        if availability == .available, let fence = context.fence {
            VStack(alignment: .leading, spacing: 6) {
                Button("Refresh") { refresh += 1 }.disabled(busy)
                if let failure { Text(failure) }
                if busy { ProgressView() }
                if let result { display(result) }
            }
            .task(id: ReadID(fence: fence, revision: revision, refresh: refresh)) {
                failure = nil
                busy = true
                defer { if !Task.isCancelled { busy = false } }
                do {
                    let value = try decode(await context.surfaceCall(rpc, params: params, fence: fence))
                    if !Task.isCancelled { result = value }
                } catch {
                    if !Task.isCancelled { result = nil; failure = errorText(error) }
                }
            }
            .id(fence)
        } else {
            Text(availability == .denied ? "Permission denied." :
                 availability == .disconnected ? "Connect to a daemon to continue." :
                 "Unavailable on this daemon build.")
        }
    }

    private struct ReadID: Equatable {
        let fence: DaemonContext.Fence
        let revision: Int
        let refresh: Int
    }
}
