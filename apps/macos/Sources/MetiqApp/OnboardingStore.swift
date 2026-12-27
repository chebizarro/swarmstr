import CryptoKit
import Foundation
import MetiqKit
import SwiftUI

@MainActor @Observable final class OnboardingStore {
    struct Receipt: Decodable {
        let phase: String
        let endpoint, binding, recoveryKey, deviceToken, code: String?
    }
    private enum Failure: Error { case helper, transport, credential, service }
    var phase = "welcome"
    var error: String?
    var recoveryKey: String?
    var endpoint = ""
    var busy = false
    var autostart = false
    private let app: AppStore
    private let metadata: URL
    private var helper: Process?
    private var input: FileHandle?
    private var output: FileHandle?
    private var work: Task<Void, Never>?
    private var binding: UUID?

    static func discoverHelper(resolve: () async -> URL?, install: (() async -> Bool)?,
                               installing: () -> Void) async throws -> URL {
        var cli = await resolve()
        try Task.checkCancellation()
        if cli == nil, let install {
            installing()
            // Allow the staging transaction to settle before proceeding.
            _ = await install()
            try Task.checkCancellation()
            cli = await resolve()
        }
        try Task.checkCancellation()
        guard let cli else { throw Failure.helper }
        return cli
    }

    init(app: AppStore, metadata: URL) {
        self.app = app; self.metadata = metadata
    }

    func cancel() {
        work?.cancel()
        try? input?.close()
        input = nil
        output = nil
        recoveryKey = nil
    }

    private func launch(_ cli: URL) throws {
        let dir = cli.deletingLastPathComponent()
        let ins = Pipe(), outs = Pipe(), proc = Process()
        proc.executableURL = cli
        proc.currentDirectoryURL = dir
        proc.environment = ["HOME": NSHomeDirectory(), "PATH": "/usr/bin:/bin"]
        proc.arguments = ["desktop-onboard", metadata.path]
        proc.standardInput = ins
        proc.standardOutput = outs
        proc.standardError = FileHandle.nullDevice
        try proc.run()
        helper = proc
        input = ins.fileHandleForWriting
        output = outs.fileHandleForReading
    }

    private func request(_ action: String, _ fields: [String: JSONValue] = [:]) async throws -> Receipt {
        guard let input, let output else { throw Failure.transport }
        try Task.checkCancellation()
        var request = fields
        request["action"] = .string(action)
        var wire = try JSONEncoder().encode(JSONValue.object(request))
        wire.append(10)
        let data = wire
        let reply = try await Task.detached { () throws -> Receipt in
            try input.write(contentsOf: data)
            var reply = Data()
            while reply.count < 65_536,
                  let byte = try output.read(upToCount: 1)?.first {
                if byte == 10 { return try JSONDecoder().decode(Receipt.self, from: reply) }
                reply.append(byte)
            }
            throw Failure.transport
        }.value
        try Task.checkCancellation()
        return reply
    }

    private func apply(_ reply: Receipt) {
        phase = reply.phase
        endpoint = reply.endpoint ?? endpoint
        binding = reply.binding.flatMap(UUID.init(uuidString:)) ?? binding
        recoveryKey = reply.recoveryKey
        if reply.code != nil {
            error = phase == "pairing" ? "Setup was committed. The gateway is not ready. Resolve the startup issue, then retry pairing." :
                "The step could not be confirmed. Check the inputs or resume setup."
        }
    }

    func run(_ action: String, params: [String: JSONValue] = [:]) {
        guard !busy else { return }
        error = nil
        busy = true
        work = Task {
            defer { busy = false }
            do {
                switch action {
                case "discover":
                    phase = "discovering"
                    cancelPipe()
                    if let previous = helper {
                        await Task.detached { previous.waitUntilExit() }.value
                        helper = nil
                    }
                    try Task.checkCancellation()
                    let install: (() async -> Bool)?
                    if HelperTrust.developmentMode {
                        install = nil
                    } else {
                        install = { await ServiceController.local.prepareBundledHelpers() }
                    }
                    let cli = try await Self.discoverHelper(resolve: { await ServiceController.onboardingHelper() },
                        install: install, installing: { self.phase = "installing" })
                    try launch(cli)
                    apply(try await request(action))
                case "pair": try await pair()
                case "service": try await install()
                default: apply(try await request(action, ["params": .object(params)]))
                }
            } catch is CancellationError {
            } catch {
                if Task.isCancelled { return }
                if phase != "service" { phase = "recoverableFailure" }
                self.error = phase == "service" ? "Setup is committed. The service was not confirmed. Resume Service Setup to check current status and retry." :
                    "Setup could not proceed. Check the installed helpers and local daemon, then resume."
            }
        }
    }

    private func cancelPipe() {
        try? input?.close()
        input = nil; output = nil
    }

    private func pairedProfile() throws -> NativeProfile {
        guard let binding else { throw Failure.credential }
        return try NativeProfile(id: binding, transport: .local, endpoint: endpoint, credentialRef: binding)
    }

    private func pair() async throws {
        let profile = try pairedProfile()
        let vault = app.onboardingVault(profile)
        if try await vault.loadKey() == nil { _ = try await vault.createKey() }
        guard let key = try await vault.loadKey() else { throw Failure.credential }
        var params: [String: JSONValue] = ["seed": .string(key.rawRepresentation.base64EncodedString())]
        if let token = try await vault.loadDeviceToken() {
            params["deviceToken"] = .string(token)
            params["serviceRunning"] = .bool(await ServiceController.local.call(.status).state == .running)
        } else {
            let receipt = try await request("pair", params)
            guard let token = receipt.deviceToken, receipt.code == nil else { apply(receipt); return }
            try await vault.storeDeviceToken(token)
            params["deviceToken"] = .string(token)
        }
        let result = try await request("confirm", params)
        if result.phase == "service" && result.code == nil {
            try await app.saveOnboarded(profile, managed: false)
        }
        apply(result)
    }

    private func install() async throws {
        let profile = try pairedProfile()
        let vault = app.onboardingVault(profile)
        guard let token = try await vault.loadDeviceToken(), let key = try await vault.loadKey() else { throw Failure.credential }
        let released = try await request("release")
        guard released.code == nil else { throw Failure.service }
        let controller = ServiceController.local
        guard var state = await controller.call(.status).state else { throw Failure.service }
        try Task.checkCancellation()
        if state == .notInstalled {
            guard let installed = await controller.call(.install, autostart: autostart).state else { throw Failure.service }
            state = installed
        }
        try Task.checkCancellation()
        if state != .running {
            guard await controller.call(.start).state != nil else { throw Failure.service }
        }
        guard await controller.call(.status).state == .running else { throw Failure.service }
        let result = try await request("authenticate", ["seed": .string(key.rawRepresentation.base64EncodedString()),
                                                        "deviceToken": .string(token), "serviceRunning": .bool(true)])
        guard result.code == nil, result.phase == "ready", await controller.call(.status).state == .running else { throw Failure.service }
        try await app.saveOnboarded(profile, managed: true)
        apply(result)
    }
}

struct OnboardingSheet: View {
    let app: AppStore
    @Environment(\.dismiss) private var dismiss
    @State private var wizard: OnboardingStore?
    @State private var manual = false
    @State private var mode = "generate"
    @State private var identity = ""
    @State private var read = ""
    @State private var write = ""
    @State private var workspace = NSHomeDirectory() + "/.metiq/workspace"
    @State private var provider = "openai"
    @State private var model = ""
    @State private var baseURL = ""
    @State private var secret = ""
    @State private var edit = false

    var body: some View {
        if manual { PairingForm(store: app, initialEndpoint: wizard?.endpoint) }
        else {
            NavigationStack {
                Form {
                    if let wizard {
                        Section(stepTitle(wizard.phase)) {
                            if let recovery = wizard.recoveryKey {
                                Text("Back up this private key now. It will not be shown again.")
                                Text(recovery).textSelection(.enabled)
                            }
                            if wizard.busy { ProgressView("Working…") }
                            else if edit && wizard.phase == "verifying" { configuration(wizard) }
                            else { step(wizard) }
                            if let error = wizard.error { Text(error).foregroundStyle(.secondary) }
                        }
                    }
                }
                .formStyle(.grouped)
                .navigationTitle("Set Up Metiq")
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button(wizard?.phase == "ready" ? "Close" : wizard?.busy == true ? "Cancel" : "Later") {
                            wizard?.cancel()
                            dismiss()
                        }.keyboardShortcut(.cancelAction)
                    }
                }
            }
            .frame(width: 520, height: 440)
            .onAppear { if wizard == nil, let metadata = app.onboardingMetadata { wizard = OnboardingStore(app: app, metadata: metadata) } }
            .onDisappear { wizard?.cancel() }
        }
    }

    private func stepTitle(_ phase: String) -> String {
        switch phase {
        case "discovering": "Checking This Computer"
        case "installing": "Installing Verified Helpers"
        case "identity": "1 of 6 · Identity"
        case "configuration": "2 of 6 · Configuration"
        case "verifying": edit ? "2 of 6 · Configuration" : "3 of 6 · Provider Check"
        case "activating": "4 of 6 · Activation"
        case "pairing": "5 of 6 · Pairing"
        case "service": "6 of 6 · Service"
        case "ready": "Setup Complete"
        default: "Welcome"
        }
    }

    @ViewBuilder private func step(_ wizard: OnboardingStore) -> some View {
        switch wizard.phase {
        case "welcome", "recoverableFailure":
            Button(wizard.phase == "welcome" ? "Set Up This Computer" : "Resume Setup") { wizard.run("discover") }
            Button("Connect to a Daemon") { manual = true }
        case "existing":
            Text("An existing daemon was detected. Its configuration and service have not been changed.")
            Button("Connect to a Daemon") { manual = true }
        case "identity":
            Picker("Identity", selection: $mode) {
                Text("Generate a Key").tag("generate")
                Text("Import a Private Key").tag("import_nsec")
                Text("Use a Remote Signer").tag("nip46")
            }
            if mode != "generate" { SecureField(mode == "nip46" ? "Bunker URL" : "Private Key", text: $identity) }
            Button("Set Up Identity") {
                let params: [String: JSONValue] = mode == "generate" ? ["mode": .string(mode)] :
                    ["mode": .string(mode), (mode == "nip46" ? "signer_url" : "nsec"): .string(identity)]
                wizard.run("identity", params: params)
                identity = ""
            }.disabled(mode != "generate" && identity.isEmpty)
        case "configuration": configuration(wizard)
        case "verifying":
            Text("This check sends a small synthetic completion to the configured provider and may incur charges. It sends no prompts or history from this Mac.")
            Button("Run Live Check") { wizard.run("verify", params: ["consent": .bool(true)]) }
            Button("Edit Configuration") { edit = true }
        case "activating":
            Text("The current configuration passed verification. Activation commits it to the daemon.")
            Button("Activate Daemon") { wizard.run("activate") }
        case "pairing":
            Text("Pair with the local daemon. The device key and token will be stored in Keychain.")
            Button("Trust and Pair") { wizard.run("pair") }.disabled(wizard.endpoint.isEmpty)
        case "service":
            Text("Setup is committed. Register and start the local service for this Mac account.")
            Toggle("Start New Service at Login", isOn: Binding(get: { wizard.autostart }, set: { wizard.autostart = $0 }))
            Button("Resume Service Setup") { wizard.run("service") }
            Button("Use Existing Daemon") { manual = true }
        case "ready": Text("The local Metiq service is running and the paired profile is ready.")
        default: ProgressView()
        }
    }

    @ViewBuilder private func configuration(_ wizard: OnboardingStore) -> some View {
        TextField("Read Relays (comma separated)", text: $read)
        TextField("Write Relays (comma separated)", text: $write)
        TextField("Workspace Folder", text: $workspace)
        TextField("Provider", text: $provider)
        TextField("Model", text: $model)
        SecureField("Provider API Key", text: $secret)
        TextField("Provider Base URL (Optional)", text: $baseURL)
        Button("Prepare Configuration") {
            func relays(_ value: String) -> JSONValue {
                .array(value.split(separator: ",").map { .string(String($0).trimmingCharacters(in: .whitespaces)) })
            }
            var providerConfig: [String: JSONValue] = ["api_key": .string(secret), "model": .string(model)]
            if !baseURL.isEmpty { providerConfig["base_url"] = .string(baseURL) }
            wizard.run("configure", params: [
                "read_relays": relays(read), "write_relays": relays(write), "workspace_dir": .string(workspace),
                "providers": .object([provider: .object(providerConfig)])
            ])
            edit = false
            secret = ""
        }.disabled([read, write, workspace, provider, model, secret].contains(where: \.isEmpty))
    }
}
