import CoreImage.CIFilterBuiltins
import MetiqKit
import SwiftUI
import UniformTypeIdentifiers
import Vision

@MainActor @Observable final class MemorySyncCeremony {
    var fence: DaemonContext.Fence?
    private var early: [JSONValue] = []
    private var kind: String?
    private(set) var operation = UUID()
    private(set) var id: String?
    private(set) var state = ""
    private(set) var message = ""
    private(set) var uri: String?
    private(set) var code: String?
    private(set) var relays: [String] = []
    private(set) var ignored = 0
    @ObservationIgnored var approve: (URL) -> Void = { NSWorkspace.shared.open($0) }
    private var opened: Set<URL> = []
    var active: Bool { kind != nil }

    func begin(_ kind: String, fence: DaemonContext.Fence? = nil) {
        self.fence = fence
        self.kind = kind
        operation = UUID()
        early = []; opened = []; id = nil; uri = nil; code = nil
        relays = []; ignored = 0; state = "waiting"; message = "Waiting for the other device…"
    }

    func started(_ reply: JSONValue) {
        guard let kind, let id = reply[kind == "pair" ? "pairingId" : "connectId"]?.string, !id.isEmpty else {
            finish("The daemon did not return an operation ID."); return
        }
        self.id = id
        uri = reply["uri"]?.string
        relays = reply["relays"]?.array?.compactMap(\.string) ?? []
        let pending = early
        early = []
        for event in pending { receive(event) }
    }

    func receive(_ event: JSONValue) {
        guard let kind, event["kind"]?.string == kind, let eventID = event["id"]?.string else { return }
        guard let id else {
            if early.count == 32 { finish("Too many pairing events. Check the destination before trying again.") }
            else { early.append(event) }
            return
        }
        guard eventID == id, let next = event["state"]?.string else { return }
        relays = event["relays"]?.array?.compactMap(\.string) ?? relays
        ignored = max(ignored, Int(clamping: event["ignoredOffers"]?.integer ?? 0))
        switch next {
        case "authorize":
            message = "Approve this connection in your signer."
            if let raw = event["authUrl"]?.string, let url = URL(string: raw),
               ["http", "https"].contains(url.scheme?.lowercased() ?? ""), url.host != nil,
               url.user == nil, url.password == nil, opened.insert(url).inserted { approve(url) }
        case "compare":
            guard kind == "pair", state != "confirming", state != "transferring",
                  let value = event["code"]?.string, value.utf8.count == 6,
                  value.utf8.allSatisfy({ (48...57).contains($0) }) else { return }
            code = value; message = "Compare this code on both devices."
        case "transferring": code = nil; uri = nil; message = "Copying the key…"
        case "complete": finish(kind == "pair" ? "Key copy complete." : "Signer connected."); return
        case "failed":
            let reason = event["reason"]?.string
            switch reason {
            case "codes_do_not_match", "code_mismatch": finish("The codes did not match. The copy ended.")
            case "pairing_expired", "signer_invitation_expired": finish("The invitation expired. Start again.")
            case "pairing_denied": finish("The request was declined.")
            case "transfer_outcome_unknown_check_target": finish("The outcome is unknown. Check the destination before trying again.")
            default: finish("The operation failed." + (reason.map { " Reason: \($0)" } ?? ""))
            }
            return
        case "waiting": guard state == "waiting" else { return }
        default: return
        }
        state = next
    }

    func confirm(_ matches: Bool, passphrase: String) -> [String: JSONValue]? {
        guard state == "compare", code != nil, let id, !matches || !passphrase.isEmpty else { return nil }
        state = "confirming"; code = nil; uri = nil
        message = matches ? "Waiting for confirmation on both devices…" : "Ending the copy…"
        return ["pairingId": .string(id), "matches": .bool(matches), "passphrase": .string(matches ? passphrase : "")]
    }

    func finish(_ message: String) {
        kind = nil; id = nil; code = nil; uri = nil; early = []; opened = []
        state = "ended"; self.message = message
    }
}

struct MemorySyncView: View {
    typealias Method = DesktopContract.Method
    let context: DaemonContext
    let fence: DaemonContext.Fence
    private var ceremony: MemorySyncCeremony { context.memorySync }
    private var current: Bool { context.fence == fence && ceremony.fence == fence }
    private var busy: Bool { current && ceremony.active }
    private var paired: Bool { context.syncPairingAllowed }
    @State private var status: JSONValue?
    @State private var devices: [JSONValue]?
    @State private var signer = ""
    @State private var invitation = ""
    @State private var passphrase = ""
    @State private var scan = false
    @State private var remove = false
    @State private var removing = false
    @State private var notice = ""
    @State private var wizard = false
    @State private var signerMode = true
    @State private var compareAccepted = false

    var body: some View {
        Form {
            Section("Sync Status") {
                if let status {
                    LabeledContent("Key Holder", value: status["keyHolder"]?.string ?? "Unknown")
                    if status["enabled"]?.bool != true || status["canDerive"]?.bool != true {
                        Text(status["reason"]?.string ?? (status["enabled"]?.bool == true ? "This device is read-only." : "Memory sync is off."))
                    }
                    if status["incomplete"]?.bool == true { Text("Sync history is incomplete.") }
                    ForEach(["held", "staged", "sealed", "unpublished", "unverified", "signer"], id: \.self) { key in
                        if let count = status[key]?.integer { LabeledContent(key.capitalized, value: "\(count)") }
                    }
                    if let relays = status["relays"]?.array, !relays.isEmpty {
                        DisclosureGroup("Relay Details") {
                            ForEach(Array(relays.enumerated()), id: \.offset) { _, row in
                                LabeledContent(row["url"]?.string ?? "Relay", value: relayHealth(row))
                            }
                        }
                    }
                }
                Button("Refresh Status and Key Copies") { Task { await refresh() } }
            }
            if paired || current {
                Section("Add a Device") {
                    if current && !ceremony.message.isEmpty { Text(ceremony.message) }
                    Button(busy ? "Show Pairing Progress…" : "Set Up Memory Sync…") {
                        compareAccepted = false
                        wizard = true
                    }.disabled(removing)
                }
            }
            if let devices {
                Section("Key Copies") {
                    if devices.isEmpty { Text("No key copies recorded.") }
                    ForEach(Array(devices.enumerated()), id: \.offset) { _, copy in
                        LabeledContent(copy["label"]?.string ?? "Device", value:
                            [copy["id"]?.string, copy["pairedAt"]?.string].compactMap { $0 }.joined(separator: " · "))
                    }
                }
            }
            if context.syncAllows(.method_memory_sync_disconnect) {
                Section("Removal") {
                    Text(Self.removal)
                    Button("Disconnect Memory Sync…", role: .destructive) { remove = true }.disabled(busy || removing)
                }
            }
            if !notice.isEmpty { Text(notice) }
        }.formStyle(.grouped)
            .sheet(isPresented: $wizard, onDismiss: clearInputs) { pairingSheet }
            .task(id: fence) { await refresh() }
            .onChange(of: ceremony.active) { _, active in
                if current && !active { Task { await refresh() } }
            }
            .onChange(of: ceremony.code) { _, _ in passphrase = ""; compareAccepted = false }
            .onDisappear(perform: clearInputs)
            .confirmationDialog("Disconnect Memory Sync?", isPresented: $remove) {
                Button("Disconnect", role: .destructive) { disconnect() }
            } message: { Text(Self.removal) }
    }

    private func clearInputs() { passphrase = ""; signer = ""; invitation = ""; compareAccepted = false }

    private var pairingSheet: some View {
        VStack(spacing: 0) {
            Form {
                if paired && !busy {
                    Section("1. Choose a Pairing Method") {
                        Picker("Pairing Method", selection: $signerMode) {
                            Text("Connect a Signer").tag(true)
                            Text("Copy a Key").tag(false)
                        }.pickerStyle(.segmented)
                    }
                }
                if paired && !busy && signerMode {
                    Section("2. Connect a Signer") {
                    SecureField("Bunker URI", text: $signer)
                    Button("Connect") { let uri = signer; signer = ""; start(.method_memory_sync_connect_start, ["signerUri": .string(uri)]) }
                        .disabled(!signer.hasPrefix("bunker://"))
                    Button("Show Signer QR Code") { start(.method_memory_sync_connect_start) }
                    }.disabled(removing)
                }
                if paired && !busy && !signerMode {
                    Section("2. Copy a Key") {
                    if status?["keyHolder"]?.string == "local" {
                        Button("Show Key Copy QR Code") { start(.method_memory_sync_pair_start) }
                    }
                    SecureField("Key Copy Invitation", text: $invitation)
                    Button("Read QR Image…") { scan = true }
                    Button("Accept Key Copy") { let uri = invitation; invitation = ""; start(.method_memory_sync_pair_accept, ["uri": .string(uri)]) }
                        .disabled(!invitation.hasPrefix("nostrpair://"))
                    }.disabled(removing)
                }
                if current {
                    Section(busy ? (ceremony.code == nil ? "Pairing Progress" : "Compare Codes") : "Pairing Result") {
                    Text(ceremony.message)
                    if let uri = ceremony.uri {
                        if let qr = Self.qrImage(uri) {
                            Image(decorative: qr, scale: 1).interpolation(.none)
                                .resizable().frame(width: 192, height: 192)
                                .frame(maxWidth: .infinity).accessibilityLabel("Pairing invitation QR code")
                        }
                        Button("Copy Invitation", systemImage: "doc.on.doc") {
                            NSPasteboard.general.clearContents()
                            NSPasteboard.general.setString(uri, forType: .string)
                        }
                    }
                        if !ceremony.relays.isEmpty || ceremony.ignored > 0 {
                            DisclosureGroup("Pairing Details") {
                                ForEach(Array(ceremony.relays.enumerated()), id: \.offset) { _, relay in Text(relay) }
                                if ceremony.ignored > 0 { Text("Ignored later offers: \(ceremony.ignored)") }
                            }
                        }
                        if let code = ceremony.code {
                            Text(code).font(.largeTitle.monospacedDigit()).textSelection(.enabled)
                                .accessibilityLabel("Comparison code \(code)")
                            if compareAccepted { SecureField("Passphrase", text: $passphrase) }
                            HStack {
                                Button("Codes Do Not Match", role: .destructive) { confirm(false) }
                                Spacer()
                                if compareAccepted {
                                    Button("Confirm Key Copy") { confirm(true) }.buttonStyle(.borderedProminent)
                                        .disabled(passphrase.isEmpty)
                                } else { Button("Codes Match") { compareAccepted = true }.buttonStyle(.borderedProminent) }
                            }
                        }
                    }
                }
                if !notice.isEmpty { Text(notice) }
            }.formStyle(.grouped)
            Divider()
            HStack {
                Spacer()
                Button(busy ? "Close" : "Done") { wizard = false }.keyboardShortcut(.cancelAction)
            }.padding(12)
        }.frame(minWidth: 450, idealWidth: 510, minHeight: 490)
            .fileImporter(isPresented: $scan, allowedContentTypes: [.image]) { result in
                do {
                    let url = try result.get()
                    let accessed = url.startAccessingSecurityScopedResource()
                    defer { if accessed { url.stopAccessingSecurityScopedResource() } }
                    let request = VNDetectBarcodesRequest()
                    request.symbologies = [.qr]
                    try VNImageRequestHandler(url: url).perform([request])
                    let found = request.results?.compactMap(\.payloadStringValue).filter { $0.hasPrefix("nostrpair://") }
                    guard let found, found.count == 1 else { notice = "Select an image with one key copy QR code."; return }
                    invitation = found[0]; notice = "QR invitation loaded."
                } catch { notice = "Could not read the QR image." }
            }
    }

    static let removal = "The device keeps memory already synced. Revoke signer access in the signer, especially if logout is unconfirmed. Key copies cannot be revoked; rotate the agent key to invalidate them."

    static func qrImage(_ uri: String) -> CGImage? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(uri.utf8)
        guard let output = filter.outputImage else { return nil }
        let border = output.extent.insetBy(dx: -4, dy: -4)
        let image = output.composited(over: CIImage(color: .white).cropped(to: border))
        let scaled = image.transformed(by: .init(scaleX: 8, y: 8))
        return CIContext().createCGImage(scaled, from: scaled.extent)
    }

    private func relayHealth(_ row: JSONValue) -> String {
        let flags = [row["connected"]?.bool == true ? "Connected" : "Offline",
                     row["authenticated"]?.bool == true ? "Authenticated" : "Not authenticated",
                     row["negentropy"]?.bool == true ? "Reconciliation available" : nil,
                     row["degraded"]?.bool == true ? "Degraded" : nil,
                     row["incomplete"]?.bool == true ? "Incomplete" : nil, row["reason"]?.string]
        return flags.compactMap { $0 }.joined(separator: " · ")
    }

    private func refresh() async {
        guard context.fence == fence else { return }
        do {
            let value = try await context.syncCall(.method_memory_sync_status, [:], fence: fence)
            guard context.fence == fence else { return }
            status = value
        } catch {
            guard context.fence == fence else { return }
            status = nil; notice = "Could not load memory sync status."
        }
        guard context.syncAllows(.method_memory_sync_devices_list) else { devices = nil; return }
        do {
            let value = try await context.syncCall(.method_memory_sync_devices_list, [:], fence: fence)
            guard context.fence == fence else { return }
            devices = value["devices"]?.array
        } catch {
            guard context.fence == fence else { return }
            devices = nil; notice = "Could not load key copies."
        }
    }

    private func start(_ method: Method, _ params: [String: JSONValue] = [:]) {
        guard context.fence == fence, paired, !busy, !removing else { return }
        notice = ""; passphrase = ""
        ceremony.begin(method == .method_memory_sync_connect_start ? "connect" : "pair", fence: fence)
        let operation = ceremony.operation
        Task {
            do {
                let reply = try await context.syncCall(method, params, fence: fence)
                if current && ceremony.operation == operation { ceremony.started(reply) }
            } catch {
                if current && ceremony.active && ceremony.operation == operation {
                    ceremony.finish("Could not start. Check the other device before trying again.")
                }
            }
        }
    }

    private func confirm(_ matches: Bool) {
        guard context.fence == fence, current, let id = ceremony.id,
              let params = ceremony.confirm(matches, passphrase: passphrase) else { return }
        passphrase = ""
        Task {
            // The daemon's terminal push supplies the reason, unlike the confirmation reply.
            do { _ = try await context.syncCall(.method_memory_sync_pair_confirm, params, fence: fence) }
            catch {
                if current && ceremony.id == id { ceremony.finish("The outcome is unknown. Check the destination before trying again.") }
            }
        }
    }

    private func disconnect() {
        guard context.fence == fence, !busy, !removing else { return }
        removing = true
        Task {
            defer { removing = false }
            do {
                let result = try await context.syncCall(.method_memory_sync_disconnect, [:], fence: fence)
                notice = result["state"]?.string == "disconnected_logout_unconfirmed"
                    ? "Sync stopped. Logout was not confirmed. Revoke the session in the signer."
                    : "Memory sync stopped on this daemon."
                await refresh()
            } catch { notice = "Could not confirm removal. Check the signer and daemon status." }
        }
    }
}
