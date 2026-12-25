import Foundation
import Testing
@testable import MetiqApp
@testable import MetiqKit

@Test @MainActor func ApprovalNotificationCannotDecide() throws {
    let profile = UUID()
    let inbox = try #require(NotificationRoute(profile: profile, section: .inbox))
    #expect(NotificationRoute(inbox.fields) == inbox)
    #expect(Set(inbox.fields.keys) == ["profile", "section"])
    for field in ["decision", "token", "command", "approvalId", "session"] {
        #expect(NotificationRoute(inbox.fields.merging([field: "allow"], uniquingKeysWith: { _, new in new })) == nil)
    }
    #expect(!OSIntegration.isNavigationAction("allow"))
    #expect(!OSIntegration.isNavigationAction("deny"))
    #expect(inbox.destination(in: nil) == nil)
}

@Test @MainActor func NotificationRouteReadGate() async throws {
    for (feature, method): (DesktopContract.Feature, DesktopContract.Method) in [
        (.feature_approvals_read, .method_exec_approval_list),
        (.feature_sessions, .method_sessions_list),
        (.feature_history, .method_chat_history),
    ] {
        let rule = try #require(DesktopContract.features[feature])
        func grant(_ names: [DesktopContract.Method], _ scopes: [String]) throws -> GatewayGrant {
            let descriptors = names.compactMap { name in
                DesktopContract.methods[name].map { ["name": name.rawValue, "scope": $0.scope] }
            }
            let frame: [String: Any] = [
                "type": "hello-ok", "protocol": 4, "server": ["connId": "fixture", "version": "v0.1.0-alpha.11"],
                "auth": ["role": "operator", "scopes": scopes], "features": [
                    "methods": names.map(\.rawValue), "events": rule.events.map(\.rawValue),
                    "methodDescriptors": descriptors,
                ],
            ]
            let hello = try JSONDecoder().decode(Hello.self, from: JSONSerialization.data(withJSONObject: frame))
            return try GatewayGrant(hello: hello)
        }
        let missing = try grant(rule.methods.filter { $0 != method }, rule.allScopes)
        let unscoped = try grant(rule.methods, [])
        let admitted = try grant(rule.methods, rule.allScopes)
        let denied = try JSONDecoder().decode(GatewayRejection.self, from: Data(
            #"{"code":"INVALID_REQUEST","message":"denied","details":{"code":"METHOD_SCOPE_REQUIRED"}}"#.utf8
        ))
        let rpc = SurfaceRPC(feature, method)
        var sent = 0
        for (candidate, expected) in [(missing, GatewayFailure.unsupported), (unscoped, .permissionDenied), (admitted, .permissionDenied)] {
            await #expect(throws: expected) {
                try await rpc.call(grant: candidate, minimum: rule.minimumDaemonBuild) { _, _ in
                    sent += 1
                    throw denied
                }
            }
        }
        #expect(sent == 1)
    }
}
