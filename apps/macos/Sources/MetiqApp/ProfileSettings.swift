import SwiftUI
import MetiqKit

struct ProfileSettings: View {
    let store: AppStore
    @State private var add = false
    var body: some View {
        Form {
            Section("Daemon Profiles") {
                ForEach(store.profiles, id: \.id) { profile in
                    LabeledContent(profile.transport.rawValue.capitalized) {
                        Button(profile.endpoint) { store.activate(profile.id) }
                            .disabled(store.profileID == profile.id || store.phase == .pairing || store.quitting)
                    }
                }
                Button("Add Daemon…", systemImage: "plus") { add = true }
                Text("Profiles are bound to their endpoint and credentials. To replace a daemon, pair a new profile.")
                    .foregroundStyle(.secondary)
            }
            if let profile = store.profiles.first(where: { $0.id == store.profileID }) {
                IdentitySettings(app: store, profile: profile).id(profile.id)
            }
            Section("Background") {
                Text("Closing windows keeps the connection active. Quit Metiq from the menu bar to disconnect.")
                Text("Capture and service installation are not enabled in this build.")
            }
        }.formStyle(.grouped)
            .sheet(isPresented: $add) { PairingForm(store: store) }
    }
}

struct PairingForm: View {
    let store: AppStore
    let existing: NativeProfile?

    init(store: AppStore, existing: NativeProfile? = nil) {
        self.store = store; self.existing = existing
        _endpoint = State(initialValue: existing?.endpoint ?? "ws://127.0.0.1:8080/ws")
    }
    @Environment(\.dismiss) private var dismiss
    @State private var endpoint = "ws://127.0.0.1:8080/ws"
    @State private var path = ""
    @State private var code = ""
    @State private var confirmation = false
    var body: some View {
        Form {
            Section("Local Daemon") {
                TextField("WebSocket URL", text: $endpoint).disabled(existing != nil)
                TextField("Daemon bootstrap file (absolute path)", text: $path)
                SecureField("Setup code (optional)", text: $code)
                Text("Use only the bootstrap file for this daemon, or get a single-use setup code from an authorized operator. A loopback address alone does not prove trust.")
                    .foregroundStyle(.secondary)
            }
            if let notice = store.notice { Text(notice) }
            if let id = store.pendingDevice {
                Text("Ask an authorized operator to run the following command if this device is pending:")
                Text("metiq devices approve \(id)").font(.system(.body, design: .monospaced)).textSelection(.enabled)
                Text("This app cannot receive private pairing events before admission. Request a setup code to finish pairing without the bootstrap file.")
                    .foregroundStyle(.secondary)
            }
            HStack {
                Spacer()
                Button(store.phase == .pairing ? "Close" : "Done") { dismiss() }.keyboardShortcut(.cancelAction)
                Button("Review Trust…") { confirmation = true }.disabled(store.phase == .pairing || store.quitting)
            }
        }.formStyle(.grouped).frame(width: 540)
            .confirmationDialog("Trust This Daemon?", isPresented: $confirmation, titleVisibility: .visible) {
                Button("Trust and Pair") {
                    store.pair(endpoint: wireTrim(endpoint), path: path, code: wireTrim(code), rePair: existing)
                    code = ""
                }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("Pair with \(endpoint). Metiq requests permission to read and write sessions and to resolve approvals. The device key and issued token are stored in Keychain.")
            }
            .onChange(of: store.profileID) { _, id in if existing == nil, id != nil { dismiss() } }
            .onChange(of: store.phase) { _, phase in if existing != nil, phase == .connected { dismiss() } }
    }
}

struct Diagnostics: View {
    let store: AppStore
    var body: some View {
        Form {
            LabeledContent("Connection", value: store.phase.rawValue)
            if let profile = store.profiles.first(where: { $0.id == store.profileID }) {
                LabeledContent("Daemon", value: profile.endpoint)
                Button("Reconnect") { store.activate(profile.id) }
                    .disabled(store.phase == .loading || store.phase == .pairing || store.quitting)
            }
            if let grant = store.grant {
                LabeledContent("Gateway Protocol", value: "4")
                LabeledContent("Daemon Version", value: grant.serverVersion ?? "Not reported")
                LabeledContent("Role", value: grant.role.rawValue)
                LabeledContent("Granted Scopes", value: grant.scopes.joined(separator: ", "))
            }
            if let notice = store.notice { Text(notice) }
            ForEach([AppStore.Read.sessions, .history, .approvals, .questions], id: \.self) { read in
                if let error = store.readErrors[read] { LabeledContent(String(describing: read).capitalized, value: error) }
            }
        }.formStyle(.grouped)
    }
}
