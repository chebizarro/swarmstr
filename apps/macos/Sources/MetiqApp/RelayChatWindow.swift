#if METIQ_EXPERIMENTAL_RELAY_CHAT
import SwiftUI
import MetiqKit

// NIP46Client allows one in-flight request; serialize send and receive crypto.
actor RelaySignerLane {
    private var busy = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func perform<T: Sendable>(_ operation: @Sendable () async throws -> T) async throws -> T {
        if busy { await withCheckedContinuation { waiters.append($0) } }
        else { busy = true }
        defer {
            if waiters.isEmpty { busy = false }
            else { waiters.removeFirst().resume() }
        }
        try Task.checkCancellation()
        return try await operation()
    }
}

struct RelayChatWindow: View {
    let identity: IdentityStore
    @State private var daemon = ""
    @State private var session = ""
    @State private var endpoints = ""
    @State private var draft = ""
    @State private var status = "Disconnected"
    @State private var chat: RelayChat?
    @State private var listener: Task<Void, Never>?
    @State private var sender: Task<Void, Never>?
    @State private var ready = false
    @State private var rows: [Row] = []

    private struct Row: Identifiable {
        let id: String
        var prompt: String?
        var run: ChatRun?
        var relay: String?
        var uncertain = false
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Experimental Relay Chat").font(.headline)
            Text("For private qualification only. Chat only; no gateway commands or approvals.")
                .foregroundStyle(.secondary)
            Group {
                TextField("Pinned daemon public key (hex)", text: $daemon)
                TextField("Exact paired session reference", text: $session)
                TextField("Approved wss relay URLs (space-separated)", text: $endpoints)
            }.disabled(listener != nil)
            HStack {
                Button("Connect", action: connect).disabled(listener != nil || !identity.saved)
                Button("Disconnect", action: disconnect).disabled(listener == nil)
                Text(status)
            }
            if let url = identity.relayApproval { Link("Open Signer Authorization…", destination: url) }
            List(rows) { row in
                VStack(alignment: .leading) {
                    if let prompt = row.prompt { Text(prompt) }
                    if let run = row.run {
                        Text(run.text.isEmpty ? run.status : run.text)
                    }
                    if let relay = row.relay { Text(relay).font(.caption).foregroundStyle(.secondary) }
                    if row.uncertain, row.run?.terminal != true { Text("Terminal result unknown").font(.caption) }
                }
                .textSelection(.enabled)
            }
            HStack {
                TextField("Message", text: $draft).onSubmit(send)
                Button("Send", action: send)
            }.disabled(!ready || sender != nil)
        }
        .padding()
        .frame(minWidth: 550, minHeight: 440)
        .onDisappear(perform: disconnect)
    }

    private func connect() {
        let urls = endpoints.split(whereSeparator: \.isWhitespace)
        let relays = urls.compactMap { URL(string: String($0)) }
        guard urls.count == relays.count else { status = "Invalid relay URL"; return }
        rows = []
        status = "Confirming signer and connecting…"
        listener = Task {
            do {
                let opened = try await identity.openRelayChat(daemon: daemon, session: session, relays: relays)
                chat = opened
                await opened.start()
                for await update in opened.updates { handle(update) }
                await identity.stopRelayChat(opened)
            } catch {
                if !Task.isCancelled { status = (error as? LocalizedError)?.errorDescription ?? "Check the pairing and relay configuration." }
            }
            chat = nil; listener = nil; ready = false
        }
    }

    private func disconnect() {
        sender?.cancel()
        listener?.cancel()
        markUncertain()
        status = "Disconnected"; ready = false
    }

    private func send() {
        guard let chat, ready, sender == nil else { return }
        let text = draft
        sender = Task {
            defer { sender = nil }
            do {
                let message = try await chat.send(text)
                update(message) { $0.prompt = text }
                if draft == text { draft = "" }
            } catch {
                if !Task.isCancelled { status = (error as? LocalizedError)?.errorDescription ?? "Message could not be sent." }
            }
        }
    }

    private func update(_ id: String, _ change: (inout Row) -> Void) {
        if let index = rows.firstIndex(where: { $0.id == id }) { change(&rows[index]) }
        else {
            var row = Row(id: id)
            change(&row)
            rows.append(row)
        }
    }

    private func markUncertain() {
        for index in rows.indices where rows[index].run?.terminal != true { rows[index].uncertain = true }
    }

    private func handle(_ update: ChatUpdate) {
        switch update {
        case .ready: ready = true; status = "Loading encrypted history…"
        case .live: status = "Live"
        case .disconnected: markUncertain(); ready = false; status = "Connection lost; reconnecting…"
        case .closed(let reason, let detail):
            markUncertain()
            ready = false
            status = "Relay closed: " + String(reason.prefix(256))
            if let detail = detail?.string { status += " (" + String(detail.prefix(256)) + ")" }
        case .stopped:
            markUncertain()
            if ready || status.hasPrefix("Confirming") { status = "Relay chat stopped" }
            ready = false
        case .publication(let id, let accepted, let reason):
            self.update(id) {
                $0.relay = (accepted ? "Stored by relay (not daemon admission)" : "Relay delivery not confirmed") + ": " + String(reason.prefix(256))
            }
        case .run(let run): self.update(run.message_id) { $0.run = run; $0.uncertain = false }
        }
    }
}
#endif
