import Foundation
import Testing
@testable import MetiqApp
@testable import MetiqKit

@Test @MainActor func capabilityGateDoesNotSendWithoutMethodOrScope() async throws {
    let feature = DesktopContract.Feature.feature_skills_upload
    let method = DesktopContract.Method.method_skills_upload_begin
    let methods = try #require(DesktopContract.features[feature]?.methods.map(\.rawValue))
    func grant(_ names: [String], _ scopes: [String]) throws -> GatewayGrant {
        let frame: [String: Any] = [
            "type": "hello-ok", "protocol": 4, "server": ["connId": "fixture", "version": "v0.1.0-alpha.11.w73"],
            "auth": ["role": "operator", "scopes": scopes],
            "features": ["methods": names, "events": [], "methodDescriptors": names.map {
                ["name": $0, "scope": "operator.admin"]
            }]
        ]
        return try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: JSONSerialization.data(withJSONObject: frame)))
    }

    let rpc = SurfaceRPC(feature, method)
    let missing = try grant(methods.filter { $0 != method.rawValue }, ["operator.admin"])
    let readOnly = try grant(methods, ["operator.read"])
    let full = try grant(methods, ["operator.admin"])
    let denied = try JSONDecoder().decode(GatewayRejection.self, from: Data(
        #"{"code":"INVALID_REQUEST","message":"denied","details":{"code":"METHOD_SCOPE_REQUIRED"}}"#.utf8
    ))
    var sent = 0
    for (candidate, expected) in [(missing, GatewayFailure.unsupported), (readOnly, .permissionDenied), (full, .permissionDenied)] {
        await #expect(throws: expected) {
            try await rpc.call(grant: candidate, minimum: "v0.1.0-alpha.11.w73") { _, _ in
                sent += 1
                throw denied
            }
        }
    }
    #expect(sent == 1)
}

@Test func knownCapabilityDescriptors() {
    for (wire, label) in [("", "Card"), ("card", "Card"), ("full-bleed", "Full Bleed"), ("frameless", "Frameless")] {
        #expect(CapabilityData.presentation(.object(["presentation": .string(wire)])) == label)
    }
    #expect(CapabilityData.presentation(.object(["presentation": .string("html")])) == nil)
}
