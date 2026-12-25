import CryptoKit
import Foundation
import MetiqKit

func runLive(endpoint: URL, releaseModel: URL) async throws {
    // Same synthetic issuer/device identity as the Go fixture's independent ACL.
    var seed = Data(repeating: 0, count: 32)
    seed[0] = 42
    let key = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
    let vault = MemoryDeviceVault(key: key)
    let readWriteApprovals = ["operator.read", "operator.write", "operator.approvals"]
    let scopes = JSONValue.object(["scopes": .array(readWriteApprovals.map(JSONValue.string))])
    let names = ["chat", "exec.approval.requested", "exec.approval.resolved"]
    let metadata = ClientMetadata(id: "contract-live", version: "test", platform: "test", mode: "cli")
    let options = GatewayOptions(endpoint: endpoint, client: metadata, scopes: readWriteApprovals, vault: vault)
    let issuerOptions = GatewayOptions(endpoint: endpoint, client: metadata, scopes: readWriteApprovals + ["operator.admin"], vault: vault) {
        GatewayCredentials(token: "contract-fixture-shared")
    }
    try await GatewayConnection.withConnection(issuerOptions) { issuer in
        // Headless reads against the disposable Go loopback daemon, not SwiftUI rendering.
        for method in ["config.desktopSchema", "config.desktopGet", "channels.list", "channels.status",
                       "plugins.list", "skills.status", "mcp.list", "users.self", "users.list", "agents.list",
                       "tasks.list", "cron.list", "artifacts.list", "health", "status", "usage.status", "diagnostics.doctor"] {
            let reply = try await issuer.call(method)
            try check(reply != nil && reply != .null, "G7 fixture read returned no projection: \(method)")
            print("G7 fixture read: \(method)")
        }
        let pairing = try await issuer.call("device.pair.code", params: scopes)
        guard let code = pairing?["code"]?.string, !code.isEmpty,
              pairing?["expiresAtMs"]?.integer != nil,
              Set(pairing?["scopes"]?.array?.compactMap(\.string) ?? []) == Set(readWriteApprovals) else {
            throw CheckFailure("missing or invalid pairing code")
        }
        let redeem = GatewayOptions(endpoint: endpoint, client: metadata, scopes: readWriteApprovals, vault: vault) {
            GatewayCredentials(bootstrapToken: code)
        }
        let firstID = try await GatewayConnection.withConnection(redeem) { paired in
            try check(Set(paired.grant.scopes) == Set(readWriteApprovals), "wrong paired grants")
            let token = await vault.loadDeviceToken()
            try check(token?.isEmpty == false, "pairing completed without a stored credential")
            do {
                _ = try await paired.call("device.pair.code", params: scopes)
                throw CheckFailure("paired client acquired admin scope")
            } catch GatewayFailure.permissionDenied { }
            // Exercise remote enforcement separately from the production client's
            // fail-closed local scope gate.
            do {
                _ = try await paired.request("device.pair.code", params: .object(["scopes": .array([.string("operator.read")])]))
                throw CheckFailure("daemon granted paired client admin scope")
            } catch let rejection as GatewayRejection {
                let info = String(decoding: try JSONEncoder().encode(rejection.details), as: UTF8.self)
                try check(info.contains("METHOD_SCOPE_REQUIRED"), "wrong remote scope rejection")
            }
            let events = try await paired.subscribe(names)
            // `agent` is the live fixture's local run trigger, not chat.send.
            let accepted = try await paired.call("agent", params: .object([
                "session_id": .string("contract-live"), "message": .string("Say contract ok"),
            ]))
            guard let run = accepted?["run_id"]?.string else { throw CheckFailure("agent did not accept a run") }
            var preview = ChatPreview(generation: paired.generation)
            var didRelease = false
            for try await event in events where event.push.name == "chat" {
                let chat = try ChatEvent(event.push)
                if chat.runID != run { continue }
                try preview.apply(event)
                if !didRelease, chat.state == .delta, preview.text == "contract " {
                    try await fixtureBarrier(releaseModel)
                    didRelease = true
                }
                if preview.terminal { break }
            }
            try check(didRelease && preview.last?.state == .final && preview.text == "contract ok", "incorrect chat stream")
            return paired.generation
        }
        let approval = try await issuer.call("exec.approval.request", params: .object([
            "command": .string("/bin/echo fixture"), "command_argv": .array([.string("/bin/echo"), .string("fixture")]),
            "timeout_ms": .integer(30_000),
        ]))
        guard let id = approval?["id"]?.string, !id.isEmpty else { throw CheckFailure("missing server-assigned approval ID") }
        try await GatewayConnection.withConnection(options) { paired in
            try check(firstID != paired.generation && Set(paired.grant.scopes) == Set(readWriteApprovals), "failed fresh token admission")
            let events = try await paired.subscribe(names)
            let list = try await paired.call("exec.approval.list")
            guard let pending = list?.array?.first(where: { $0["id"]?.string == id }),
                  pending["status"]?.string == "pending", pending["expiresAtMs"]?.integer != nil,
                  pending["allowedDecisions"]?.array?.contains(.string("deny")) == true else {
                throw CheckFailure("reconnect omitted the offline approval")
            }
            let resolved = try await paired.call("exec.approval.resolve", params: .object(["id": .string(id), "decision": .string("deny")]))
            try check(resolved?["ok"]?.bool == true && resolved?["id"]?.string == id &&
                      resolved?["decision"]?.string == "deny" && resolved?["resolved"]?.object != nil, "incorrect approval resolve result")
            var iterator = events.makeAsyncIterator()
            guard let event = try await iterator.next() else { throw CheckFailure("missing approval resolution push") }
            try check(event.generation == paired.generation && event.push.name == "exec.approval.resolved" &&
                      event.push.payload?["id"]?.string == id && event.push.payload?["decision"]?.string == "deny" &&
                      event.push.payload?["ts_ms"]?.integer != nil, "incorrect approval resolution push")
            let sessions = try await paired.call("sessions.list", params: .object(["limit": .integer(10)]))
            try check(sessions?["sessions"]?.array?.allSatisfy { $0["key"]?.string?.isEmpty == false } == true, "incorrect session list")
            try await paired.unsubscribe()
            let end = try await iterator.next()
            try check(end == nil, "unsubscribe did not finish the event stream")
        }
    }
}
