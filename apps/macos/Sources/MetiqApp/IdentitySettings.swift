import AppKit
import CoreImage.CIFilterBuiltins
import SwiftUI
import MetiqIdentity
import MetiqKit

struct IdentitySettings: View {
    let app: AppStore
    let profile: NativeProfile
    @State private var bunker = ""
    @State private var relay = ""
    @State private var confirmation: Action?
    @State private var rePair = false
    @State private var validation: String?

    private enum Action {
        case bunker(BunkerLink), qr(URL), verify, disconnect, rotateSigner, rotateDevice, deleteDevice
        var title: String {
            switch self {
            case .bunker, .qr: "Trust This Signer Connection?"
            case .verify: "Ask the Signer to Sign a Test Note?"
            case .disconnect: "Disconnect Remote Signer?"
            case .rotateSigner: "Rotate Signer Connection Key?"
            case .rotateDevice: "Rotate Gateway Device Key?"
            case .deleteDevice: "Delete Gateway Device Key?"
            }
        }
        var detail: String {
            switch self {
            case .bunker(let link): "Use the signer key \(link.signer) over \(link.relays.map(\.absoluteString).joined(separator: ", ")). Only continue if this link came from your signer. The signer keeps the Nostr private key."
            case .qr(let url): "Use \(url.absoluteString). Scan the one-time QR code only with your trusted signer app. It contains a pairing secret."
            case .verify: "The signer will receive a kind 1 test note. Metiq verifies the signature but does not publish the note."
            case .disconnect, .rotateSigner: "This deletes the Metiq connection key on this Mac, not the signer’s Nostr key. Revoke the old connection in your signer app. Pair again to generate a fresh Metiq key."
            case .rotateDevice, .deleteDevice: "This disconnects the operator profile and removes its device token. Revoke the old device on the daemon. Reconnecting requires explicit D8 trust and a fresh setup code or the configured 0600 file over literal loopback. The Nostr signer is unaffected."
            }
        }
        var destructive: Bool {
            switch self { case .disconnect, .rotateSigner, .rotateDevice, .deleteDevice: true; default: false }
        }
        var label: String {
            switch self {
            case .bunker, .qr: "Trust and Pair"
            case .verify: "Request Signature"
            case .disconnect: "Disconnect Signer"
            case .rotateSigner: "Rotate Signer Key"
            case .rotateDevice: "Rotate Device Key"
            case .deleteDevice: "Delete Device Key"
            }
        }
    }

    var body: some View {
        let store = app.identity
        Section("Nostr Operator Identity") {
            LabeledContent("Operator npub") { Text(store.publicIdentity ?? "Not connected").textSelection(.enabled) }
            if let signer = store.signerKey { LabeledContent("Remote Signer Key") { Text(signer).textSelection(.enabled) } }
            LabeledContent("Requested Permissions", value: NIP46Client.permissions.joined(separator: ", "))
            LabeledContent("Confirmed by Successful Operations", value: store.confirmed.isEmpty ? "None this connection" : store.confirmed.sorted().joined(separator: ", "))
            Text("The signer does not report all grants. Review or revoke permissions in the signer app.").foregroundStyle(.secondary)
            if store.saved {
                HStack {
                    if store.confirmed.isEmpty { Button("Reconnect Signer") { store.resume() } }
                    else { Button("Verify Signing…") { review(.verify) } }
                    Button("Disconnect…") { review(.disconnect) }
                    Button("Rotate Signer Key…") { review(.rotateSigner) }
                }.disabled(store.busy || app.quitting)
            } else {
                SecureField("bunker:// URI", text: $bunker)
                Button("Review Bunker…") {
                    do { review(.bunker(try BunkerLink(bunker))); bunker = "" }
                    catch { validation = "Enter the bunker:// link supplied by your signer." }
                }.disabled(bunker.isEmpty || store.busy || app.quitting)
                TextField("Relay URL for QR pairing", text: $relay)
                Button("Review QR Pairing…") {
                    do { review(.qr(try signerRelayURL(wireTrim(relay)))) }
                    catch { validation = "Enter a secure WebSocket relay URL (wss://)." }
                }.disabled(relay.isEmpty || store.busy || app.quitting)
            }
            if let qr = store.invite {
                QRInvitation(url: qr)
            }
            if let url = store.challenge {
                LabeledContent("Signer Authorization") {
                    Link("Open \(url.host ?? "signer")…", destination: url)
                }
                Text("Continue only if you recognize the site. Closing the page does not approve the request.")
                    .foregroundStyle(.secondary)
            }
            if store.busy { Button("Cancel Signer Operation") { store.cancel() } }
            if let status = validation ?? store.notice { Text(status).foregroundStyle(.secondary) }
        }
        Section("Gateway Device Identity") {
            LabeledContent("SHA-256 Fingerprint") {
                Text(store.deviceNotice == nil ? (store.fingerprint ?? "No device key") : "Unavailable")
                    .font(.system(.body, design: .monospaced)).textSelection(.enabled)
            }
            if let notice = store.deviceNotice { Text(notice).foregroundStyle(.secondary) }
            HStack {
                Button("Rotate Device Key…") { review(.rotateDevice) }.disabled(store.fingerprint == nil)
                Button("Delete Device Key…") { review(.deleteDevice) }.disabled(store.fingerprint == nil)
                Button("Pair Device Again…") { rePair = true }.disabled(app.phase == .connected || (profile.transport != .local && profile.transport != .wss))
            }.disabled(app.phase == .pairing || app.quitting || store.deviceNotice != nil)
            if app.phase != .connected, let notice = app.notice { Text(notice).foregroundStyle(.secondary) }
            Text("The gateway device key is separate from your Nostr signer. A loopback address alone does not authorize pairing.")
                .foregroundStyle(.secondary)
        }
        .confirmationDialog(confirmation?.title ?? "Review Identity Change", isPresented: Binding(
            get: { confirmation != nil }, set: { if !$0 { confirmation = nil } }
        ), titleVisibility: .visible, presenting: confirmation) { action in
            Button(action.label, role: action.destructive ? .destructive : nil) { confirm(action) }
            Button("Cancel", role: .cancel) {}
        } message: { Text($0.detail) }
        .sheet(isPresented: $rePair) { PairingForm(store: app, existing: profile) }
    }

    private func review(_ action: Action) { validation = nil; confirmation = action }
    private func confirm(_ action: Action) {
        guard !app.quitting, app.profileID == profile.id else { return }
        let store = app.identity
        switch action {
        case .bunker(let link): store.connect(link)
        case .qr(let endpoint): store.createQR(endpoint)
        case .verify: store.verifySigning()
        case .disconnect: store.forget(rotating: false)
        case .rotateSigner: store.forget(rotating: true)
        case .rotateDevice: app.manageDevice(replace: true)
        case .deleteDevice: app.manageDevice(replace: false)
        }
    }
}

private struct QRInvitation: View {
    let url: URL
    var body: some View {
        VStack(alignment: .leading) {
            if let image = qrImage {
                Image(nsImage: image).interpolation(.none).resizable().frame(width: 220, height: 220)
                    .padding(16).background(.white).accessibilityLabel("One-time signer pairing QR code")
            }
            Text("Waiting for the signer to confirm this invitation.")
            Text(url.absoluteString).font(.caption).textSelection(.enabled)
                .accessibilityLabel("One-time signer pairing link: \(url.absoluteString)")
        }
    }
    private var qrImage: NSImage? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(url.absoluteString.utf8)
        guard let output = filter.outputImage, let cg = CIContext().createCGImage(output, from: output.extent) else { return nil }
        return NSImage(cgImage: cg, size: NSSize(width: cg.width, height: cg.height))
    }
}
