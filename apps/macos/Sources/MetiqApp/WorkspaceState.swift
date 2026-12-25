import Foundation
import Observation
import MetiqKit

struct WorkspaceDestination: Hashable {
    enum Resource: Hashable { case session(String) }
    let section: DesktopContract.Route
    let resource: Resource?

    init(_ section: DesktopContract.Route) { self.section = section; resource = nil }
    init(session: String) { section = .route_chat; resource = .session(session) }
}

@MainActor @Observable final class WorkspaceState {
    struct Presentation: Hashable {
        let window, epoch: UUID
        let profile: UUID?
        let destination: WorkspaceDestination
    }
    struct Fence: Hashable {
        let presentation: Presentation
        let connection: DaemonContext.Fence
    }

    let id = UUID()
    private(set) var context: DaemonContext?
    private(set) var destination = WorkspaceDestination(.route_overview)
    private(set) var agent: String?
    private(set) var epoch = UUID()
    private(set) var history: ChatHistorySnapshot?
    private(set) var previews: [String: ChatPreview] = [:]
    private(set) var tools: [String: String] = [:]
    private(set) var historyError: String?
    private(set) var notice: String?
    private(set) var readingHistory = false
    private(set) var sending = false
    private var eligibleOffline = false
    @ObservationIgnored private var historyTask: Task<Void, Never>?
    @ObservationIgnored private var historyDirty = false

    var session: String? {
        if case .session(let key) = destination.resource { return key }
        return nil
    }
    var presentation: Presentation {
        Presentation(window: id, epoch: epoch, profile: context?.profile.id, destination: destination)
    }
    var fence: Fence? {
        context?.fence.map { Fence(presentation: presentation, connection: $0) }
    }
    func matches(_ fence: Fence) -> Bool { self.fence == fence }

    func bind(_ context: DaemonContext?) {
        guard self.context !== context else { return }
        self.context?.detach(self)
        self.context = context
        agent = nil
        destination = WorkspaceDestination(destination.section)
        resetPresentation()
        context?.attach(self)
    }

    func selectAgent(_ agent: String?) {
        guard self.agent != agent else { return }
        self.agent = agent
        destination = WorkspaceDestination(destination.section)
        resetPresentation()
    }

    func navigate(_ destination: WorkspaceDestination) {
        guard self.destination != destination else { return }
        self.destination = destination
        resetPresentation()
        refreshHistory()
    }

    func close() { bind(nil) }

    private func resetPresentation() {
        epoch = UUID()
        eligibleOffline = false
        connectionLost(interrupted: false)
    }

    func connectionLost(interrupted: Bool) {
        if !interrupted { eligibleOffline = false }
        historyTask?.cancel()
        historyTask = nil
        readingHistory = false
        historyDirty = false
        history = nil
        historyError = nil
        tools = [:]
        notice = nil
        sending = false
        if interrupted {
            for key in previews.keys { previews[key]?.interrupt() }
        } else { previews = [:] }
    }

    func refreshHistory() {
        guard let context, let session, let fence,
              context.availability(.feature_history) == .available else { previews = [:]; return }
        if readingHistory { historyDirty = true; return }
        readingHistory = true
        historyTask = context.launch { [weak self] in
            while let self, matches(fence), !Task.isCancelled {
                historyDirty = false
                do {
                    let result = try await context.history(session: session, previous: history, fence: fence.connection)
                    guard matches(fence), !Task.isCancelled else { return }
                    if !historyDirty {
                        history = result
                        eligibleOffline = result.projections["cachePolicy"]?.string == "allowed"
                        previews = previews.filter { $0.value.generation == fence.connection.generation }
                        historyError = nil
                    }
                } catch {
                    guard matches(fence), !Task.isCancelled else { return }
                    historyError = errorText(error)
                }
                if !historyDirty { readingHistory = false; historyTask = nil; return }
            }
        }
    }

    func receive(_ event: GatewayEvent) {
        guard let context, let session else { return }
        switch DesktopContract.Event(rawValue: event.push.name) {
        case .event_chat:
            guard context.availability(.feature_history) == .available,
                  let chat = try? ChatEvent(event.push), chat.sessionKey == session else { return }
            var preview = previews[chat.runID].flatMap { $0.generation == event.generation ? $0 : nil }
                ?? ChatPreview(generation: event.generation)
            guard (try? preview.apply(event)) == true else { return }
            previews[chat.runID] = preview
            if preview.terminal { refreshHistory(); context.refresh(.sessions) }
        case .event_tool_start, .event_tool_result:
            let payload = event.push.payload
            guard payload?["session_id"]?.string == session, let id = payload?["tool_call_id"]?.string,
                  let name = payload?["tool_name"]?.string else { return }
            let state = event.push.name == DesktopContract.Event.event_tool_start.rawValue ? "Running" : (payload?["error"] != nil ? "Failed" : "Finished")
            tools[id] = "\(name) — \(state)"
        default: break
        }
    }

    func showNotice(_ message: String?) { notice = message }

    func allows(_ feature: DesktopContract.Feature) -> Bool { context?.availability(feature) == .available }

    var usesOutbox: Bool { context?.durableComposer == true && eligibleOffline }
    var canQueue: Bool {
        usesOutbox && context?.outbox != nil
    }

    func enqueue(_ draft: String, presentation: Presentation) async -> Bool {
        guard self.presentation == presentation, canQueue, let context,
              let outbox = context.outbox, let session, !wireTrim(draft).isEmpty, !sending else { return false }
        sending = true
        defer { if self.presentation == presentation { sending = false } }
        do {
            _ = try await outbox.enqueue(session: session, text: draft, agent: agent, cacheAllowed: true)
            await context.outboxChanged()
            return self.presentation == presentation
        } catch {
            if self.presentation == presentation { notice = "Could not save the message. Your draft was kept." }
            return false
        }
    }

    @discardableResult func send(_ draft: String, fence: Fence?) -> Bool {
        let text = wireTrim(draft)
        guard !usesOutbox, let context, let session, let fence, matches(fence), !text.isEmpty, !sending,
              allows(.feature_legacy_composer) else { return false }
        sending = context.mutate(.method_agent, params: ["session_id": .string(session), "message": .string(text)],
                                 key: "send/" + session, window: self, fence: fence,
                                 settled: { context.refresh(.sessions) }) { window, message in
            window.sending = false
            window.notice = message
            window.refreshHistory()
        }
        return sending
    }

    func abort(fence: Fence?) {
        guard let context, let session, let fence, matches(fence), allows(.feature_stop) else { return }
        _ = context.mutate(.method_chat_abort, params: ["session_id": .string(session)], key: "abort/" + session,
                           window: self, fence: fence, completion: { window, message in
            window.notice = message
            window.refreshHistory()
        })
    }
}
