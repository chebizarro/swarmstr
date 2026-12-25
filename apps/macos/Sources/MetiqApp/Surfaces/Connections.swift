import CoreImage.CIFilterBuiltins
import MetiqKit
import SwiftUI

enum ConnectionsContract {
    static let reads: [DaemonContext.Read: DesktopContract.Method] = [
        .channels: .method_channels_status, .memberships: .method_channels_list, .senders: .method_channels_pairing_list,
        .devices: .method_device_pair_list, .nodes: .method_node_pair_list
    ]

    static func invalidatedRead(_ event: DesktopContract.Event?) -> DaemonContext.Read? {
        switch event {
        case .event_channels_status_changed: .channels
        case .event_channel_pairing_requested, .event_channel_pairing_resolved: .senders
        case .event_device_pair_changed: .devices
        case .event_node_pair_requested, .event_node_pair_resolved: .nodes
        default: nil
        }
    }

    struct Action: Identifiable {
        let title: String
        let feature: DesktopContract.Feature
        let method: DesktopContract.Method
        let params: [String: JSONValue]
        var refresh: DaemonContext.Read? = nil
        var destructive: Bool {
            switch method {
            case .method_channels_leave, .method_channels_logout, .method_channels_stop,
                 .method_channels_pairing_dismiss, .method_whatsappweb_logout,
                 .method_device_pair_reject, .method_device_pair_remove,
                 .method_device_token_rotate, .method_device_token_revoke,
                 .method_node_pair_reject, .method_node_pair_remove: true
            default: false
            }
        }
        var id: String { method.rawValue }

        func requireConfirmation(_ confirmed: Bool) throws {
            guard !destructive || confirmed else { throw GatewayFailure.invalidRequest }
        }
    }

    static func linkValue(_ payload: JSONValue?, method: DesktopContract.Method) throws -> String {
        let field: String
        switch method {
        case .method_whatsappweb_auth_qr: field = "qr"
        case .method_whatsappweb_auth_pair_code: field = "pairing_code"
        default: throw GatewayFailure.invalidRequest
        }
        guard let value = payload?["result"]?[field]?.string, !value.isEmpty else {
            throw GatewayFailure.protocolViolation
        }
        return value
    }
}

struct ConnectionsSurface: View {
    typealias Action = ConnectionsContract.Action
    let context: DaemonContext
    @State private var denied: Set<DesktopContract.Method> = []
    @State private var error: String?
    @State private var pending: Action?
    @State private var dialogFence: DaemonContext.Fence?
    @State private var writing = false
    @State private var account = ""
    @State private var phone = ""
    @State private var qr: CGImage?
    @State private var code: String?
    @State private var credential: String?
    @State private var joinAddress = ""
    @State private var rename: Action?
    @State private var newName = ""

    var body: some View {
        Section("Channels") {
            availability("Channel status", .channels, feature: .feature_channels_read,
                         alternate: .feature_channels_live_status)
            ForEach(Array(channelRows.enumerated()), id: \.offset) { _, row in
                channel(row)
            }
            availability("Group memberships", .memberships, feature: .feature_channels_read)
            ForEach(rows(.memberships, "channels"), id: \.offset) { _, row in
                if let id = row["id"]?.string, row["type"]?.string == "nip29-group" {
                    LabeledContent("Group", value: id)
                    action(.init(title: "Leave Group", feature: .feature_channels_control, method: .method_channels_leave,
                                 params: ["channel_id": .string(id)], refresh: .memberships))
                }
            }
            TextField("NIP-29 group address", text: $joinAddress)
            action(.init(title: "Join Group", feature: .feature_channels_control, method: .method_channels_join,
                         params: ["type": .string("nip29-group"), "group_address": .string(wireTrim(joinAddress))], refresh: .memberships),
                   inputReady: !wireTrim(joinAddress).isEmpty)
        }
        Section("WhatsApp Linked Device") {
            TextField("Account ID", text: $account)
            TextField("Phone number", text: $phone)
            let target: [String: JSONValue] = ["account_id": .string(wireTrim(account))]
            action(.init(title: "Show QR Code", feature: .feature_whatsapp_link, method: .method_whatsappweb_auth_qr,
                         params: target), inputReady: !wireTrim(account).isEmpty)
            action(.init(title: "Request Pairing Code", feature: .feature_whatsapp_link, method: .method_whatsappweb_auth_pair_code,
                         params: target.merging(["phone_number": .string(wireTrim(phone))]) { _, new in new }),
                   inputReady: !wireTrim(account).isEmpty && !wireTrim(phone).isEmpty)
            action(.init(title: "Log Out WhatsApp", feature: .feature_whatsapp_link, method: .method_whatsappweb_logout,
                         params: target, refresh: .channels), inputReady: !wireTrim(account).isEmpty)
            if let qr { Image(decorative: qr, scale: 1).accessibilityLabel("WhatsApp linking QR code") }
            if let code { LabeledContent("Pairing Code", value: code).textSelection(.enabled) }
        }
        Section("Sender Requests") {
            availability("Sender requests", .senders, feature: .feature_sender_pairing)
            ForEach(rows(.senders, "requests"), id: \.offset) { _, row in
                if let id = row["request_id"]?.string, let provider = row["channel"]?.string,
                   let account = row["account_id"]?.string {
                    let params: [String: JSONValue] = ["request_id": .string(id), "channel": .string(provider), "account_id": .string(account)]
                    LabeledContent(row["sender_id"]?.string ?? id, value: "\(provider) · \(account)")
                    action(.init(title: "Approve Sender", feature: .feature_sender_pairing, method: .method_channels_pairing_approve,
                                 params: params, refresh: .senders))
                    action(.init(title: "Dismiss Sender", feature: .feature_sender_pairing, method: .method_channels_pairing_dismiss,
                                 params: params, refresh: .senders))
                }
            }
        }
        Section("Pair a Device") {
            action(.init(title: "Create Read-Only Setup Code", feature: .feature_device_pair_code, method: .method_device_pair_code,
                         params: ["scopes": .array([.string("operator.read")])]))
        }
        pairingSection(device: true)
        pairingSection(device: false)
        if let credential {
            Section("One-Time Credential") {
                Text("Give this credential only to the intended device. It is not stored by this page.")
                Text(credential).textSelection(.enabled)
                Button("Dismiss Credential") { self.credential = nil }
            }
        }
        if let error { Text(error).foregroundStyle(.red) }
        Color.clear.frame(height: 0)
            .confirmationDialog(pending?.title ?? "", isPresented: Binding(
                get: { pending != nil }, set: { if !$0 { pending = nil } }), titleVisibility: .visible) {
                    if let pending {
                        Button(pending.title, role: .destructive) {
                            guard let dialogFence, context.fence == dialogFence else { return }
                            perform(pending, confirmed: true)
                        }
                    }
                    Button("Cancel", role: .cancel) {}
                } message: { Text("This action can interrupt access or remove credentials.") }
            .alert("Rename", isPresented: Binding(get: { rename != nil }, set: { if !$0 { rename = nil } })) {
                TextField("Name", text: $newName)
                Button("Rename") {
                    if let rename, let dialogFence, context.fence == dialogFence, !wireTrim(newName).isEmpty {
                        let field = rename.method == .method_device_pair_rename ? "label" : "name"
                        perform(.init(title: rename.title, feature: rename.feature, method: rename.method,
                                      params: rename.params.merging([field: .string(wireTrim(newName))]) { _, new in new },
                                      refresh: rename.refresh))
                    }
                }
                Button("Cancel", role: .cancel) {}
            }
    }

    private var channelRows: [JSONValue] {
        let snapshot = context.connectionReads[.channels]
        return (snapshot?["channels"]?.array ?? []) + (snapshot?["channel_accounts"]?.array ?? [])
    }

    private func rows(_ read: DaemonContext.Read, _ field: String) -> [(offset: Int, element: JSONValue)] {
        Array((context.connectionReads[read]?[field]?.array ?? []).enumerated())
    }

    @ViewBuilder private func availability(_ title: String, _ read: DaemonContext.Read,
                                            feature: DesktopContract.Feature, alternate: DesktopContract.Feature? = nil) -> some View {
        if let error = context.readErrors[read] { LabeledContent(title, value: error) }
        else if context.availability(feature) != .available &&
                    (alternate.map(context.availability) ?? .unsupported) != .available {
            LabeledContent(title, value: "Unavailable")
        }
    }

    @ViewBuilder private func channel(_ row: JSONValue) -> some View {
        if let provider = row["channel"]?.string ?? row["provider"]?.string {
            let account = row["account_id"]?.string
            let status = switch row["health"]?.string {
                case "auth_failed": "Authentication required"
                case "connecting": "Connecting"
                case "disconnected": "Disconnected"
                case "connected": "Connected"
                default: row["state"]?.string ?? row["status"]?.string ?? "Configured"
            }
            LabeledContent(account.map { "\(provider) · \($0)" } ?? provider, value: status)
            if let account {
                let target: [String: JSONValue] = ["channel": .string(provider), "account_id": .string(account)]
                action(.init(title: "Start", feature: .feature_channels_control, method: .method_channels_start,
                             params: target, refresh: .channels))
                action(.init(title: "Stop", feature: .feature_channels_control, method: .method_channels_stop,
                             params: target, refresh: .channels))
            }
            if provider == "nostr", account == nil {
                action(.init(title: "Log Out", feature: .feature_channels_control, method: .method_channels_logout,
                             params: ["channel": .string(provider)], refresh: .channels))
            }
        }
    }

    @ViewBuilder private func pairingSection(device: Bool) -> some View {
        let read: DaemonContext.Read = device ? .devices : .nodes
        let feature: DesktopContract.Feature = device ? .feature_device_management : .feature_node_management
        Section(device ? "Devices" : "Nodes") {
            availability(device ? "Device management" : "Node management", read, feature: feature)
            ForEach(rows(read, "pending"), id: \.offset) { _, row in
                if let id = row["request_id"]?.string {
                    LabeledContent("Request", value: row["display_name"]?.string ?? row["label"]?.string ?? id)
                    let params: [String: JSONValue] = ["request_id": .string(id)]
                    action(.init(title: "Approve", feature: feature, method: device ? .method_device_pair_approve : .method_node_pair_approve,
                                 params: params, refresh: read))
                    action(.init(title: "Reject", feature: feature, method: device ? .method_device_pair_reject : .method_node_pair_reject,
                                 params: params, refresh: read))
                }
            }
            ForEach(rows(read, "paired"), id: \.offset) { _, row in
                let field = device ? "device_id" : "node_id"
                if let id = row[field]?.string {
                    let params: [String: JSONValue] = [field: .string(id)]
                    let title = row["display_name"]?.string ?? row["label"]?.string ?? id
                    LabeledContent(device ? "Device" : "Node", value: title)
                    let renameAction = Action(title: "Rename", feature: feature,
                                              method: device ? .method_device_pair_rename : .method_node_rename,
                                              params: params, refresh: read)
                    Button(allows(renameAction) ? "Rename" : "Rename (Unavailable)") {
                        dialogFence = context.fence
                        newName = title
                        rename = renameAction
                    }
                        .disabled(!allows(renameAction))
                    action(.init(title: device ? "Remove Device" : "Remove Node and Revoke Access", feature: feature,
                                 method: device ? .method_device_pair_remove : .method_node_pair_remove,
                                 params: params, refresh: read))
                    if device {
                        let roles = (row["tokens"]?.array ?? []).compactMap { $0["role"]?.string }
                        ForEach(Array(Set(roles)).sorted(), id: \.self) { role in
                            let token = params.merging(["role": .string(role)]) { _, new in new }
                            action(.init(title: "Rotate \(role) Token", feature: feature, method: .method_device_token_rotate,
                                         params: token, refresh: read))
                            action(.init(title: "Revoke \(role) Token", feature: feature, method: .method_device_token_revoke,
                                         params: token, refresh: read))
                        }
                    }
                }
            }
        }
    }

    private func allows(_ action: Action) -> Bool {
        context.availability(action.feature) == .available && !denied.contains(action.method) && !writing
    }

    @ViewBuilder private func action(_ action: Action, inputReady: Bool = true) -> some View {
        let unavailable = context.availability(action.feature) != .available || denied.contains(action.method)
        Button(unavailable ? "\(action.title) (Unavailable)" : action.title) {
            if action.destructive {
                dialogFence = context.fence
                pending = action
            } else { perform(action) }
        }.disabled(!allows(action) || !inputReady)
    }

    private func perform(_ action: Action, confirmed: Bool = false) {
        guard allows(action), let fence = context.fence else { return }
        writing = true
        error = nil
        qr = nil
        code = nil
        credential = nil
        context.launch {
            defer { writing = false }
            do {
                let result = try await context.connectionAction(action, fence: fence, confirmed: confirmed)
                switch action.method {
                case .method_whatsappweb_auth_qr:
                    let value = try ConnectionsContract.linkValue(result, method: action.method)
                    let filter = CIFilter.qrCodeGenerator()
                    filter.message = Data(value.utf8)
                    if let output = filter.outputImage {
                        let scaled = output.composited(over: CIImage(color: .white))
                            .cropped(to: output.extent.insetBy(dx: -4, dy: -4))
                            .transformed(by: .init(scaleX: 4, y: 4))
                        qr = CIContext().createCGImage(scaled, from: scaled.extent)
                    }
                    if qr == nil { throw GatewayFailure.protocolViolation }
                case .method_whatsappweb_auth_pair_code:
                    code = try ConnectionsContract.linkValue(result, method: action.method)
                case .method_device_pair_code:
                    guard let value = result?["code"]?.string else { throw GatewayFailure.protocolViolation }
                    credential = value
                case .method_device_token_rotate:
                    guard let value = result?["token"]?.string else { throw GatewayFailure.protocolViolation }
                    credential = value
                default: break
                }
            } catch {
                guard context.fence == fence else { return }
                if let rejection = error as? GatewayRejection,
                   ["FORBIDDEN", "NOT_LINKED", "NOT_PAIRED"].contains(rejection.code) || ["METHOD_SCOPE_REQUIRED", "OPERATOR_ROLE_DENIED", "METHOD_ROLE_DENIED"]
                    .contains(rejection.details?["code"]?.string ?? "") { denied.insert(action.method) }
                if error as? GatewayFailure == .permissionDenied { denied.insert(action.method) }
                self.error = errorText(error)
            }
        }
    }
}
