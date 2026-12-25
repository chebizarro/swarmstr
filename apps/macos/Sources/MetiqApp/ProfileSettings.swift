import SwiftUI
import MetiqKit

struct ProfileSettings: View {
    let store: AppStore
    let integration: OSIntegration
    @State private var add = false
    @State private var serviceAction: ServiceController.Operation = .status
    private let service = ServiceController.local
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
                Section("Offline Storage") {
                    Toggle("Allow Offline Storage", isOn: Binding(
                        get: { store.offlineChoices[profile.id] ?? false },
                        set: { store.setOfflineStorage($0, profile: profile) }))
                        .disabled(store.pairing || store.quitting)
                    Text(DesktopStorageLifecycle.notice).foregroundStyle(.secondary)
                }
                IdentitySettings(app: store, profile: profile).id(profile.id)
            }
            Section("Local Metiq Service") {
                LabeledContent("Supervisor Status", value: service.busy ? "Service action in progress…" :
                    service.lastResult?.message ?? "Not checked")
                Text("Manages the service for this OS account, not the selected connection. Uninstall keeps local data.")
                    .foregroundStyle(.secondary)
                Picker("Service Action", selection: $serviceAction) {
                    ForEach(ServiceController.Operation.allCases, id: \.self) { Text($0.title).tag($0) }
                }.disabled(service.busy || store.quitting)
                Button("Run Service Action") {
                    let operation = serviceAction
                    serviceAction = .status
                    Task { await service.call(operation) }
                }.disabled(service.busy || store.quitting || (serviceAction != .status && service.lastResult?.state == nil))
            }
            Section("Quick Entry") {
                // Explicit setters avoid Swift 6.2 IRGen crashes on bound actor-isolated methods.
                Picker("Global Shortcut", selection: Binding(
                    get: { integration.hotkeyDigit },
                    set: { integration.configureHotkey($0) })) {
                    Text("Off").tag(0)
                    ForEach(1...9, id: \.self) { Text("⌘⌥⇧\($0)").tag($0) }
                }
                Text(integration.hotkeyStatus ?? "Use ⌘⇧J or the Quick Entry menu command in Metiq.")
                    .foregroundStyle(.secondary)
            }
            Section("Talk") {
                Toggle("Listen for Hey Metiq", isOn: Binding(
                    get: { integration.wakeOptIn },
                    set: { integration.configureWake($0) }))
                Text("Wake word detection uses the microphone on this Mac without sending audio. It pauses when the screen is locked and opens Talk for the selected daemon after detection.")
                    .foregroundStyle(.secondary)
                if let message = integration.wakePermissionMessage ?? integration.wake.message {
                    Text(message)
                    Link("Microphone Settings", destination: URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone")!)
                }
                Picker("Global Push-to-Talk", selection: Binding(
                    get: { integration.talkHotkeyDigit },
                    set: { integration.configureTalkHotkey($0) })) {
                    Text("Off").tag(0)
                    ForEach(1...9, id: \.self) { Text("⌘⌥\($0)").tag($0) }
                }
                Text(integration.talkHotkeyStatus ?? "Hold F8 in an open Talk session.")
                    .foregroundStyle(.secondary)
            }
            Section("Background") {
                Text("Closing windows keeps the connection active. Quit Metiq from the menu bar to disconnect.")
                OSIntegrationSettings(integration: integration)
            }
        }.formStyle(.grouped)
            .sheet(isPresented: $add) { OnboardingSheet(app: store) }
    }
}

struct PairingForm: View {
    let store: AppStore
    let existing: NativeProfile?

    init(store: AppStore, existing: NativeProfile? = nil, initialEndpoint: String? = nil) {
        self.store = store; self.existing = existing
        _endpoint = State(initialValue: existing?.endpoint ?? initialEndpoint.flatMap { $0.isEmpty ? nil : $0 } ?? Self.localEndpoint)
        _transport = State(initialValue: existing?.transport ?? .local)
        _offlineStorage = State(initialValue: existing.flatMap { store.offlineChoices[$0.id] } ?? false)
    }
    @Environment(\.dismiss) private var dismiss
    private static let localEndpoint = "ws://127.0.0.1:8080/ws"
    @State private var endpoint: String
    @State private var transport: NativeProfile.Transport
    @State private var path = ""
    @State private var code = ""
    @State private var confirmation = false
    @State private var offlineStorage: Bool
    @State private var administrator = false
    var body: some View {
        Form {
            Section("Daemon Connection") {
                if existing == nil {
                    Picker("Connection", selection: $transport) {
                        Text("Local (loopback)").tag(NativeProfile.Transport.local)
                        Text("Remote (WSS)").tag(NativeProfile.Transport.wss)
                    }
                    .onChange(of: transport) {
                        endpoint = transport == .local ? Self.localEndpoint : ""
                        path = ""
                        code = ""
                    }
                }
                if existing == nil || transport == .fips {
                    Text(FIPSProfileError.unavailableMessage).foregroundStyle(.secondary)
                }
                TextField("WebSocket URL", text: $endpoint).disabled(existing != nil)
                if transport == .local {
                    TextField("Daemon bootstrap file (absolute path)", text: $path)
                    SecureField("Setup code (optional)", text: $code)
                    Text("Use only the bootstrap file for this daemon, or get a single-use setup code from an authorized operator. A loopback address alone does not prove trust.")
                        .foregroundStyle(.secondary)
                } else if transport == .wss {
                    SecureField("Setup code", text: $code)
                    Text("Use a wss:// URL and a single-use setup code from an authorized operator. The certificate must be trusted by macOS.")
                        .foregroundStyle(.secondary)
                }
            }
            Toggle("Allow Offline Storage", isOn: $offlineStorage)
            Text(DesktopStorageLifecycle.notice).foregroundStyle(.secondary)
            Toggle("Request administrator access", isOn: $administrator)
            if let notice = store.pairingNotice { Text(notice) }
            if transport == .local, let id = store.pendingDevice {
                Text("Ask an authorized operator to run the following command if this device is pending:")
                Text("metiq devices approve \(id)").font(.system(.body, design: .monospaced)).textSelection(.enabled)
                Text("This app cannot receive private pairing events before admission. Request a setup code to finish pairing without the bootstrap file.")
                    .foregroundStyle(.secondary)
            }
            HStack {
                Spacer()
                Button(store.phase == .pairing ? "Close" : "Done") { dismiss() }.keyboardShortcut(.cancelAction)
                Button("Review Trust…") { confirmation = true }
                    .disabled(store.phase == .pairing || store.quitting || transport == .fips || (transport == .wss && wireTrim(code).isEmpty))
            }
        }.formStyle(.grouped).frame(width: 540)
            .confirmationDialog("Trust This Daemon?", isPresented: $confirmation, titleVisibility: .visible) {
                Button("Trust and Pair") {
                    store.pair(endpoint: wireTrim(endpoint), transport: transport, path: path, code: wireTrim(code), rePair: existing, offlineStorage: offlineStorage, administrator: administrator)
                    code = ""
                }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("Pair with \(endpoint). Metiq requests permission to read and write sessions and to resolve approvals. The device key and issued token are stored in Keychain." + (administrator ? " Administrator access permits unconfined shells on the daemon host." : ""))
            }
            .onChange(of: store.profiles.count) { if existing == nil { dismiss() } }
            .onChange(of: store.phase) { _, phase in if existing != nil, phase == .connected { dismiss() } }
    }
}

struct Diagnostics: View {
    let context: DaemonContext
    let reconnect: () -> Void

    var body: some View {
        Form {
            LabeledContent("Connection", value: context.phase.rawValue)
            LabeledContent("Daemon", value: context.profile.endpoint)
            Button("Reconnect", action: reconnect)
                .disabled([.loading, .connected, .reconnecting, .quitting].contains(context.phase))
            if let grant = context.grant {
                LabeledContent("Gateway Protocol", value: String(DesktopContract.protocolVersion))
                LabeledContent("Daemon Version", value: grant.serverVersion ?? "Not reported")
                LabeledContent("Role", value: grant.role.rawValue)
                LabeledContent("Granted Scopes", value: grant.scopes.joined(separator: ", "))
            }
            ForEach([DaemonContext.Read.sessions, .approvals, .questions], id: \.self) { read in
                if let error = context.readErrors[read] { LabeledContent(String(describing: read).capitalized, value: error) }
            }
            DoctorChecks(context: context).id(context.fence)
            SectionFeatures(route: .route_diagnostics, context: context)
        }.formStyle(.grouped)
    }
}
