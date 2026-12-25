import AppKit
import SwiftUI
import Observation
import MetiqKit
import SwiftTerm

struct TerminalReplay {
    static let marker = "\u{18}\u{1b}[0m\r\n[Terminal output skipped]\r\n"
    private(set) var end: Int64 = 0

    mutating func feed(_ data: Data, endingAt offset: Int64, render: (ArraySlice<UInt8>) -> Void) throws -> Bool {
        guard offset >= data.count else { throw GatewayFailure.protocolViolation }
        guard offset > end else { return false }
        let start = offset - Int64(data.count)
        let gap = start > end
        if gap { render(Array(Self.marker.utf8)[...]) }
        render(Array(data.dropFirst(Int(max(0, end - start))))[...])
        end = offset
        return gap
    }
}

@MainActor @Observable final class TerminalWorkspace {
    @MainActor @Observable final class Tab: Identifiable, @preconcurrency TerminalViewDelegate {
        let id: String
        let cwd: String
        let view = TerminalView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        weak var workspace: TerminalWorkspace?
        var stream = TerminalReplay()
        var attached = false
        var gap = false
        var ended = false
        @ObservationIgnored var size: [String: JSONValue]?
        @ObservationIgnored var input: [String] = []
        @ObservationIgnored var inputBytes = 0
        @ObservationIgnored var writer: Task<Void, Never>?

        init(id: String, cwd: String, workspace: TerminalWorkspace) {
            self.id = id
            self.cwd = cwd
            self.workspace = workspace
            view.terminalDelegate = self
            view.setAccessibilityLabel("Remote terminal")
        }

        func sizeChanged(source: TerminalView, newCols: Int, newRows: Int) {
            size = ["cols": .integer(Int64(min(2000, max(1, newCols)))),
                    "rows": .integer(Int64(min(2000, max(1, newRows))))]
            workspace?.write(self)
        }
        func send(source: TerminalView, data: ArraySlice<UInt8>) {
            guard attached else { return }
            guard let value = String(bytes: data, encoding: .utf8), inputBytes + data.count <= 64 * 1024 else {
                workspace?.message = "Terminal input is not valid UTF-8 or exceeds the input limit."
                return
            }
            input.append(value)
            inputBytes += data.count
            workspace?.write(self)
        }
        func setTerminalTitle(source: TerminalView, title: String) {}
        func hostCurrentDirectoryUpdate(source: TerminalView, directory: String?) {}
        func scrolled(source: TerminalView, position: Double) {}
        func requestOpenLink(source: TerminalView, link: String, params: [String: String]) {}
        func bell(source: TerminalView) {}
        func clipboardCopy(source: TerminalView, content: Data) {}
        func rangeChanged(source: TerminalView, startY: Int, endY: Int) {}
    }

    let profile: NativeProfile
    private let dial: DaemonContext.Dial
    private let delay: DaemonContext.Delay
    private var connection: (any OperatorConnection)?
    private var driver: Task<Void, Never>?
    private var epoch = UUID()
    private var early: [GatewayPush] = []
    private(set) var user = "Daemon account"
    private(set) var tabs: [Tab] = []
    private(set) var opening = false
    private(set) var ready = false
    var presenter: UUID?
    var confirmed = false
    var message = "Connect to a daemon to use the terminal."

    init(profile: NativeProfile, dial: @escaping DaemonContext.Dial, delay: @escaping DaemonContext.Delay) {
        self.profile = profile
        self.dial = dial
        self.delay = delay
    }

    var remote: Bool {
        let host = URL(string: profile.endpoint)?.host(percentEncoded: false)
        return host != "127.0.0.1" && host != "::1" && host != "[::1]"
    }

    func start() {
        guard driver == nil else { return }
        let run = epoch
        driver = Task { [weak self] in await self?.run(run) }
    }

    func stop() async {
        epoch = UUID()
        let task = driver
        driver = nil
        task?.cancel()
        let owner = connection
        connection = nil
        ready = false
        opening = false
        early.removeAll()
        confirmed = false
        for tab in tabs { tab.writer?.cancel(); tab.attached = false }
        tabs.removeAll()
        await owner?.close()
        await task?.value
    }

    private static let rule = DesktopContract.features[.feature_terminal_native]!

    private func run(_ run: UUID) async {
        var backoff: Duration = .milliseconds(250)
        while run == epoch && !Task.isCancelled {
            var failure: any Error = GatewayFailure.closed
            var owner: (any OperatorConnection)?
            do {
                let peer = try await dial(profile)
                owner = peer
                try Task.checkCancellation()
                switch FeatureAvailability(.feature_terminal_native, grant: peer.grant) {
                case .available: break
                case .denied: throw GatewayFailure.permissionDenied
                default: throw GatewayFailure.unsupported
                }
                let listing = try await call(.method_terminal_list, on: peer)
                guard listing["encodings"]?.array?.contains(.string("base64")) == true,
                      let sessions = listing["sessions"]?.array else { throw GatewayFailure.unsupported }
                let events = try await peer.subscribe(Self.rule.events.map(\.rawValue), buffer: 32)
                guard run == epoch else { throw CancellationError() }
                user = listing["user"]?.string ?? "Daemon account (name unavailable)"
                connection = peer

                let available = Set(sessions.compactMap { $0["sessionId"]?.string })
                for tab in tabs where !tab.ended {
                    guard available.contains(tab.id) else { tab.ended = true; continue }
                    do {
                        let reply = try await call(.method_terminal_attach, on: peer,
                            ["session_id": .string(tab.id), "encoding": .string("base64")])
                        guard run == epoch else { throw CancellationError() }
                        guard reply["sessionId"]?.string == tab.id else { throw GatewayFailure.protocolViolation }
                        try render(reply, into: tab, key: "bufferBase64")
                        tab.attached = true
                        resize(tab)
                    } catch is GatewayRejection {
                        if run == epoch { tab.ended = true }
                    }
                }
                ready = true
                message = ""
                for try await event in events {
                    guard run == epoch, !Task.isCancelled else { break }
                    guard event.generation == peer.generation else { continue }
                    try receive(event.push)
                    backoff = .milliseconds(250)
                }
            } catch { failure = error }
            await owner?.close()
            guard run == epoch, !Task.isCancelled else { return }
            connection = nil
            ready = false
            opening = false
            early.removeAll()
            for tab in tabs {
                tab.attached = false
                tab.writer?.cancel()
                tab.writer = nil
                tab.input.removeAll()
                tab.inputBytes = 0
            }
            switch failure as? GatewayFailure {
            case .transport, .overflow, .closed, .deadline:
                message = "Terminal disconnected. Reconnecting…"
                do { try await delay(backoff) } catch { break }
                backoff = min(backoff * 2, .seconds(8))
            case .permissionDenied:
                message = "Terminal is unavailable without the administrator grant."
                driver = nil
                return
            default:
                message = "Terminal is unavailable on this daemon."
                driver = nil
                return
            }
        }
        if run == epoch { driver = nil }
    }

    private func call(_ method: DesktopContract.Method, on peer: any OperatorConnection,
                      _ params: [String: JSONValue] = [:]) async throws -> JSONValue {
        guard let result = try await peer.call(method.rawValue, params: .object(params)) else {
            throw GatewayFailure.protocolViolation
        }
        return result
    }

    private func requireReceipt(_ reply: JSONValue) throws {
        guard reply["ok"]?.bool == true else { throw GatewayFailure.permissionDenied }
    }

    private func render(_ payload: JSONValue, into tab: Tab, key: String) throws {
        guard let end = payload["offset"]?.integer,
              let encoded = payload[key]?.string, let bytes = Data(base64Encoded: encoded) else {
            throw GatewayFailure.protocolViolation
        }
        if try tab.stream.feed(bytes, endingAt: end, render: { tab.view.feed(byteArray: $0) }) { tab.gap = true }
    }

    private func receive(_ event: GatewayPush) throws {
        guard let payload = event.payload, let id = payload["sessionId"]?.string else { throw GatewayFailure.protocolViolation }
        if let tab = tabs.first(where: { $0.id == id }), !tab.ended {
            if event.name == "terminal.exit" {
                tab.attached = false
                tab.ended = true
                tab.writer?.cancel()
            } else {
                try render(payload, into: tab, key: "dataBase64")
            }
        } else if opening {
            guard early.count < 32 else { throw GatewayFailure.overflow }
            early.append(event)
        }
    }

    func open(agent: String) async -> String? {
        guard ready, !opening, !remote || confirmed, let peer = connection else { return nil }
        opening = true
        defer {
            if connection === peer { opening = false; early.removeAll() }
        }
        do {
            let reply = try await call(.method_terminal_open, on: peer,
                ["cols": .integer(80), "rows": .integer(25), "encoding": .string("base64"),
                 "detachOnDisconnect": .bool(true), "agent_id": .string(agent)])
            guard connection === peer, let id = reply["sessionId"]?.string, let cwd = reply["cwd"]?.string else { return nil }
            let tab = Tab(id: id, cwd: cwd, workspace: self)
            tab.attached = true
            tabs.append(tab)
            for event in early where event.payload?["sessionId"]?.string == id { try receive(event) }
            resize(tab)
            return id
        } catch {
            if connection === peer { message = "Open not confirmed. \(errorText(error))" }
            return nil
        }
    }

    func resize(_ tab: Tab) {
        let size = tab.view.getTerminal().getDims()
        tab.sizeChanged(source: tab.view, newCols: size.cols, newRows: size.rows)
    }

    func write(_ tab: Tab) {
        guard tab.writer == nil, tab.attached, let peer = connection else { return }
        tab.writer = Task {
            defer { if connection === peer { tab.writer = nil } }
            do {
                while connection === peer, tab.attached, !Task.isCancelled {
                    var params: [String: JSONValue] = ["session_id": .string(tab.id)]
                    if let size = tab.size {
                        tab.size = nil
                        params.merge(size) { _, new in new }
                        try requireReceipt(await call(.method_terminal_resize, on: peer, params))
                    } else if !tab.input.isEmpty {
                        let text = tab.input.removeFirst()
                        tab.inputBytes -= text.utf8.count
                        params["data"] = .string(text)
                        try requireReceipt(await call(.method_terminal_input, on: peer, params))
                    } else { return }
                }
            } catch {
                if connection === peer {
                    tab.input.removeAll()
                    tab.inputBytes = 0
                    message = errorText(error)
                }
            }
        }
    }

    func close(_ tab: Tab) async {
        if !tab.ended {
            guard tab.attached, let peer = connection else { return }
            do {
                try requireReceipt(await call(.method_terminal_close, on: peer, ["session_id": .string(tab.id)]))
                guard connection === peer else { return }
            } catch { if connection === peer { message = errorText(error) }; return }
        }
        tab.attached = false
        tab.writer?.cancel()
        tabs.removeAll { $0 === tab }
    }

    func upload(_ url: URL, to tab: Tab) async {
        guard tab.attached, let peer = connection else { return }
        let limit = min(peer.grant.maxPayload ?? 1 << 20, 1 << 20)
        do {
            guard url.isFileURL, try url.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile == true,
                  limit > 4096 else { throw GatewayFailure.invalidRequest }
            let maxBytes = (limit - 4096) / 4 * 3
            let handle = try FileHandle(forReadingFrom: url)
            defer { try? handle.close() }
            let data = try handle.read(upToCount: maxBytes + 1) ?? Data()
            guard data.count <= maxBytes else {
                message = "File exceeds the single-upload limit (\(maxBytes) bytes)."
                return
            }
            guard connection === peer, tab.attached else { return }
            let result = try await call(.method_terminal_upload, on: peer,
                ["session_id": .string(tab.id), "name": .string(url.lastPathComponent),
                 "contentBase64": .string(data.base64EncodedString())])
            if connection === peer { message = result["path"]?.string.map { "Uploaded to \($0)" } ?? "Upload complete." }
        } catch { if connection === peer { message = "Upload not confirmed. \(errorText(error))" } }
    }
}

private struct TerminalWidget: NSViewRepresentable {
    let tab: TerminalWorkspace.Tab
    func makeNSView(context: Context) -> TerminalView { tab.view }
    func updateNSView(_ view: TerminalView, context: Context) {}
}

struct WorkspacePage: View {
    let context: DaemonContext
    let terminal: TerminalWorkspace
    @State private var presentation = UUID()
    @State private var agent = ""
    @State private var agents: [String] = []
    @State private var selected: String?
    @State private var confirmOpen = false
    @State private var upload: URL?
    @State private var uploadTab: TerminalWorkspace.Tab?
    @State private var confirmUpload = false

    var body: some View {
        Group {
            if terminal.presenter == presentation { pane }
            else if terminal.presenter == nil { Button("Show terminal here") { terminal.presenter = presentation } }
            else { Text("The terminal is open in another window for this daemon.") }
        }
        .onAppear { if terminal.presenter == nil { terminal.presenter = presentation } }
        .onDisappear { if terminal.presenter == presentation { terminal.presenter = nil } }
    }

    private var pane: some View {
        VStack(alignment: .leading) {
            Text("Host: \(terminal.profile.endpoint) · User: \(terminal.user)")
                .textSelection(.enabled)
            HStack {
                Picker("Agent workspace", selection: $agent) {
                    Text("Default").tag("")
                    ForEach(agents, id: \.self) { Text($0).tag($0) }
                }
                Button("Open terminal") {
                    if terminal.remote && !terminal.confirmed { confirmOpen = true }
                    else { open() }
                }.disabled(!terminal.ready || terminal.opening)
            }
            if !terminal.message.isEmpty { Text(terminal.message) }
            if !terminal.tabs.isEmpty {
                TabView(selection: $selected) {
                    ForEach(terminal.tabs) { tab in
                        VStack(alignment: .leading) {
                            HStack {
                                Text(tab.cwd).textSelection(.enabled)
                                if tab.gap { Text("Some terminal output was skipped.") }
                                if tab.ended { Text("Session ended") }
                                Spacer()
                                Button("Close session") { Task { await terminal.close(tab) } }
                                    .disabled(!tab.ended && !tab.attached)
                            }
                            TerminalWidget(tab: tab)
                                .dropDestination(for: URL.self) { files, _ in
                                    guard tab.attached, files.count == 1, let file = files.first, file.isFileURL else { return false }
                                    upload = file; uploadTab = tab; confirmUpload = true
                                    return true
                                }
                        }
                        .tabItem { Text(tab.cwd.isEmpty ? "Terminal" : (tab.cwd as NSString).lastPathComponent) }
                        .tag(Optional(tab.id))
                    }
                }
            }
        }
        .padding()
        .task(id: context.fence) {
            if context.fence != nil { terminal.start() }
            agents = await context.workspaceAgents()
        }
        .alert("Open an unconfined remote shell?", isPresented: $confirmOpen) {
            Button("Cancel", role: .cancel) {}
            Button("Open terminal") { terminal.confirmed = true; open() }
        } message: { Text("Commands run as \(terminal.user) on \(terminal.profile.endpoint).") }
        .alert("Upload to the remote workspace?", isPresented: $confirmUpload) {
            Button("Cancel", role: .cancel) { upload = nil; uploadTab = nil }
            Button("Upload") {
                if let file = upload, let tab = uploadTab { Task { await terminal.upload(file, to: tab) } }
                upload = nil; uploadTab = nil
            }
        } message: {
            Text("\(upload?.lastPathComponent ?? "") → \(terminal.profile.endpoint):\(uploadTab?.cwd ?? "")")
        }
    }

    private func open() { Task { if let id = await terminal.open(agent: agent) { selected = id } } }
}
