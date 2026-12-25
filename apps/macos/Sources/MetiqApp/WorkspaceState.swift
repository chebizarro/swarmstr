import AppKit
import Foundation
import UniformTypeIdentifiers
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
    struct ToolKey: Hashable {
        let turn: String
        let call: String
    }
    struct ToolActivity {
        enum Status: String { case preparing = "Preparing", running = "Running", finished = "Finished", failed = "Failed" }
        let name: String
        let status: Status
        let detail: String?
    }
    private(set) var tools: [ToolKey: ToolActivity] = [:]
    private(set) var toolOrder: [ToolKey] = []
    struct Reasoning {
        let run, turn, text: String
        let truncated: Bool
    }
    private(set) var reasoning: Reasoning?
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
        toolOrder = []
        reasoning = nil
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
            if preview.terminal, reasoning?.run == chat.runID { reasoning = nil }
        case .event_thinking_delta:
            let payload = event.push.payload
            guard context.availability(.feature_reasoning) == .available,
                  context.fence?.generation == event.generation, payload?["session_key"]?.string == session,
                  let run = payload?["run_id"]?.string, let preview = previews[run], !preview.terminal,
                  preview.generation == event.generation, !preview.interrupted,
                  let turn = payload?["turn_id"]?.string, !turn.isEmpty,
                  let delta = payload?["text"]?.string, !delta.isEmpty else { return }
            let previous = reasoning.flatMap { $0.run == run && $0.turn == turn ? $0 : nil }
            guard previous?.truncated != true else { return }
            let prior = previous?.text ?? ""
            let overflow = prior.utf8.count + delta.utf8.count > 32_768
            reasoning = Reasoning(run: run, turn: turn,
                                  text: prior + (overflow ? "\n[Reasoning truncated]" : delta), truncated: overflow)
        case .event_tool_start, .event_tool_progress, .event_tool_result, .event_tool_error:
            let payload = event.push.payload
            guard context.availability(.feature_tool_activity) == .available,
                  context.fence?.generation == event.generation,
                  payload?["session_id"]?.string == session,
                  let turn = payload?["turn_id"]?.string, !turn.isEmpty,
                  let call = payload?["tool_call_id"]?.string, !call.isEmpty,
                  let name = payload?["tool_name"]?.string, !name.isEmpty else { return }
            let key = ToolKey(turn: turn, call: call)
            let existing = tools[key]
            guard existing?.status != .finished, existing?.status != .failed else { return }
            let status: ToolActivity.Status
            let detail: String?
            switch DesktopContract.Event(rawValue: event.push.name) {
            case .event_tool_start: status = .running; detail = existing?.detail
            case .event_tool_progress:
                status = existing?.status ?? .preparing
                detail = payload?["data"]?["message"]?.string ?? existing?.detail
            case .event_tool_result: status = .finished; detail = payload?["result"]?.string
            case .event_tool_error: status = .failed; detail = payload?["error"]?.string
            default: return
            }
            if existing == nil {
                if toolOrder.count == 500 { tools.removeValue(forKey: toolOrder.removeFirst()) }
                toolOrder.append(key)
            }
            tools[key] = ToolActivity(name: name, status: status, detail: detail.map { String($0.prefix(65_536)) })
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
            await context.outboxChanged(explicitSend: true)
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

    func sendAttachment(_ draft: String, fence: Fence) async -> Bool {
        let text = wireTrim(draft)
        guard let context, let session, matches(fence), !sending, !text.isEmpty, canAddressConversation,
              activeSteeringRun == nil, allows(.feature_attachments) else { return false }
        sending = true
        defer { if matches(fence) { sending = false } }
        let feature = DesktopContract.Feature.feature_attachments
        do {
            let capabilities = try await context.surfaceCall(SurfaceRPC(feature, .method_diagnostics_capabilities),
                                                             params: [:], fence: fence.connection)
            guard matches(fence), let policy = capabilities["agentAttachments"],
                  policy["inlineOnly"]?.bool == true, let bytes = policy["maxBytes"]?.integer, bytes > 0,
                  let cap = context.grant?.maxPayload, cap > 1024 else { throw GatewayFailure.unsupported }
            let mimes = Set(policy["mimeTypes"]?.array?.compactMap(\.string) ?? [])
            let allowed = [("image/png", UTType.png), ("image/jpeg", UTType.jpeg)].filter { mimes.contains($0.0) }
            guard !allowed.isEmpty else { throw GatewayFailure.unsupported }
            let panel = NSOpenPanel()
            panel.allowedContentTypes = allowed.map(\.1)
            panel.prompt = "Attach and Send"
            panel.canChooseDirectories = false
            guard await panel.begin() == .OK, let file = panel.url, matches(fence) else { return false }
            let limit = min(Int(clamping: bytes), cap - 1024)
            let data = try await Task.detached {
                let handle = try FileHandle(forReadingFrom: file)
                defer { try? handle.close() }
                guard let data = try handle.read(upToCount: limit + 1), !data.isEmpty, data.count <= limit else {
                    throw GatewayFailure.invalidRequest
                }
                return data
            }.value
            guard matches(fence) else { return false }
            let mime = data.starts(with: [137, 80, 78, 71, 13, 10, 26, 10]) ? "image/png" :
                data.starts(with: [255, 216, 255]) ? "image/jpeg" : ""
            guard mimes.contains(mime) else { throw GatewayFailure.invalidRequest }
            var params: [String: JSONValue] = ["session_id": .string(session), "message": .string(text), "deliver": .bool(false),
                "attachments": .array([.object(["type": .string("image"), "mime_type": .string(mime), "base64": .string(data.base64EncodedString())])])]
            if let conversationAgent { params["agent_id"] = .string(conversationAgent) }
            guard try JSONEncoder().encode(JSONValue.object(params)).count < cap - 512 else { throw GatewayFailure.invalidRequest }
            let reply = try await context.surfaceCall(SurfaceRPC(feature, .method_agent), params: params, fence: fence.connection)
            guard matches(fence), reply["status"]?.string == "accepted", reply["run_id"]?.string != nil else { return false }
            refreshHistory()
            return true
        } catch {
            if matches(fence) { notice = "Attachment not confirmed. Use a PNG or JPEG within the daemon’s limits. The draft was kept." }
            return false
        }
    }

    var activeSteeringRun: String? {
        let active = previews.values.filter { !$0.terminal && !$0.interrupted && $0.generation == context?.fence?.generation }
        if active.count == 1 { return active[0].last?.runID }
        if !active.isEmpty { return nil }
        guard let run = history?.projections["inFlightRun"]?["runId"]?.string, previews[run]?.terminal != true else { return nil }
        return run
    }

    static func steeringReceipt(_ reply: JSONValue, run: String, input: String) throws -> Bool {
        guard reply["runId"]?.string == run, reply["inputId"]?.string == input else { throw GatewayFailure.protocolViolation }
        if reply["status"]?.string == "rejected", ["stale_run", "target_ended"].contains(reply["reason"]?.string ?? "") { return false }
        guard reply["status"]?.string == "accepted", reply["receiptPersisted"]?.bool == true else { throw GatewayFailure.protocolViolation }
        return true
    }

    private var steeringRetry: (session: String, run: String, text: String, key: String)?

    func steer(_ draft: String, run: String, fence: Fence) async -> Bool {
        let text = wireTrim(draft)
        guard let context, let session, matches(fence), !sending, allows(.feature_targeted_steering),
              !text.isEmpty, text.utf8.count <= 16_384 else { return false }
        sending = true
        defer { if matches(fence) { sending = false } }
        let feature = DesktopContract.Feature.feature_targeted_steering
        do {
            _ = try await context.surfaceCall(SurfaceRPC(feature, .method_users_self), params: [:], fence: fence.connection)
            guard matches(fence) else { return false }
            let current = try await context.surfaceCall(SurfaceRPC(feature, .method_sessions_steerTarget),
                params: ["sessionKey": .string(session)], fence: fence.connection)
            guard matches(fence) else { return false }
            guard current["target"]?["runId"]?.string == run,
                  let physical = current["target"]?["sessionId"]?.string, !physical.isEmpty else {
                notice = "Run already finished"; return false
            }
            if steeringRetry?.session != session || steeringRetry?.run != run || steeringRetry?.text != text {
                steeringRetry = (session, run, text, UUID().uuidString)
            }
            guard let key = steeringRetry?.key else { return false }
            let reply = try await context.surfaceCall(SurfaceRPC(feature, .method_sessions_steerActive),
                params: ["sessionKey": .string(session), "sessionId": .string(physical), "runId": .string(run),
                         "message": .string(text), "idempotencyKey": .string(key)], fence: fence.connection)
            guard matches(fence) else { return false }
            let accepted = try Self.steeringReceipt(reply, run: run, input: key)
            steeringRetry = nil
            notice = accepted ? "Steering queued for this run" : "Run already finished"
            return accepted
        } catch {
            if matches(fence) { notice = errorText(error) }
            return false
        }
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
