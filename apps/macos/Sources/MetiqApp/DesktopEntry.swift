import AppKit
import Carbon.HIToolbox
import MetiqKit
import SwiftUI

struct DesktopLink: Equatable {
    let profile: UUID
    let section: DesktopContract.Route
    let session: String?

    init?(_ raw: String) {
        let prefix = "metiq://open?"
        guard raw.utf8.count <= 2048, raw.hasPrefix(prefix),
              raw.utf8.allSatisfy({ (33...126).contains($0) && $0 != 35 }) else { return nil }
        var fields: [String: String] = [:]
        for field in raw.dropFirst(prefix.count).split(separator: "&", omittingEmptySubsequences: false) {
            let pair = field.split(separator: "=", omittingEmptySubsequences: false)
            guard pair.count == 2, let key = String(pair[0]).removingPercentEncoding,
                  ["profile", "section", "session"].contains(key), fields[key] == nil,
                  let value = String(pair[1]).removingPercentEncoding, !value.isEmpty else { return nil }
            fields[key] = value
        }
        guard let id = fields["profile"], id.utf8.count == 36,
              let profile = UUID(uuidString: id), profile.uuidString.lowercased() == id.lowercased(),
              let name = fields["section"], let section = DesktopContract.Route(rawValue: name) else { return nil }
        let session = fields["session"]
        if let session {
            guard section == .route_chat, session.utf8.count <= 512, !session.lowercased().hasPrefix("nsec1"),
                  !session.lowercased().hasPrefix("ncryptsec1"),
                  session.range(of: #"\A(?:[A-Za-z0-9_-]+|agent:[A-Za-z0-9_-][A-Za-z0-9_.-]*(?::[A-Za-z0-9_-][A-Za-z0-9_.-]*)+)\z"#, options: .regularExpression) != nil else { return nil }
        }
        self.profile = profile
        self.section = section
        self.session = session
    }

    var feature: DesktopContract.Feature {
        switch section {
        case .route_overview: .feature_daemon_health
        case .route_chat: .feature_history
        case .route_tasks: .feature_task_read
        case .route_routines: .feature_routine_read
        case .route_library: .feature_artifact_library
        case .route_capabilities: .feature_plugins_read
        case .route_connections: .feature_channels_read
        case .route_settings: .feature_typed_settings_read
        case .route_diagnostics: .feature_capability_report
        case .route_workspace: .feature_worktree_list
        }
    }

    enum Resolution: Equatable { case waiting, unavailable, navigate(WorkspaceDestination) }

    func resolve(loaded: Bool, known: Bool, authenticating: Bool, allowed: Bool,
                 sessionsReady: Bool, sessionsAllowed: Bool, hasSession: Bool) -> Resolution {
        if !loaded { return .waiting }
        if !known { return .unavailable }
        if authenticating { return .waiting }
        if !allowed { return .unavailable }
        guard let session else { return .navigate(.init(section)) }
        if !sessionsAllowed { return .unavailable }
        if !sessionsReady { return .waiting }
        return hasSession ? .navigate(.init(session: session)) : .unavailable
    }
}

@MainActor final class DesktopHotkey {
    private var handler: EventHandlerRef?
    private var registration: EventHotKeyRef?
    private let action: (Bool) -> Void
    private let talk: Bool
    private var held = false
    private var active = false
    private var id: UInt32 { talk ? 2 : 1 }
    static let keys = [kVK_ANSI_1, kVK_ANSI_2, kVK_ANSI_3, kVK_ANSI_4, kVK_ANSI_5,
                       kVK_ANSI_6, kVK_ANSI_7, kVK_ANSI_8, kVK_ANSI_9]

    init(action: @escaping () -> Void) {
        self.action = { if $0 { action() } }
        self.talk = false
    }

    init(talkAction: @escaping (Bool) -> Void) {
        self.action = talkAction
        self.talk = true
    }

    func dispatch(pressed: Bool) {
        guard active else { return }
        if !talk { if pressed { action(true) }; return }
        guard held != pressed else { return }
        held = pressed
        action(pressed)
    }

    static func registrationMessage(success: Bool) -> String {
        success ? "Global shortcut is active." :
            "Global shortcut is unavailable or already in use. Use Quick Entry from the menu or press ⌘⇧J in Metiq."
    }

    func configure(_ digit: Int, register: ((Int) -> Bool)? = nil) -> String? {
        stop()
        guard (1...9).contains(digit) else { return nil }
        active = register?(digit) ?? registerNative(digit)
        if talk {
            return active ? "Hold the shortcut to speak in an open Talk session." :
                "The global Talk shortcut is unavailable or in use. Hold F8 in Talk instead."
        }
        return Self.registrationMessage(success: active)
    }

    private func registerNative(_ digit: Int) -> Bool {
        var events = [EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyPressed))]
        if talk { events.append(EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyReleased))) }
        let count = UInt32(events.count)
        let target = GetApplicationEventTarget()
        let installed = InstallEventHandler(target, { _, event, data in
            guard let event, let data else { return OSStatus(eventNotHandledErr) }
            var id = EventHotKeyID()
            guard GetEventParameter(event, EventParamName(kEventParamDirectObject), EventParamType(typeEventHotKeyID),
                                    nil, MemoryLayout<EventHotKeyID>.size, nil, &id) == noErr,
                  id.signature == 0x4d544951 else { return OSStatus(eventNotHandledErr) }
            return MainActor.assumeIsolated {
                let shortcut = Unmanaged<DesktopHotkey>.fromOpaque(data).takeUnretainedValue()
                guard shortcut.id == id.id else { return OSStatus(eventNotHandledErr) }
                shortcut.dispatch(pressed: GetEventKind(event) == UInt32(kEventHotKeyPressed))
                return noErr
            }
        }, count, &events, Unmanaged.passUnretained(self).toOpaque(), &handler)
        if installed == noErr,
           RegisterEventHotKey(UInt32(Self.keys[digit - 1]), UInt32(talk ? cmdKey | optionKey : cmdKey | optionKey | shiftKey),
                               EventHotKeyID(signature: 0x4d544951, id: id), target, 0, &registration) == noErr {
            return true
        }
        stop()
        return false
    }

    func stop() {
        if held { dispatch(pressed: false) }
        active = false
        if let registration { UnregisterEventHotKey(registration); self.registration = nil }
        if let handler { RemoveEventHandler(handler); self.handler = nil }
    }
}

struct PaletteRow: Identifiable {
    let id = UUID()
    let label: String
    let profile: UUID?
    let destination: WorkspaceDestination

    @MainActor func select(in workspace: WorkspaceState, context: (UUID) -> DaemonContext?) {
        if let profile {
            guard let target = context(profile) else { return }
            if case .session(let key) = destination.resource {
                guard target.fence != nil, target.availability(.feature_history) == .available,
                      target.availability(.feature_sessions) == .available,
                      target.sessionsReconciled, target.sessions.contains(where: { $0.id == key }) else { return }
            }
            workspace.bind(target)
        }
        workspace.navigate(destination)
    }
}

struct DesktopPalette: View {
    let rows: [PaletteRow]
    let select: (PaletteRow) -> Void
    @Environment(\.dismiss) private var dismiss
    @FocusState private var focused: Bool
    @State private var query = ""

    var body: some View {
        VStack(alignment: .leading) {
            TextField("Search daemons, agents, sessions and routes", text: $query).focused($focused)
            List(rows.filter { query.isEmpty || $0.label.localizedCaseInsensitiveContains(query) }) { row in
                Button(row.label) { dismiss(); select(row) }
            }
            Button("Cancel", role: .cancel) { dismiss() }.keyboardShortcut(.cancelAction)
        }.padding().frame(minWidth: 450, minHeight: 345).onAppear { focused = true }
    }
}

struct QuickEntryDraft: View {
    let context: DaemonContext
    @State private var agents: [String] = []
    @State private var agent: String?
    @State private var draft = ""
    @Environment(\.dismiss) private var dismiss
    var body: some View {
        VStack(alignment: .leading) {
            Text("Quick Entry").font(.headline)
            LabeledContent("Daemon", value: context.profile.id.uuidString)
            Picker("Agent", selection: $agent) {
                Text("Choose an Agent").tag(String?.none)
                ForEach(agents, id: \.self) { Text($0).tag(Optional($0)) }
            }.onChange(of: agent) { draft = "" }
            TextEditor(text: $draft).accessibilityLabel("Unsent Draft").disabled(agent == nil || context.fence == nil)
            TalkControls(talk: context.talk, available: context.availability(.feature_talk_relay) == .available)
            Text("Local draft only. Closing this window discards it.").foregroundStyle(.secondary)
            Button("Close", role: .cancel) { dismiss() }.keyboardShortcut(.cancelAction)
        }.padding().frame(minWidth: 420, minHeight: 300)
            .task(id: context.fence) {
                agents = []; agent = nil; draft = ""
                if context.availability(.feature_agents_read) == .available { agents = await context.workspaceAgents() }
            }
    }
}
