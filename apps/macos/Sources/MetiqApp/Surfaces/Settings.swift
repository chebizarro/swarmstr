import SwiftUI
import MetiqKit

enum SettingsRPC {
    static let schema = SurfaceRPC(.feature_typed_settings_read, .method_config_desktopSchema)
    static let read = SurfaceRPC(.feature_typed_settings_read, .method_config_desktopGet)
    static let patch = SurfaceRPC(.feature_typed_settings_edit, .method_config_desktopPatch)
    static let list = SurfaceRPC(.feature_credentials, .method_secrets_store_list)
    static let set = SurfaceRPC(.feature_credentials, .method_secrets_store_set)
    static let delete = SurfaceRPC(.feature_credentials, .method_secrets_store_delete)
    static let associate = SurfaceRPC(.feature_credentials, .method_config_desktopSetCredential)
    static let preflight = SurfaceRPC(.feature_deferred_restart, .method_gateway_restart_preflight)
    static let restart = SurfaceRPC(.feature_deferred_restart, .method_gateway_restart_request)
}

@MainActor enum SettingsRestartBarrier {
    static func preflight<T>(pause: () -> Void, resume: () -> Void,
                             check: @MainActor () async throws -> T) async throws -> T {
        pause()
        do { return try await check() }
        catch { resume(); throw error }
    }
}

struct SettingsField: Decodable, Identifiable {
    let path: String, label: String, group: String, type: String
    let nullable: Bool, sensitive: Bool, restart: Bool, editable: Bool
    let choices: [String]?
    var id: String { path }
    enum CodingKeys: String, CodingKey {
        case path, label, group, type, nullable, sensitive, restart, editable
        case choices = "enum"
    }
}

struct SettingsSnapshot: Decodable {
    let baseHash: String
    let values: [String: JSONValue]

    init(_ payload: JSONValue, fields: [SettingsField]) throws {
        guard let hash = payload["baseHash"]?.string, hash.count == 64,
              let values = payload["values"]?.object else { throw GatewayFailure.protocolViolation }
        baseHash = hash
        self.values = Dictionary(uniqueKeysWithValues: fields.compactMap { field in
            guard let value = values[field.path] else { return nil }
            if field.sensitive { return (field.path, .bool(value["present"]?.bool == true)) }
            return (field.path, value)
        })
    }
}

struct SettingsDraft {
    var base: SettingsSnapshot?
    var changes: [String: JSONValue] = [:]
    var fresh: SettingsSnapshot?
    var stale = false
    var overlap: [String] {
        changes.keys.sorted().filter { fresh?.values[$0] != base?.values[$0] }
    }
    mutating func receive(_ snapshot: SettingsSnapshot) {
        if changes.isEmpty { base = snapshot; fresh = nil; stale = false }
        else { fresh = snapshot; stale = true }
    }
    mutating func review(keepDraft: Set<String>) {
        guard let fresh else { return }
        for path in overlap where !keepDraft.contains(path) { changes[path] = nil }
        base = fresh
        self.fresh = nil
        stale = false
    }
}

private struct SettingsSchema: Decodable {
    let schemaVersion: Int
    let fields: [SettingsField]
}

struct SettingsSurface: View {
    let context: DaemonContext
    let fence: DaemonContext.Fence?
    @State private var cachedSchema: JSONValue?
    @State private var pending: DesktopPendingEdits.Edit?
    private var canEdit: Bool {
        fence == nil ? context.pendingEdits != nil && cachedSchema != nil :
            context.availability(.feature_typed_settings_edit) == .available
    }
    @State private var fields: [SettingsField] = []
    @State private var draft = SettingsDraft()
    @State private var choices: [String: Bool] = [:]
    @State private var inputs: [String: String] = [:]
    @State private var message = ""
    @State private var busy = false
    @State private var observed: Int?
    @State private var secretName = ""
    @State private var secret = ""
    @State private var credentials: [String: [JSONValue]] = [:]
    @State private var otherNames: Set<String> = []
    @State private var credentialsLoaded = false
    @State private var clearing = false
    @State private var restartSummary: String?
    @State private var restartID: UUID?
    @State private var showingRestart = false

    var body: some View {
        Form {
            TenancySection(context: context)
            let read = context.availability(.feature_typed_settings_read)
            if fence == nil {
                Text(canEdit ? "Saved Settings / Offline. Changes are held for review." : "Connect to a daemon to edit settings. No offline editor is available.")
            }
            if fence != nil && read != .available { Text(read == .denied ? "Permission denied." : "Settings unavailable on this daemon.") }
            else {
                Button("Refresh") { run { try await load() } }.disabled(busy)
                if busy { ProgressView() }
                if !message.isEmpty { Text(message) }
                if fields.isEmpty, draft.base != nil { Text("No settings available.") }
                ForEach(groups, id: \.self) { group in
                    Section(group) {
                        ForEach(fields.filter { $0.group == group }) { field in
                            fieldRow(field)
                            if !field.sensitive { PendingEditField(context: context, target: .config, field: field.path, row: pending) }
                        }
                    }
                }
                if canEdit {
                    if fence != nil && (draft.stale || observed != context.configRevision) { merge }
                    Button(context.pendingEdits != nil ? "Save Pending Settings" : "Save Settings") { run { try await save() } }
                        .disabled(busy || draft.changes.isEmpty || draft.stale || (fence != nil && observed != context.configRevision) || invalidInput)
                }
                if context.availability(.feature_credentials) == .available { credentialForm }
                if context.configRestartPending {
                    Button("Restart Daemon…") { run { try await preflight() } }
                        .disabled(busy || context.availability(.feature_deferred_restart) != .available)
                }
            }
        }
        .formStyle(.grouped)
        .task(id: fence == nil && context.pendingEdits != nil) { await perform { try await load() } }
        .task(id: context.pendingEditRevision) {
            pending = try? await context.pendingEdits?.list().first { $0.target == .config && $0.state != .applied }
        }
        .onChange(of: context.configRevision) { _, _ in
            if !busy { run { try await load() } }
        }
        .confirmationDialog("Clear Stored Credential?", isPresented: $clearing) {
            Button("Clear Credential", role: .destructive) { run { try await credential(SettingsRPC.delete, ["name": .string(secretName)]) } }
        } message: { Text("Any provider using this name may stop working.") }
        .confirmationDialog("Restart Daemon?", isPresented: $showingRestart) {
            Button("Restart Daemon", role: .destructive) {
                guard let fence, let id = restartID else { return }
                restartID = nil   // The context now owns the pause until a definitive outcome.
                restartSummary = nil
                Task { @MainActor in
                    busy = true
                    defer { busy = false }
                    do { try await context.restartAfterPreflight(fence: fence, id: id) }
                    catch { message = failure(error) }
                }
            }
            Button("Cancel", role: .cancel) { cancelRestart() }
        } message: { Text(restartSummary ?? "") }
        .onChange(of: showingRestart) { _, showing in if !showing { cancelRestart() } }
        .onDisappear { cancelRestart() }
    }

    private var groups: [String] {
        fields.reduce(into: []) { if !$0.contains($1.group) { $0.append($1.group) } }
    }
    private func value(_ f: SettingsField) -> JSONValue { draft.changes[f.path] ?? draft.base?.values[f.path] ?? .null }
    private func set(_ f: SettingsField, _ v: JSONValue) { draft.changes[f.path] = v == draft.base?.values[f.path] ? nil : v }

    @ViewBuilder private func fieldRow(_ f: SettingsField) -> some View {
        if f.sensitive {
            LabeledContent(f.label, value: value(f).bool == true ? "Configured" : "Not configured")
        } else if !f.editable || !canEdit {
            LabeledContent(f.label, value: Self.display(value(f)))
        } else {
            Group {
                switch f.type {
                case "bool": Toggle(f.label, isOn: Binding(get: { value(f).bool ?? false }, set: { set(f, .bool($0)) }))
                case "enum": Picker(f.label, selection: Binding(get: { value(f).string ?? "" }, set: { set(f, .string($0)) })) {
                    ForEach(f.choices ?? [], id: \.self) { Text($0).tag($0) }
                }
                case "string", "integer", "number", "stringList":
                    TextField(f.type == "stringList" ? "\(f.label) (one item per line)" : f.label,
                              text: Binding(get: { inputs[f.path] ?? Self.display(value(f)) }, set: {
                        inputs[f.path] = $0
                        if let parsed = parse($0, field: f) { set(f, parsed) }
                    }), axis: f.type == "stringList" ? .vertical : .horizontal)
                default: LabeledContent(f.label, value: "Unsupported field type")
                }
                if f.nullable { Button("Unset \(f.label)") { inputs[f.path] = nil; set(f, .null) } }
            }.disabled(busy || draft.stale || observed != context.configRevision)
        }
    }

    private var invalidInput: Bool { fields.contains { f in inputs[f.path].map { parse($0, field: f) == nil } ?? false } }
    private func parse(_ text: String, field: SettingsField) -> JSONValue? {
        switch field.type {
        case "string": .string(text)
        case "integer": Int64(text).map(JSONValue.integer)
        case "number": Decimal(string: text, locale: Locale(identifier: "en_US_POSIX")).map(JSONValue.number)
        case "stringList": .array(text.split(separator: "\n").map { .string(String($0)) })
        default: nil
        }
    }
    private static func display(_ v: JSONValue?) -> String {
        switch v {
        case .string(let s): s
        case .array(let a): a.compactMap(\.string).joined(separator: "\n")
        case .bool(let b): b ? "On" : "Off"
        case .null, nil: ""
        default: v.flatMap { try? JSONEncoder().encode($0) }.map { String(decoding: $0, as: UTF8.self) } ?? ""
        }
    }

    private var merge: some View {
        Section("Review Concurrent Changes") {
            Text("Settings changed on the daemon. Review before saving again.")
            if draft.fresh != nil {
                ForEach(draft.overlap, id: \.self) { path in
                    Picker(fields.first { $0.path == path }?.label ?? path, selection: Binding(
                        get: { choices[path] }, set: { choices[path] = $0 })) {
                        Text("Choose…").tag(nil as Bool?)
                        Text("Keep current: \(Self.display(draft.fresh?.values[path]))").tag(false as Bool?)
                        Text("Use draft: \(Self.display(draft.changes[path]))").tag(true as Bool?)
                    }
                }
                Button("Review and Rebase Draft") {
                    draft.review(keepDraft: Set(choices.filter(\.value).keys)); inputs = [:]; choices = [:]
                }.disabled(busy || observed != context.configRevision || draft.overlap.contains { choices[$0] == nil })
            }
        }
    }

    private var credentialForm: some View {
        Section("Stored Credentials") {
            if !credentials.isEmpty {
                Picker("Stored credential", selection: $secretName) {
                    Text("Select…").tag("")
                    ForEach(credentials.keys.sorted(), id: \.self) { Text($0).tag($0) }
                }
            }
            TextField("Credential name", text: $secretName)
            SecureField("New credential value", text: $secret)
            Button("Set or Replace Credential") {
                let value = secret; secret = ""
                let name = secretName.trimmingCharacters(in: .whitespacesAndNewlines)
                run { try await credential(SettingsRPC.set, ["name": .string(name), "kind": .string("secret"),
                    "value": .string(value), "allowedHosts": .array(credentials[name] ?? [])]) }
            }.disabled(!credentialsLoaded || secretName.isEmpty || secret.isEmpty || otherNames.contains(secretName.trimmingCharacters(in: .whitespacesAndNewlines)))
            Button("Clear Credential…", role: .destructive) { clearing = true }.disabled(credentials[secretName] == nil)
            if fields.contains(where: { $0.path == "providers.openai.api_key" && $0.sensitive }) {
                Button("Associate With OpenAI") { run { try await associate() } }
                    .disabled(credentials[secretName] == nil || !draft.changes.isEmpty || draft.stale || observed != context.configRevision)
            }
        }.disabled(busy)
    }

    private func call(_ rpc: SurfaceRPC, _ params: [String: JSONValue] = [:]) async throws -> JSONValue {
        guard let fence else { throw GatewayFailure.closed }
        return try await context.surfaceCall(rpc, params: params, fence: fence)
    }
    private func load() async throws {
        let revision = context.configRevision
        let rawSchema: JSONValue
        let rawValues: JSONValue
        if fence != nil {
            rawSchema = try await call(SettingsRPC.schema)
            rawValues = try await call(SettingsRPC.read)
        } else {
            guard let schema = try await context.cache?.saved(.configSchema),
                  let values = try await context.cache?.saved(.config), context.fence == nil else { return }
            rawSchema = schema; rawValues = values
        }
        let schema = try rawSchema.decode(SettingsSchema.self)
        guard schema.schemaVersion == 1, Set(schema.fields.map(\.path)).count == schema.fields.count else {
            throw GatewayFailure.protocolViolation
        }
        let snapshot = try SettingsSnapshot(rawValues, fields: schema.fields)
        guard !Task.isCancelled, context.fence == fence else { return }
        if fence != nil {
            // Persist only published non-sensitive fields, not even secret presence or defaults.
            let safe = schema.fields.filter { !$0.sensitive }
            let paths = Set(safe.map(\.path))
            let safeSchema = JSONValue.object(["schemaVersion": .integer(1), "fields": .array((rawSchema["fields"]?.array ?? []).filter { paths.contains($0["path"]?.string ?? "") })])
            do {
                try await context.cache?.save(.configSchema, projection: safeSchema)
                try await context.cache?.save(.config, projection: .object(["baseHash": .string(snapshot.baseHash), "values": .object(snapshot.values.filter { paths.contains($0.key) })]))
            } catch { message = "Could not save the offline settings snapshot." }
            cachedSchema = safeSchema
        } else { cachedSchema = rawSchema }
        let safeFields = Set(schema.fields.filter { $0.editable && !$0.sensitive }.map(\.path))
        let dropped = !Set(draft.changes.keys).isSubset(of: safeFields)
        if dropped {
            draft.changes = draft.changes.filter { safeFields.contains($0.key) }
            inputs = inputs.filter { safeFields.contains($0.key) }
            message = "Some fields are no longer editable. Those changes were removed."
        }
        if draft.changes.isEmpty { inputs = [:] }
        fields = schema.fields; choices = [:]; observed = revision
        draft.receive(snapshot)
        if context.availability(.feature_credentials) == .available {
            do { try await listCredentials() }
            catch { credentials = [:]; credentialsLoaded = false; message = "Could not list stored credentials." }
        }
    }
    private func listCredentials() async throws {
        let reply = try await call(SettingsRPC.list)
        guard let entries = reply["entries"]?.array else { throw GatewayFailure.protocolViolation }
        credentials = [:]; otherNames = []
        for entry in entries {
            guard let name = entry["name"]?.string else { continue }
            if entry["kind"]?.string == "secret" { credentials[name] = entry["allowedHosts"]?.array ?? [] }
            else { otherNames.insert(name) }
        }
        credentialsLoaded = true
    }
    private func credential(_ rpc: SurfaceRPC, _ params: [String: JSONValue]) async throws {
        let reply = try await call(rpc, params)
        guard reply["ok"]?.bool == true else { throw GatewayFailure.protocolViolation }
        try await listCredentials()
        message = rpc.method == SettingsRPC.set.method ? "Stored. Associate with the provider separately if needed." : "Credential cleared."
    }
    private func associate() async throws {
        guard let hash = draft.base?.baseHash else { return }
        do {
            try accept(await call(SettingsRPC.associate, ["baseHash": .string(hash), "kind": .string("provider"),
                "target": .string("openai"), "secretName": .string(secretName), "restart": .string("defer")]))
        } catch {
            try? await load()
            message = "Association not confirmed. The stored credential can be cleared separately. " + self.failure(error)
            return
        }
        try await load()
        message = "Credential associated."
    }
    private func accept(_ result: JSONValue) throws {
        guard result["ok"]?.bool == true, let restart = result["restart_pending"]?.bool else { throw GatewayFailure.protocolViolation }
        if restart { context.configRestartPending = true }
    }
    private func save() async throws {
        guard let base = draft.base, !draft.stale, (fence == nil || observed == context.configRevision), !invalidInput else { return }
        let hash = base.baseHash
        if let edits = context.pendingEdits, let cachedSchema {
            _ = try await edits.save(target: .config, base: .string(hash), originals: base.values, changes: draft.changes, schema: cachedSchema, now: nowMS())
            context.pendingEditRevision += 1
            draft.changes = [:]; inputs = [:]; message = "Settings saved for review. Nothing was submitted."
            return
        }
        guard fence != nil, context.cache?.enabled != true else { throw GatewayFailure.closed }
        let changes = draft.changes.sorted { $0.key < $1.key }.map { JSONValue.object(["path": .string($0.key), "value": $0.value]) }
        do { try accept(await call(SettingsRPC.patch, ["baseHash": .string(hash), "changes": .array(changes), "restart": .string("defer")])) }
        catch {
            draft.stale = true
            try? await load()
            message = (error as? GatewayRejection)?.details?["resource"]?.string == "config" ?
                "Settings changed on the daemon. Review the draft." : "Save not confirmed. " + failure(error)
            return
        }
        draft = SettingsDraft(); inputs = [:]
        try await load()
        message = "Settings saved."
    }
    private func preflight() async throws {
        guard let fence, restartID == nil else { return }
        let id = UUID()
        restartID = id
        do {
            let summary = try await context.restartPreflight(fence: fence, id: id)
            guard restartID == id else { return }
            restartSummary = summary
            showingRestart = true
        } catch {
            cancelRestart()
            throw error
        }
    }
    private func cancelRestart() {
        if let fence, let id = restartID { context.cancelRestart(fence: fence, id: id) }
        restartID = nil
        restartSummary = nil
        showingRestart = false
    }
    private func failure(_ error: Error) -> String {
        // Never include server-provided text from a secret write.
        (error as? GatewayFailure) == .permissionDenied ? "The daemon denied access." : "The daemon operation failed or could not be confirmed."
    }
    private func run(_ operation: @escaping @MainActor () async throws -> Void) {
        Task { await perform(operation) }
    }
    private func perform(_ operation: @MainActor () async throws -> Void) async {
        guard !busy, context.fence == fence, (fence == nil || context.availability(.feature_typed_settings_read) == .available) else { return }
        busy = true
        defer { busy = false }
        do {
            try await operation()
            while !Task.isCancelled, let fence, fence == context.fence, let observed, observed != context.configRevision { try await load() }
        } catch {
            if !Task.isCancelled { message = failure(error) }
        }
    }
}
