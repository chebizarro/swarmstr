import Foundation

@testable import MetiqKit
import Testing
@testable import MetiqApp

@Test func connectionEventSelectsStatusRefresh() {
    #expect(ConnectionsContract.invalidatedRead(.event_channels_status_changed) == .channels)
    #expect(ConnectionsContract.reads[.channels] == .method_channels_status)
    #expect(ConnectionsContract.invalidatedRead(.event_chat) == nil)
}

@Test func whatsappDecodesBridgeResultWithoutFallbackFields() throws {
    let fixture: JSONValue = .object(["result": .object([
        "qr": .string("fixture-qr"), "pairing_code": .string("FIXTURE1")
    ])])
    #expect(try ConnectionsContract.linkValue(fixture, method: .method_whatsappweb_auth_qr) == "fixture-qr")
    #expect(try ConnectionsContract.linkValue(fixture, method: .method_whatsappweb_auth_pair_code) == "FIXTURE1")
    #expect(throws: GatewayFailure.protocolViolation) {
        try ConnectionsContract.linkValue(.object(["qr": .string("flat")]), method: .method_whatsappweb_auth_qr)
    }
}

@Test func connectionRemovalAndTokenControlsRequireConfirmation() throws {
    for method: DesktopContract.Method in [.method_device_pair_remove, .method_device_token_rotate, .method_device_token_revoke] {
        let action = ConnectionsContract.Action(title: "Device action", feature: .feature_device_management,
            method: method, params: ["device_id": .string("fixture")])
        #expect(DesktopContract.features[action.feature]?.methods.contains(method) == true)
        #expect(throws: GatewayFailure.invalidRequest) { try action.requireConfirmation(false) }
        try action.requireConfirmation(true)
    }
}

@Test func unqualifiedConnectionsControlsStayUnavailable() async throws {
    let fixture = try FakeConnection()
    for feature: DesktopContract.Feature in [.feature_channels_live_status, .feature_whatsapp_link,
                                            .feature_device_management, .feature_node_management] {
        #expect(FeatureAvailability(feature, grant: fixture.grant) == .unsupported)
    }
}

@Test func channelReadRequiresBothMethodsAndOperatorReadScope() throws {
    func availability(methods: [String], scopes: [String]) throws -> FeatureAvailability {
        let wire: [String: Any] = [
            "type": "hello-ok", "protocol": 4,
            "server": ["connId": "fixture", "version": "v0.1.0-alpha.11"],
            "auth": ["role": "operator", "scopes": scopes],
            "features": ["methods": methods, "events": [],
                         "methodDescriptors": methods.map { ["name": $0, "scope": "operator.read"] }]
        ]
        let hello = try JSONDecoder().decode(Hello.self, from: JSONSerialization.data(withJSONObject: wire))
        return FeatureAvailability(.feature_channels_read, grant: try GatewayGrant(hello: hello))
    }
    #expect(try availability(methods: ["channels.status"], scopes: ["operator.read"]) == .unsupported)
    #expect(try availability(methods: ["channels.status", "channels.list"], scopes: ["operator.pairing"]) == .denied)
    #expect(try availability(methods: ["channels.status", "channels.list"], scopes: ["operator.read"]) == .available)
}
