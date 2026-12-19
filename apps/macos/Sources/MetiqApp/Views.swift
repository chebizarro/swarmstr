import SwiftUI
import MetiqKit

struct MainWindow: View {
    let store: AppStore
    @State private var setup = false
    @State private var newSession = false
    @State private var sessionKey = ""
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        NavigationSplitView {
            List(selection: Binding(get: { store.session }, set: { store.select($0) })) {
                Section("Sessions") {
                    if store.reading.contains(.sessions), store.sessions.isEmpty { ProgressView("Loading Sessions") }
                    ForEach(store.sessions) { row in Text(row.title).tag(row.id) }
                    if let key = store.session, !store.sessions.contains(where: { $0.id == key }) {
                        Text(key).tag(key)
                    }
                }
                Section {
                    Button("Open Session…", systemImage: "square.and.pencil") {
                        sessionKey = ""; newSession = true
                    }.keyboardShortcut("n").disabled(store.phase != .connected)
                    Button("Refresh Sessions", systemImage: "arrow.clockwise") { store.refresh(.sessions) }
                        .disabled(store.phase != .connected)
                }
            }.navigationSplitViewColumnWidth(min: 200, ideal: 245)
        } detail: {
            VStack(spacing: 0) {
                if let notice = store.notice {
                    Text(notice).frame(maxWidth: .infinity, alignment: .leading).padding(8).background(.bar)
                }
                if store.profiles.isEmpty {
                    ContentUnavailableView {
                        Label("Connect to Metiq", systemImage: "personalhotspot")
                    } description: {
                        Text("Add a trusted local daemon to get started.")
                    } actions: {
                        Button("Add Daemon…") { setup = true }
                    }
                } else if let session = store.session {
                    Conversation(store: store, session: session).id(store.fence)
                } else if store.phase == .connected {
                    ContentUnavailableView("Select a Session", systemImage: "bubble.left.and.bubble.right",
                                           description: Text("Choose a session or open one by key."))
                } else {
                    ContentUnavailableView(store.phase.rawValue, systemImage: "personalhotspot.slash")
                }
            }
            .safeAreaInset(edge: .bottom) {
                if store.session == nil { Inbox(store: store) }
            }
        }
        .toolbar {
            ToolbarItem {
                Picker("Daemon Profile", selection: Binding(get: { store.profileID }, set: { if let id = $0 { store.activate(id) } })) {
                    if store.profileID == nil { Text("No Profile").tag(UUID?.none) }
                    ForEach(store.profiles, id: \.id) { profile in
                        Text("\(profile.endpoint) · \(profile.id.uuidString.prefix(6))").tag(Optional(profile.id))
                    }
                }.disabled(store.phase == .pairing || store.quitting)
            }
            ToolbarItem {
                Button("Diagnostics", systemImage: "stethoscope") { openWindow(id: "diagnostics") }
            }
            ToolbarItem { SettingsLink { Label("Settings", systemImage: "gearshape") } }
        }
        .sheet(isPresented: $setup) { PairingForm(store: store) }
        .alert("Open Session", isPresented: $newSession) {
            TextField("Session key", text: $sessionKey)
            Button("Open") {
                let key = wireTrim(sessionKey)
                store.select(key.isEmpty ? UUID().uuidString.lowercased() : key)
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Enter an existing session key or leave it blank for a new session.")
        }
    }
}

struct Conversation: View {
    let store: AppStore
    let session: String
    @State private var draft = ""
    private var messageCount: Int { store.history?.messages.count ?? 0 }
    private var lastSequences: [Int64] { store.previews.keys.sorted().compactMap { store.previews[$0]?.last?.sequence } }

    var body: some View {
        let fence = store.fence
        VStack(spacing: 0) {
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 12) {
                        if store.history == nil, store.reading.contains(.history) { ProgressView("Loading Conversation") }
                        if let error = store.readErrors[.history] { Text(error).foregroundStyle(.secondary) }
                        ForEach(Array((store.history?.messages ?? []).enumerated()), id: \.offset) { _, message in
                            if let text = messageText(message), message["role"]?.string != "tool" {
                                MessageRow(title: message["role"]?.string?.capitalized ?? "Message", text: text)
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
                        ForEach(store.tools.keys.sorted(), id: \.self) { id in
                            Label(store.tools[id] ?? "Tool", systemImage: "wrench.and.screwdriver")
                        }
                        if let activity = store.history?.projections["activity"]?.array, !activity.isEmpty {
                            Label("\(activity.count) tool result(s) in history", systemImage: "wrench.and.screwdriver")
                        }
                        Inbox(store: store)
                        Color.clear.frame(height: 1).id("latest")
                    }.padding().frame(maxWidth: .infinity, alignment: .leading)
                }
                .onChange(of: messageCount) { proxy.scrollTo("latest", anchor: .bottom) }
                .onChange(of: lastSequences) { proxy.scrollTo("latest", anchor: .bottom) }
            }
            Divider()
            HStack(alignment: .bottom) {
                TextField("Message", text: $draft, axis: .vertical).lineLimit(1...5)
                    .accessibilityHint("Press Command Return to send")
                Button("Send", systemImage: "arrow.up.circle") {
                    if store.send(draft, fence: fence) { draft = "" }
                }.keyboardShortcut(.return, modifiers: .command)
                    .disabled(!store.allows("agent") || wireTrim(draft).isEmpty || store.sending)
                Button("Stop Run", systemImage: "stop.circle") { store.abort(fence: fence) }
                    .keyboardShortcut(".", modifiers: .command)
                    .disabled(!store.allows("chat.abort"))
            }.padding().disabled(store.phase != .connected)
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
    let store: AppStore
    var body: some View {
        let fence = store.fence
        let questions = store.questions.filter { $0.session == nil || $0.session == store.session }
        if !store.approvals.isEmpty || !questions.isEmpty {
            VStack(alignment: .leading, spacing: 12) {
                ForEach(store.approvals) { row in
                    ApprovalCard(row: row, enabled: store.allows("exec.approval.resolve")) { store.decide(row, decision: $0, fence: fence) }
                }
                ForEach(questions) { row in
                    QuestionCard(row: row, enabled: store.allows("question.resolve")) { store.answer(row, answers: $0, fence: fence) }
                }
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
