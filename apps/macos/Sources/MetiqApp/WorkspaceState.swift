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
    private(set) var conversationAgent: String?
    private(set) var epoch = UUID()
    private var historyQuery: DesktopHistoryQuery? { session.flatMap { context?.historyQuery($0) } }
    var history: ChatHistorySnapshot? {
        if historyQuery?.showingSaved == true && !historySaved { return nil }
        return historyQuery?.display
    }
    var historySaved: Bool {
        guard let session else { return false }
        return historyQuery?.showingSaved == true && context?.allowsSavedHistory(session) == true
    }
    var hasOlder: Bool { historyQuery?.history.before != nil }
    func loadOlder() { if let session { context?.loadOlder(session) } }
    private(set) var previews: [String: ChatPreview] = [:]
    private(set) var tools: [String: String] = [:]
    var historyError: String? { historyQuery?.error }
    private(set) var notice: String?
    var readingHistory: Bool { historyQuery?.reading == true }
    private(set) var sending = false
    private var eligibleOffline: Bool { history?.projections["cachePolicy"]?.string == "allowed" }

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
        conversationAgent = nil
        destination = WorkspaceDestination(destination.section)
        resetPresentation()
        context?.attach(self)
    }

    func selectAgent(_ agent: String?) {
        self.agent = agent
    }

    var canAddressConversation: Bool {
        context?.explicitAgentRequired != true || conversationAgent != nil
    }

    func createSession(agent: String, origin: Fence) async throws {
        guard matches(origin), let context else { throw GatewayFailure.closed }
        let key = UUID().uuidString.lowercased()
        let result = try await context.surfaceCall(TenancyRPC.create,
            params: ["key": .string(key), "agentId": .string(agent)], fence: origin.connection)
        guard result["created"]?.bool == true, result["key"]?.string == key else { throw GatewayFailure.protocolViolation }
        context.refresh(.sessions)
        guard matches(origin), !Task.isCancelled else { return }
        navigate(WorkspaceDestination(session: key))
        conversationAgent = agent
    }

    func navigate(_ destination: WorkspaceDestination) {
        guard self.destination != destination else { return }
        self.destination = destination
        conversationAgent = context?.sessions.first { $0.id == session }?.agent
        resetPresentation()
        refreshHistory()
    }

    func close() { bind(nil) }

    private func resetPresentation() {
        epoch = UUID()
        connectionLost(interrupted: false)
    }

    func connectionLost(interrupted: Bool) {
        tools = [:]
        notice = nil
        sending = false
        if interrupted {
            for key in previews.keys { previews[key]?.interrupt() }
        } else { previews = [:] }
    }

    func refreshHistory() {
        guard let context, let session else { return }
        if let generation = context.fence?.generation { previews = previews.filter { $0.value.generation == generation } }
        context.refreshHistory(session, invalidate: true)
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
        guard self.presentation == presentation, canQueue, canAddressConversation, let context,
              let outbox = context.outbox, let session, !wireTrim(draft).isEmpty, !sending else { return false }
        sending = true
        defer { if self.presentation == presentation { sending = false } }
        do {
            _ = try await outbox.enqueue(session: session, text: draft, agent: conversationAgent, cacheAllowed: true)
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
              canAddressConversation, allows(.feature_legacy_composer) else { return false }
        var parameters: [String: JSONValue] = ["session_id": .string(session), "message": .string(text)]
        if let conversationAgent { parameters["agent_id"] = .string(conversationAgent) }
        sending = context.mutate(.method_agent, params: parameters,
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
