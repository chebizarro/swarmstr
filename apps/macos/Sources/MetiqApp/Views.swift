import SwiftUI
import MetiqKit

struct MainWindow: View {
    let store: AppStore
    var integration: OSIntegration? = nil
    @State private var workspace = WorkspaceState()
    @State private var setup = false
    @State private var chatFeatures = false
    @State private var agentPicker = false
    @State private var openSession: WorkspaceState.Fence?
    @State private var sessionKey = ""

    @State private var palette = false
    @State private var quickDraft: DaemonContext?
    @State private var linkNotice: String?

    private var linkResolution: DesktopLink.Resolution? {
        guard let request = integration?.linkRequest else { return nil }
        guard let link = request.link else { return .unavailable }
        let context = store.contexts[link.profile]
        return link.resolve(loaded: store.profilesLoaded, known: store.profiles.contains { $0.id == link.profile },
            authenticating: context == nil || context?.phase == .loading || context?.phase == .reconnecting,
            allowed: context?.fence != nil && context?.availability(link.feature) == .available,
            sessionsReady: context?.sessionsReconciled == true || context?.readErrors[.sessions] != nil,
            sessionsAllowed: context?.availability(.feature_sessions) == .available,
            hasSession: context?.sessions.contains { $0.id == link.session } == true && context?.sessionsReconciled == true)
    }

    private var paletteRows: [PaletteRow] {
        var rows = DesktopContract.Route.allCases.map { PaletteRow(label: $0.title, profile: nil, destination: .init($0)) }
        for profile in store.profiles {
            rows.append(.init(label: "Daemon: \(profile.endpoint)", profile: profile.id, destination: .init(.route_overview)))
            guard let context = store.contexts[profile.id], context.fence != nil,
                  context.availability(.feature_sessions) == .available, !context.sessionsSaved else { continue }
            if context.availability(.feature_history) == .available {
                rows += context.sessions.map { .init(label: "Session: " + $0.title, profile: profile.id, destination: .init(session: $0.id)) }
            }
            if context.availability(.feature_agents_read) == .available,
               context.availability(.feature_history) == .available {
                var seen = Set<String>()
                rows += context.sessions.compactMap { session in
                    guard let agent = session.agent, seen.insert(agent).inserted else { return nil }
                    return .init(label: "Agent: \(agent) — \(session.title)", profile: profile.id,
                                 destination: .init(session: session.id))
                }
            }
        }
        return rows
    }

    var body: some View {
        NavigationSplitView {
            List(selection: Binding<DesktopContract.Route?>(get: { workspace.destination.section }, set: {
                if let section = $0, section != workspace.destination.section {
                    linkNotice = nil
                    workspace.navigate(WorkspaceDestination(section))
                }
            })) {
                ForEach(DesktopContract.Route.allCases, id: \.self) { route in
                    Label(route.title, systemImage: route.icon).tag(route)
                }
            }
            .navigationTitle("Workspace")
            .navigationSplitViewColumnWidth(min: 155, ideal: 200)
        } detail: {
            VStack(spacing: 0) {
                if let notice = workspace.notice ?? workspace.context?.notice {
                    Text(notice).frame(maxWidth: .infinity, alignment: .leading).padding(8).background(.bar)
                }
                if let linkNotice {
                    ContentUnavailableView(linkNotice, systemImage: "link")
                } else {
                    detail.navigationTitle(workspace.destination.section.title)
                }
            }
        }
        .toolbar {
            ToolbarItem {
                Picker("Daemon Profile", selection: Binding(get: { workspace.context?.profile.id }, set: { id in
                    if let id, let context = store.activate(id) { workspace.bind(context) }
                })) {
                    if workspace.context == nil { Text("No Profile").tag(UUID?.none) }
                    ForEach(store.profiles, id: \.id) { profile in
                        Text("\(profile.endpoint) · \(profile.id.uuidString.prefix(6))").tag(Optional(profile.id))
                    }
                }.disabled(store.pairing || store.quitting)
            }
            ToolbarItem { Button("Add Daemon…", systemImage: "plus") { setup = true }.disabled(store.quitting) }
            ToolbarItem { Button("Command Palette", systemImage: "magnifyingglass") { palette = true }.keyboardShortcut("k") }
            ToolbarItem { Button("Quick Entry", systemImage: "square.and.pencil") { quickDraft = workspace.context }
                .keyboardShortcut("j", modifiers: [.command, .shift]).disabled(workspace.context?.fence == nil) }
            if integration?.wake.listening == true {
                ToolbarItem { Label("Listening for Hey Metiq", systemImage: "mic.fill") }
            }
            ToolbarItem { SettingsLink { Label("App Settings", systemImage: "gearshape") } }
        }
        .onChange(of: store.profileID, initial: true) {
            // An existing window never follows another window's profile selection.
            if workspace.context == nil { workspace.bind(store.selectedContext) }
        }
        .onChange(of: integration?.wakeRevision, initial: true) {
            if let id = integration?.takeWakeTarget(), let context = store.contexts[id] {
                workspace.bind(context)
                if workspace.destination.section != .route_chat { workspace.navigate(.init(.route_chat)) }
                linkNotice = nil
            }
        }
        .onChange(of: integration?.revision, initial: true) {
            if integration?.takeQuickEntry() == true {
                if let context = store.selectedContext ?? workspace.context, context.fence != nil { quickDraft = context }
            } else if let route = integration?.takeRoute() {
                if let destination = route.destination(in: store.contexts[route.profile]) {
                    workspace.bind(store.contexts[route.profile])
                    workspace.navigate(destination)
                } else { workspace.navigate(.init(.route_overview)) }
            }
        }
        .onChange(of: integration?.linkRequest?.id, initial: true) { prepareLink() }
        .onChange(of: store.profilesLoaded) { prepareLink() }
        .onChange(of: linkResolution, initial: true) {
            guard let request = integration?.linkRequest, let resolution = linkResolution else { return }
            switch resolution {
            case .waiting: linkNotice = "Waiting for Daemon Authorization"
            case .unavailable:
                linkNotice = "Link Unavailable"
                integration?.finishLink(request.id)
            case .navigate(let target):
                guard let id = request.link?.profile else { return }
                workspace.bind(store.contexts[id])
                workspace.navigate(target)
                linkNotice = nil
                integration?.finishLink(request.id)
            }
        }
        .sheet(isPresented: $palette) {
            DesktopPalette(rows: paletteRows) { row in
                linkNotice = nil
                row.select(in: workspace, context: store.navigationContext)
            }
        }
        .sheet(isPresented: Binding(get: { quickDraft != nil }, set: { if !$0 { quickDraft = nil } })) {
            if let quickDraft { QuickEntryDraft(context: quickDraft) }
        }
        .onDisappear { workspace.close() }
        .sheet(isPresented: $setup) { OnboardingSheet(app: store) }
        .alert("Open Session", isPresented: Binding(get: { openSession != nil }, set: { if !$0 { openSession = nil } }),
               presenting: openSession) { origin in
            TextField("Session key", text: $sessionKey)
            Button("Open") {
                guard workspace.matches(origin) else { return }
                let key = wireTrim(sessionKey)
                workspace.navigate(WorkspaceDestination(session: key.isEmpty ? UUID().uuidString.lowercased() : key))
            }
            Button("Cancel", role: .cancel) {}
        } message: { _ in
            Text("Enter an existing session key or leave it blank for a new session.")
        }
    }

    private func prepareLink() {
        if store.profilesLoaded, let link = integration?.linkRequest?.link {
            _ = store.navigationContext(link.profile)
        }
    }

    @ViewBuilder private var detail: some View {
        if let context = workspace.context {
            VStack(spacing: 0) {
            if let fence = context.fence { PendingEditPrompt(context: context, fence: fence).id(fence) }
            switch workspace.destination.section {
            case .route_chat: chat(context)
            case .route_overview:
                ScrollView {
                    VStack(alignment: .leading, spacing: 12) {
                        LabeledContent("Connection", value: context.phase.rawValue)
                        OverviewMetrics(context: context).id(workspace.context?.fence)
                        Inbox(store: workspace)
                        SectionFeatures(route: .route_overview, context: context)
                    }.padding()
                }
            case .route_diagnostics:
                Diagnostics(context: context, reconnect: {
                    if !store.pairing, !store.quitting { context.start() }
                })
            case .route_connections:
                Form {
                    LabeledContent("Daemon", value: context.profile.endpoint)
                    LabeledContent("Connection", value: context.phase.rawValue)
                    if context.phase == .connected || context.phase == .reconnecting || context.phase == .loading {
                        Button("Disconnect") { _ = context.stop() }.disabled(store.pairing || store.quitting)
                    } else {
                        Button("Connect") { context.start() }.disabled(store.pairing || store.quitting)
                    }
                    ConnectionsSurface(context: context).id(context.fence)
                }.formStyle(.grouped)
            case .route_routines: Routines(context: context).id(context.fence)
            case .route_library: ArtifactLibrary(context: context).id(context.fence)
            case .route_workspace:
                TabView {
                    ManagedWorktrees(context: context).id(context.fence).tabItem { Text("Worktrees") }
                    WorkspacePage(context: context, terminal: context.terminal).tabItem { Text("Terminal") }
                }.id(context.profile.id)
            case .route_capabilities: CapabilitiesSurface(context: context).id(context.fence)
            case .route_settings:
                SettingsSurface(context: context, fence: context.fence).id(context.phase).id(context.fence)
            case .route_tasks:
                TasksSurface(context: context).id(context.phase).id(context.fence)
            }
            }.id(context.profile.id)
        } else {
            ContentUnavailableView {
                Label("Connect to Metiq", systemImage: "personalhotspot")
            } description: {
                Text(store.profiles.isEmpty ? "Add a trusted local daemon to get started." : "Choose a daemon profile to open this workspace.")
            } actions: {
                if store.profiles.isEmpty { Button("Add Daemon…") { setup = true } }
            }
        }
    }

    private func chat(_ context: DaemonContext) -> some View {
        VStack(spacing: 0) {
            ViewThatFits(in: .horizontal) {
                HStack { sessionControls(context) }
                VStack(alignment: .leading) { sessionControls(context) }
            }.padding()
            if context.sessionsSaved { Text("Saved / Offline").foregroundStyle(.secondary) }
            if let error = context.readErrors[.sessions] { Text(error).foregroundStyle(.secondary) }
            if context.reading.contains(.sessions), context.sessions.isEmpty { ProgressView("Loading Sessions") }
            Divider()
            if let session = workspace.session {
                Conversation(store: workspace, session: session).id(workspace.epoch)
            } else if context.talk.open || !context.talk.message.isEmpty {
                TalkControls(talk: context.talk, available: context.availability(.feature_talk_relay) == .available)
                    .padding()
            } else if context.phase != .connected {
                ContentUnavailableView(context.phase.rawValue, systemImage: "personalhotspot.slash")
            } else if workspace.allows(.feature_history) {
                ContentUnavailableView("Select a Session", systemImage: "bubble.left.and.bubble.right")
            } else {
                ContentUnavailableView("Chat Unavailable", systemImage: "bubble.left.and.bubble.right",
                                       description: Text("Check daemon build, capabilities and permissions in Diagnostics."))
            }
        }
    }

    @ViewBuilder private func sessionControls(_ context: DaemonContext) -> some View {
                Picker("Session", selection: Binding(get: { workspace.session }, set: {
                    workspace.navigate($0.map { WorkspaceDestination(session: $0) } ?? WorkspaceDestination(.route_chat))
                })) {
                    Text("No Session").tag(String?.none)
                    ForEach(context.sessions) { Text($0.title).tag(Optional($0.id)) }
                    if let key = workspace.session, !context.sessions.contains(where: { $0.id == key }) {
                        Text(key).tag(Optional(key))
                    }
                }
                if context.explicitAgentRequired {
                    Button("New Session…", systemImage: "square.and.pencil") { agentPicker = true }
                        .disabled(!workspace.allows(.feature_agent_session_picker))
                        .popover(isPresented: $agentPicker) {
                            AgentSessionPicker(workspace: workspace, context: context).id(context.fence)
                        }
                } else {
                    Button("Open Session…", systemImage: "square.and.pencil") {
                        sessionKey = ""; openSession = workspace.fence
                    }.disabled(!workspace.allows(.feature_history))
                }
                Button("Refresh Sessions", systemImage: "arrow.clockwise") { context.refresh(.sessions) }
                    .disabled(!workspace.allows(.feature_sessions))
                Button("Chat Features", systemImage: "info.circle") { chatFeatures = true }
                    .popover(isPresented: $chatFeatures) {
                        Form { SectionFeatures(route: .route_chat, context: context) }
                            .formStyle(.grouped).frame(width: 375, height: 300)
                    }
    }
}

struct SectionFeatures: View {
    let route: DesktopContract.Route
    let context: DaemonContext

    var body: some View {
        Section("Features") {
            if !WebComponentHost.engineAvailable && [.route_tasks, .route_library, .route_capabilities, .route_workspace].contains(route) {
                Text("HTML content is unavailable on this system.")
            }
            ForEach(DesktopContract.Feature.allCases.filter { DesktopContract.features[$0]?.route == route }, id: \.self) { feature in
                LabeledContent(feature.rawValue.replacingOccurrences(of: "-", with: " ").capitalized,
                               value: status(feature))
            }
        }
    }

    private func status(_ feature: DesktopContract.Feature) -> String {
        if feature == .feature_web_component_engine {
            return WebComponentHost.engineAvailable ? "Installed" : "Unavailable on This System"
        }
        return switch context.availability(feature) {
        case .unsupported: "Unavailable on This Build"
        case .denied: "Permission Denied"
        case .disconnected: context.phase.rawValue
        case .available:
            // Daemon support is not proof that a native page is implemented.
            switch feature {
            case .feature_approvals_read, .feature_approvals_decide, .feature_questions_read, .feature_questions_answer,
                 .feature_sessions, .feature_history, .feature_legacy_composer, .feature_stop, .feature_tool_activity,
                 .feature_profiles, .feature_status_item: "Available"
            default: "No Workspace Control"
            }
        }
    }
}

private extension DesktopContract.Route {
    var title: String { rawValue.capitalized }
    var icon: String {
        switch self {
        case .route_overview: "rectangle.grid.2x2"
        case .route_chat: "bubble.left.and.bubble.right"
        case .route_tasks: "checklist"
        case .route_routines: "clock"
        case .route_library: "books.vertical"
        case .route_capabilities: "puzzlepiece.extension"
        case .route_connections: "personalhotspot"
        case .route_settings: "gearshape"
        case .route_diagnostics: "stethoscope"
        case .route_workspace: "square.split.2x2"
        }
    }
}

struct Conversation: View {
    let store: WorkspaceState
    let session: String
    @State private var draft = ""
    @State private var editingQueued: String?
    @State private var followLatest = true
    @State private var scrollPosition = ScrollPosition(idType: TimelineRowID.self, edge: .bottom)

    private enum TimelineRowID: Hashable {
        case entry(String, Int), legacy(Int), latest
    }

    private struct TimelineRow: Identifiable {
        let id: TimelineRowID
        let message: JSONValue
    }

    private var timelineRows: [TimelineRow] {
        let messages = store.history?.messages ?? []
        var counts: [String: Int] = [:]
        return messages.enumerated().map { index, message in
            let id: TimelineRowID
            if let entry = message["entry_id"]?.string, !entry.isEmpty {
                let occurrence = counts[entry, default: 0]
                counts[entry] = occurrence + 1
                id = .entry(entry, occurrence)
            } else {
                // Legacy pages have no entry identity. Number from the end so
                // prepending a page does not reidentify the visible rows.
                id = .legacy(index - messages.count)
            }
            return TimelineRow(id: id, message: message)
        }
    }
    private var lastSequences: [Int64] { store.previews.keys.sorted().compactMap { store.previews[$0]?.last?.sequence } }

    var body: some View {
        if let context = store.context, let fence = store.fence, store.allows(.feature_session_touched_files) {
            TabView {
                conversation.tabItem { Text("Conversation") }
                SessionChanges(store: store, context: context, fence: fence, session: session)
                    .id(fence).tabItem { Text("Changes") }
            }
        } else { conversation }
    }

    private var conversation: some View {
        let fence = store.fence
        return VStack(spacing: 0) {
            ScrollView {
                    LazyVStack(alignment: .leading, spacing: 12) {
                        if store.historySaved { Text("Saved / Offline").foregroundStyle(.secondary) }
                        if store.hasOlder {
                            Button("Load Older Messages") {
                                followLatest = false
                                store.loadOlder()
                            }.disabled(store.readingHistory)
                        }
                        if store.history == nil, store.readingHistory { ProgressView("Loading Conversation") }
                        if !store.allows(.feature_history) {
                            Label(store.context?.phase == .connected ? "History Unavailable" : (store.context?.phase.rawValue ?? "Disconnected"),
                                  systemImage: "exclamationmark.circle")
                        }
                        if let error = store.historyError { Text(error).foregroundStyle(.secondary) }
                        ForEach(timelineRows) { row in
                            if row.message["role"]?.string == "tool" {
                                if let call = row.message["meta"]?["tool_call_id"]?.string, !call.isEmpty {
                                    DisclosureGroup("Tool Result") { Text(verbatim: call).textSelection(.enabled) }
                                }
                            } else if let text = messageText(row.message) {
                                MessageRow(title: row.message["role"]?.string?.capitalized ?? "Message", text: text)
                                    .contextMenu {
                                        if let context = store.context, context.availability(.feature_talk_speak) == .available {
                                            Button("Read Aloud") { Task { await context.talk.speak(text) } }
                                        }
                                    }
                            }
                        }
                        ForEach(store.previews.keys.sorted(), id: \.self) { id in
                            if let preview = store.previews[id], let last = preview.last {
                                let text = messageText(last.payload["message"]) ?? last.payload["errorMessage"]?.string ?? preview.text
                                // Only a matching daemon identity (not matching text) can hide a preview.
                                let reconciled = last.state == .final && store.history?.messages.contains {
                                    $0["role"]?.string == "assistant" && $0["meta"]?["run_id"]?.string == id
                                } == true
                                if !reconciled {
                                    MessageRow(title: preview.interrupted ? "Interrupted" : caption(last), text: text)
                                }
                            }
                        }
                        if let run = store.history?.projections["inFlightRun"], run.object != nil, store.previews.isEmpty {
                            Label("Run in progress on daemon", systemImage: "hourglass")
                        }
                        if store.allows(.feature_reasoning), let reasoning = store.reasoning {
                            DisclosureGroup("Model Reasoning") { Text(verbatim: reasoning.text).textSelection(.enabled) }
                                .id(reasoning.run)
                        }
                        if store.allows(.feature_tool_activity) {
                            ForEach(store.toolOrder, id: \.self) { id in
                                if let tool = store.tools[id] {
                                    DisclosureGroup {
                                        Text(verbatim: tool.detail ?? tool.status.rawValue).textSelection(.enabled)
                                    } label: {
                                        Label("\(tool.name) — \(tool.status.rawValue)", systemImage: "wrench.and.screwdriver")
                                    }
                                }
                            }
                        }
                        Inbox(store: store)
                        Color.clear.frame(height: 1).id(TimelineRowID.latest)
                    }
                    .scrollTargetLayout()
                    .padding().frame(maxWidth: .infinity, alignment: .leading)
            }
            .scrollPosition($scrollPosition, anchor: .top)
            .onScrollGeometryChange(for: Bool.self) { geometry in
                geometry.contentSize.height - geometry.visibleRect.maxY <= 24
            } action: { _, nearEnd in
                if scrollPosition.isPositionedByUser { followLatest = nearEnd }
            }
            .onChange(of: timelineRows.map(\.id)) {
                if followLatest { scrollPosition.scrollTo(edge: .bottom) }
            }
            .onChange(of: lastSequences) {
                if followLatest { scrollPosition.scrollTo(edge: .bottom) }
            }
            if !followLatest {
                Button("Jump to Latest") {
                    followLatest = true
                    scrollPosition.scrollTo(edge: .bottom)
                }
            }
            Divider()
            if let context = store.context {
                TalkControls(talk: context.talk, available: context.availability(.feature_talk_relay) == .available)
            }
            ChatControls(store: store)
            if let context = store.context, store.usesOutbox {
                let rows = context.outboxRows.filter { $0.session == session }
                ForEach(rows, id: \.id) { row in
                    HStack {
                        Text(row.state.rawValue.capitalized)
                        Text(row.text ?? "").lineLimit(1)
                        Spacer()
                        if row.state == .queued, let text = row.text {
                            Button("Edit") { editingQueued = row.id; draft = text }
                        }
                        if row.state == .failed || row.state == .ambiguous {
                            Button("Copy to Draft") {
                                editingQueued = nil
                                draft = row.text ?? ""
                                store.showNotice(DesktopOutbox.duplicateWarning)
                            }
                        }
                        if row.state == .queued || row.state == .failed || row.state == .ambiguous {
                            Button("Dismiss") {
                                Task {
                                    do {
                                        _ = try await context.outbox?.discard(id: row.id)
                                        await context.outboxChanged()
                                    } catch { store.showNotice("Could not dismiss the message.") }
                                }
                            }
                        }
                    }.padding(.horizontal)
                }
                if !rows.isEmpty {
                    Button("Refresh Outbox") { context.refreshOutbox(reconcile: true) }
                        .disabled(store.fence == nil)
                }
            }
            HStack(alignment: .bottom) {
                TextField("Message", text: $draft, axis: .vertical).lineLimit(1...5)
                    .accessibilityHint("Press Command Return to send")
                Button(editingQueued == nil ? "Send" : "Save Edit", systemImage: "arrow.up.circle") {
                    if let id = editingQueued, let context = store.context, let outbox = context.outbox {
                        let submitted = draft
                        let presentation = store.presentation
                        Task {
                            do {
                                let edited = try await outbox.editQueued(id: id, text: submitted)
                                await context.outboxChanged()
                                guard store.presentation == presentation else { return }
                                if edited {
                                    if draft == submitted { draft = "" }
                                    editingQueued = nil
                                } else {
                                    store.showNotice("This message can no longer be edited. Your draft was kept.")
                                }
                            } catch { store.showNotice("Could not save the edit.") }
                        }
                    } else if store.usesOutbox {
                        let submitted = draft
                        let presentation = store.presentation
                        Task {
                            if await store.enqueue(submitted, presentation: presentation), draft == submitted { draft = "" }
                        }
                    } else if store.send(draft, fence: fence) { draft = "" }
                }.keyboardShortcut(.return, modifiers: .command)
                    .disabled(!store.canAddressConversation || !(store.usesOutbox ? store.canQueue : store.allows(.feature_legacy_composer)) || wireTrim(draft).isEmpty || store.sending)
                if store.allows(.feature_attachments), let fence, editingQueued == nil {
                    Button("Attach and Send…", systemImage: "paperclip") {
                        let text = draft
                        Task {
                            if await store.sendAttachment(text, fence: fence), draft == text { draft = "" }
                        }
                    }.disabled(store.sending || store.activeSteeringRun != nil || !store.canAddressConversation || wireTrim(draft).isEmpty)
                }
                if store.allows(.feature_targeted_steering), let run = store.activeSteeringRun, let fence, editingQueued == nil {
                    Button("Steer Run") {
                        let text = draft
                        Task {
                            if await store.steer(text, run: run, fence: fence), draft == text { draft = "" }
                        }
                    }.disabled(store.sending || wireTrim(draft).isEmpty || draft.utf8.count > 16_384)
                }
                Button("Stop Run", systemImage: "stop.circle") { store.abort(fence: fence) }
                    .keyboardShortcut(".", modifiers: .command)
                    .disabled(!store.allows(.feature_stop))
            }.padding().disabled(store.fence == nil && !store.canQueue)
        }
        .navigationTitle(session)
    }

    private func caption(_ chat: ChatEvent) -> String {
        switch chat.state {
        case .status: return chat.payload["phase"]?.string ?? "Working…"
        case .delta: return "Assistant · Streaming"
        case .final: return "Assistant · Finished"
        case .aborted: return "Run Stopped"
        case .error: return "Run Failed"
        }
    }
}

private struct MessageRow: View {
    let title: String
    let text: String
    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(title).font(.caption).foregroundStyle(.secondary).accessibilityAddTraits(.isHeader)
            if !text.isEmpty { Text(text).textSelection(.enabled) }
        }
    }
}

private struct Inbox: View {
    let store: WorkspaceState
    var body: some View {
        let fence = store.fence
        if let context = store.context, let fence {
            let questions = context.questions.filter { $0.session == nil || $0.session == store.session }
            VStack(alignment: .leading, spacing: 12) {
                ForEach(context.approvals) { row in
                    ApprovalCard(row: row, enabled: store.allows(.feature_approvals_decide)) {
                        context.decide(row, decision: $0, window: store, fence: fence)
                    }
                }
                ForEach(questions) { row in
                    QuestionCard(row: row, enabled: store.allows(.feature_questions_answer)) {
                        context.answer(row, answers: $0, window: store, fence: fence)
                    }
                }
                InboxExtras(store: store, context: context, fence: fence)
            }
            .id(fence)
        }
    }
}

private struct ApprovalCard: View {
    let row: Approval
    let enabled: Bool
    let decide: (String) -> Void
    @State private var decision: String?

    var body: some View {
        GroupBox("Execution Approval") {
            VStack(alignment: .leading) {
                Text(row.command).font(.system(.body, design: .monospaced)).textSelection(.enabled)
                if let session = row.session { Text("Session: \(session)").foregroundStyle(.secondary) }
                if let host = row.host { Text("Host: \(host)").foregroundStyle(.secondary) }
                if let directory = row.directory { Text("Working Directory: \(directory)").foregroundStyle(.secondary) }
                ForEach(Array(row.warnings.enumerated()), id: \.offset) { _, warning in
                    Label(warning, systemImage: "exclamationmark.triangle")
                }
                Text(Date(timeIntervalSince1970: Double(row.expires) / 1000), format: .relative(presentation: .named))
                    .accessibilityLabel("Approval expiry")
                HStack {
                    ForEach(row.decisions, id: \.self) { option in
                        Button(option.replacingOccurrences(of: "-", with: " ").capitalized) { decision = option }
                    }
                }.disabled(!enabled)
            }.frame(maxWidth: .infinity, alignment: .leading)
        }
        .confirmationDialog("Resolve Execution Approval?", isPresented: Binding(get: { decision != nil }, set: { if !$0 { decision = nil } }),
                            titleVisibility: .visible, presenting: decision) { option in
            Button("Confirm \(option.replacingOccurrences(of: "-", with: " ").capitalized)") { decide(option); decision = nil }
            Button("Cancel", role: .cancel) { decision = nil }
        } message: { _ in Text(row.command) }
    }
}

private struct QuestionCard: View {
    let row: QuestionRequest
    let enabled: Bool
    let answer: ([String: [String]]) -> Void
    @State private var choices: [String: Set<String>] = [:]
    @State private var custom: [String: String] = [:]

    private var values: [String: [String]] {
        Dictionary(uniqueKeysWithValues: row.prompts.map { prompt in
            let text = wireTrim(custom[prompt.id] ?? "")
            let labels = prompt.labels.filter { choices[prompt.id, default: []].contains($0) }
            return (prompt.id, text.isEmpty ? labels : (prompt.multiSelect == true ? labels + [text] : [text]))
        })
    }

    var body: some View {
        GroupBox("Question from Metiq") {
            VStack(alignment: .leading, spacing: 10) {
                ForEach(row.prompts) { prompt in
                    Text(prompt.header).font(.headline)
                    Text(prompt.question)
                    ForEach(prompt.options ?? [], id: \.label) { option in
                        Toggle(option.label, isOn: Binding(get: { choices[prompt.id, default: []].contains(option.label) }, set: { checked in
                            if !checked { choices[prompt.id, default: []].remove(option.label) }
                            else if prompt.multiSelect == true { choices[prompt.id, default: []].insert(option.label) }
                            else { choices[prompt.id] = [option.label]; custom[prompt.id] = nil }
                        }))
                        if let description = option.description { Text(description).font(.caption).foregroundStyle(.secondary) }
                    }
                    if prompt.labels.isEmpty || prompt.isOther == true {
                        let binding = Binding(get: { custom[prompt.id, default: ""] }, set: { custom[prompt.id] = $0 })
                        if prompt.isSecret == true { SecureField("Answer to \(prompt.header)", text: binding) }
                        else { TextField("Answer to \(prompt.header)", text: binding) }
                    }
                }
                Button("Submit Answers") { answer(values) }.disabled(!row.accepts(values))
            }.frame(maxWidth: .infinity, alignment: .leading).disabled(!enabled)
        }
    }
}
