import Foundation
import Observation
import MetiqKit

protocol OperatorConnection: AnyObject, Sendable {
    var generation: UUID { get }
    var grant: GatewayGrant { get }
    var pairedDeviceID: String? { get }
    func subscribe(_ names: [String], buffer: Int) async throws -> AsyncThrowingStream<GatewayEvent, any Error>
    func chatHistory(session: String, previous: ChatHistorySnapshot?) async throws -> ChatHistory
    func call(_ method: String, params: JSONValue?) async throws -> JSONValue?
    func close() async
}
extension OperatorConnection { var pairedDeviceID: String? { nil } }
extension GatewayConnection: OperatorConnection {}

@MainActor @Observable final class DaemonContext {
    typealias Dial = @Sendable (NativeProfile) async throws -> any OperatorConnection
    typealias Delay = @Sendable (Duration) async throws -> Void
    enum Phase: String {
        case loading = "Connecting…", disconnected = "Disconnected", reconnecting = "Reconnecting…"
        case connected = "Connected", denied = "Permission Denied", unsupported = "Unsupported Daemon or Transport"
        case locked = "Keychain Unavailable", pairing = "Pairing…", quitting = "Quitting…"
    }
    struct Fence: Hashable {
        let profile: UUID
        let owner: ObjectIdentifier
        let generation: UUID
    }
    struct Session: Identifiable {
        let id: String
        let title: String
        var agent: String? = nil
    }
    var explicitAgentRequired: Bool { availability(.feature_agents_read) == .available }

    enum Read: Hashable { case sessions, approvals, questions, channels, memberships, senders, devices, nodes }

    let profile: NativeProfile
    let cache: DesktopStorageLifecycle?
    let terminal: TerminalWorkspace
    let talk: TalkMode
    private let connect: Dial
    private let delay: Delay
    private(set) var node = NodeCoordinator()
    private(set) var phase: Phase = .disconnected
    private(set) var notice: String?
    private(set) var grant: GatewayGrant?
    private(set) var sessions: [Session] = []
    private(set) var sessionsSaved = false
    private var savedSessions: [Session]?
    private var historyQueries: [String: DesktopHistoryQuery] = [:]
    private(set) var mcpApps: [McpAppReference] = []
    @ObservationIgnored weak var integration: OSIntegration?
    private var activeRuns: [String: String] = [:]
    var hasActiveRuns: Bool { !activeRuns.isEmpty }
    @ObservationIgnored private var previousApprovals: Set<String>?
    private(set) var approvals: [Approval] = []
    private(set) var questions: [QuestionRequest] = []
    private(set) var connectionReads: [Read: JSONValue] = [:]
    private(set) var reading: Set<Read> = []
    let memorySync = MemorySyncCeremony()
    private(set) var configRevision = 0
    private(set) var inboxRevision = 0
    var configRestartPending = false
    private var restartPause: UUID?
    private var restartPaused: Bool { restartPause != nil }
    @ObservationIgnored private var outboxWork: Task<Void, Never>?
    var taskVisualOrder = TaskVisualOrder()
    private(set) var taskRevision = 0
    private(set) var subagentRevision = 0
    private(set) var boardRevision = 0
    private(set) var memoryRevision = 0
    private(set) var canvasRevision = 0
    private(set) var suggestionRevision = 0
    private(set) var cronRevision = 0
    private(set) var healthRevision = 0
    private(set) var readErrors: [Read: String] = [:]
    @ObservationIgnored private var owner: (any OperatorConnection)?
    @ObservationIgnored private var driver: Task<Void, Never>?
    @ObservationIgnored private var drain: Task<[String], Never>?
    @ObservationIgnored private var retry: Task<Void, any Error>?
    @ObservationIgnored private var networkRevision = UUID()
    @ObservationIgnored private var work: [UUID: Task<Void, Never>] = [:]
    @ObservationIgnored private var dirty: Set<Read> = []
    @ObservationIgnored private var readRevision: [Read: UUID] = [:]
    @ObservationIgnored private var pendingWrites: Set<String> = []
    @ObservationIgnored private var windows: [UUID: WeakWindow] = [:]
    private var quitting = false
    private(set) var outboxRows: [DesktopOutbox.Row] = []
    private(set) var durableComposer = false
    private(set) var sessionsReconciled = false
    @ObservationIgnored private var outboxRunning = false
    @ObservationIgnored private var outboxDirty = false
    @ObservationIgnored private var outboxReconcile = false

    static func usesOutbox(storageEnabled: Bool, methods: [String]) -> Bool {
        storageEnabled && methods.contains("chat.submit") && methods.contains("chat.submitStatus")
    }

    var outbox: DesktopOutbox? { cache?.outbox }

    func outboxChanged(explicitSend: Bool = false) async {
        guard let outbox, let rows = try? await outbox.rows(), self.outbox === outbox else { return }
        outboxRows = rows
        refreshOutbox(explicitSend: explicitSend)
    }

    var navigationOnly = false

    func refreshOutbox(reconcile: Bool = false, explicitSend: Bool = false) {
        guard (!navigationOnly || explicitSend), !restartPaused, durableComposer, sessionsReconciled, let outbox, let owner, let fence, let device = owner.pairedDeviceID else { return }
        outboxDirty = true
        outboxReconcile = outboxReconcile || reconcile
        if outboxRunning { return }
        outboxRunning = true
        let binding = DesktopCacheNamespace(profile: profile.id, credential: profile.credentialRef,
                                             device: device, role: owner.grant.role.rawValue)
        outboxWork = Task { [self] in
            defer { outboxRunning = false; outboxWork = nil }
            while outboxDirty, !restartPaused, self.fence == fence, !Task.isCancelled {
                outboxDirty = false
                let reconcile = outboxReconcile
                outboxReconcile = false
                do {
                    let rows = try await outbox.rows()
                    guard self.fence == fence else { return }
                    outboxRows = rows
                    var idle: Set<String> = []
                    for session in try await outbox.trackedSessions() {
                        guard self.fence == fence else { return }
                        guard let history = try? await owner.call("chat.history", params: .object(["sessionKey": .string(session)])),
                              history["cachePolicy"]?.string == "allowed" else { continue }
                        guard self.fence == fence else { return }
                        try await outbox.reconcileTranscript(session: session, history: history)
                        if history["inFlightRun"]?.object == nil { idle.insert(session) }
                    }
                    guard self.fence == fence else { return }
                    try await outbox.drain(for: binding, idleSessions: idle, reconcile: reconcile) { method, params in
                        guard !Task.isCancelled, await self.mayDrainOutbox(fence) else { return .frameNotWritten }
                        return .result(try await owner.call(method.rawValue, params: .object(params)))
                    }
                    let updated = try await outbox.rows()
                    guard self.fence == fence else { return }
                    outboxRows = updated
                } catch {
                    guard self.fence == fence else { return }
                    notice = "The outbox could not be updated. Existing messages were not replayed."
                }
            }
        }
    }

    private func mayDrainOutbox(_ origin: Fence) -> Bool { !restartPaused && fence == origin }

    func restartPreflight(fence origin: Fence, id: UUID) async throws -> String {
        guard fence == origin, !restartPaused else { throw GatewayFailure.closed }
        return try await SettingsRestartBarrier.preflight(pause: { restartPause = id },
                                                           resume: { cancelRestart(fence: origin, id: id) }) {
            let reply = try await surfaceCall(SettingsRPC.preflight, params: [:], fence: origin)
            try Task.checkCancellation()
            guard fence == origin, restartPause == id else { throw GatewayFailure.closed }
            guard reply["ok"]?.bool == true, let runs = reply["inFlightRuns"]?.integer,
                  let sessions = reply["activeSessions"]?.integer else { throw GatewayFailure.protocolViolation }
            return "In-flight runs: \(runs). Active sessions: \(sessions). The outbox is paused."
        }
    }

    func cancelRestart(fence origin: Fence, id: UUID) {
        guard fence == origin, restartPause == id else { return }
        restartPause = nil
        refreshOutbox(reconcile: true)
    }

    func restartAfterPreflight(fence origin: Fence, id: UUID) async throws {
        guard fence == origin, restartPause == id else { throw GatewayFailure.closed }
        await outboxWork?.value
        guard fence == origin, restartPause == id, !Task.isCancelled else {
            cancelRestart(fence: origin, id: id)
            throw GatewayFailure.closed
        }
        do {
            let reply = try await surfaceCall(SettingsRPC.restart, params: [:], fence: origin)
            guard reply["scheduled"]?.bool == true else { throw GatewayFailure.indeterminate }
            configRestartPending = false
        } catch {
            // A lost reply may mean the daemon is about to restart. Keep delivery paused.
            if error is GatewayRejection || (error as? GatewayFailure) == .permissionDenied ||
                (error as? GatewayFailure) == .unsupported {
                cancelRestart(fence: origin, id: id)
            }
            throw error
        }
    }

    private struct WeakWindow { weak var value: WorkspaceState? }

    init(profile: NativeProfile, delay: @escaping Delay, connect: @escaping Dial,
         cache: DesktopStorageLifecycle? = nil) {
        self.profile = profile
        self.cache = cache
        self.talk = TalkMode(profile: profile, dial: connect)
        self.terminal = TerminalWorkspace(profile: profile, dial: connect, delay: delay)
        self.delay = delay
        self.connect = connect
    }

    var fence: Fence? {
        guard let owner, grant != nil, phase == .connected else { return nil }
        return Fence(profile: profile.id, owner: ObjectIdentifier(owner), generation: owner.generation)
    }

    func availability(_ feature: DesktopContract.Feature) -> FeatureAvailability {
        FeatureAvailability(feature, grant: grant)
    }

    func attach(_ window: WorkspaceState) {
        windows = windows.filter { $0.value.value != nil }
        windows[window.id] = WeakWindow(value: window)
    }

    func detach(_ window: WorkspaceState) { windows[window.id] = nil }

    func start() {
        guard !quitting, driver == nil else { return }
        phase = .loading
        notice = nil
        let previous = drain
        driver = Task { [weak self] in
            _ = await previous?.value
            guard let self, !Task.isCancelled else { return }
            self.drain = nil
            await self.restoreSnapshots()
            await self.run()
            if !Task.isCancelled, self.drain == nil { self.driver = nil }
        }
    }

    func networkChanged() {
        networkRevision = UUID()
        retry?.cancel()
    }

    private func run() async {
        var backoff: Duration = .milliseconds(250)
        var observedNetwork = networkRevision
        while !Task.isCancelled, drain == nil {
            var end: any Error = GatewayFailure.closed
            do {
                let connection = try await connect(profile)
                if Task.isCancelled || drain != nil { await connection.close(); return }
                do {
                    // One subscription; derive its event set from the implemented
                    // projections' generated rules, not from window focus.
                    try connection.grant.require(DesktopContract.Method.method_events_subscribe.rawValue)
                    let features: [DesktopContract.Feature] = [
                        .feature_sessions, .feature_history, .feature_legacy_composer,
                        .feature_tool_activity, .feature_reasoning, .feature_approvals_read, .feature_questions_read,
                        .feature_plugin_approvals, .feature_operator_input, .feature_mcp_app_read,
                        .feature_channels_live_status, .feature_sender_pairing, .feature_device_management, .feature_node_management,
                        .feature_routine_read, .feature_daemon_health, .feature_typed_settings_read,
                        .feature_task_read, .feature_task_suggestions, .feature_board_read, .feature_plan_read, .feature_subagent_read,
                        .feature_canvas_read, .feature_canvas_delete_refresh, .feature_memory_live_refresh
                    ]
                    var names = Set(features.filter { FeatureAvailability($0, grant: connection.grant) == .available }
                        .flatMap { DesktopContract.features[$0]?.events ?? [] }.map(\.rawValue))
                    if Self.syncPairingAllowed(connection.grant) { names.insert(DesktopContract.Event.event_memory_sync_pairing.rawValue) }
                    guard !names.isEmpty else { throw GatewayFailure.unsupported }
                    let stream = try await connection.subscribe(names.sorted(), buffer: 32)
                    try Task.checkCancellation()
                    guard drain == nil else { await connection.close(); return }
                    if connection.pairedDeviceID != cache?.device || connection.grant.role != .operator {
                        savedSessions = nil; sessions = []; sessionsSaved = false; historyQueries = [:]; outboxRows = []
                    }
                    if let cache, let device = connection.pairedDeviceID {
                        do { try await cache.authenticate(device: device, role: connection.grant.role) }
                        catch is CancellationError { throw CancellationError() }
                        catch { notice = "Offline storage is unavailable. Existing data was not reset." }
                    }
                    try Task.checkCancellation()
                    historyQueries = historyQueries.mapValues { DesktopHistoryQuery(saved: $0.saved) }
                    owner = connection
                    grant = connection.grant
                    durableComposer = Self.usesOutbox(storageEnabled: cache?.enabled == true, methods: connection.grant.methods)
                    pendingReviewPrompted = false
                    phase = .connected
                    backoff = .milliseconds(250)
                    observedNetwork = networkRevision
                    for read in [Read.sessions, .approvals, .questions, .channels, .memberships, .senders, .devices, .nodes] { refresh(read) }
                    windows.values.forEach { $0.value?.refreshHistory() }
                    for try await event in stream {
                        guard !Task.isCancelled, let fence, fence.owner == ObjectIdentifier(connection),
                              fence.generation == event.generation else { continue }
                        receive(event)
                    }
                } catch { end = error }
                if drain == nil {
                    invalidate(interrupted: isTransient(end))
                    owner = nil
                    phase = isTransient(end) ? .reconnecting : errorPhase(end)
                    await connection.close()
                    for job in Array(work.values) { await job.value }
                    await outboxWork?.value
                } else {
                    // The drain owns node-before-operator ordering. A connection
                    // that never became the owner still belongs to this driver.
                    if owner !== connection { await connection.close() }
                }
            } catch { end = error }
            guard !Task.isCancelled, drain == nil else { return }
            notice = errorText(end)
            guard isTransient(end) else {
                if errorPhase(end) == .denied { try? await cache?.purge() }
                invalidate(interrupted: false)
                phase = errorPhase(end)
                return
            }
            phase = .reconnecting
            if observedNetwork != networkRevision {
                backoff = .milliseconds(250)
                observedNetwork = networkRevision
                continue
            }
            let wait = backoff
            let timer = Task { [delay] in try await delay(wait) }
            retry = timer
            _ = await timer.result
            retry = nil
            if observedNetwork != networkRevision {
                observedNetwork = networkRevision
                backoff = .milliseconds(250)
            } else {
                backoff = min(backoff * 2, .seconds(8))
            }
        }
    }

    private func isTransient(_ error: any Error) -> Bool {
        let failure = error as? GatewayFailure
        return failure == .transport || failure == .deadline || failure == .overflow
    }

    private func invalidate(interrupted: Bool) {
        memorySync.finish("Connection lost. Check the destination before trying again.")
        memorySync.fence = nil
        sessionsReconciled = false
        restartPause = nil
        grant = nil
        mcpApps = []
        outboxWork?.cancel()
        for task in work.values { task.cancel() }
        reading = []; dirty = []; readRevision = [:]; pendingWrites = []
        if !interrupted { savedSessions = nil; historyQueries = [:]; outboxRows = []; durableComposer = false }
        else { historyQueries = historyQueries.mapValues { DesktopHistoryQuery(saved: $0.saved) } }
        sessions = savedSessions ?? []; sessionsSaved = savedSessions != nil
        activeRuns.removeAll(); previousApprovals = nil
        approvals = []; questions = []; readErrors = [:]; connectionReads = [:]
        windows.values.forEach { $0.value?.connectionLost(interrupted: interrupted) }
    }

    func stop(quitting: Bool = false) -> Task<[String], Never> {
        self.quitting = self.quitting || quitting
        phase = self.quitting ? .quitting : .disconnected
        notice = nil
        invalidate(interrupted: !self.quitting)
        if let drain {
            // A start queued behind this drain has no socket to preserve.
            let queued = driver
            queued?.cancel()
            driver = nil
            if queued == nil { return drain }
            let joined = Task {
                let failures = await drain.value
                await queued?.value
                return failures
            }
            self.drain = joined
            return joined
        }
        let running = driver
        driver = nil
        let drain = Task {
            talk.stop()
            await terminal.stop()
            let failures = await node.shutdown()
            running?.cancel()
            retry?.cancel()
            await owner?.close()
            await running?.value
            for job in Array(work.values) { await job.value }
            await outboxWork?.value
            owner = nil
            if quitting { try? await cache?.close() }
            node = NodeCoordinator()
            return failures
        }
        self.drain = drain
        return drain
    }

    func refresh(_ read: Read) {
        guard let owner, let fence else { return }
        let feature: DesktopContract.Feature
        switch read {
        case .sessions: feature = .feature_sessions
        case .approvals: feature = .feature_approvals_read
        case .questions: feature = .feature_questions_read
        case .channels: feature = availability(.feature_channels_live_status) == .available ? .feature_channels_live_status : .feature_channels_read
        case .memberships: feature = .feature_channels_read
        case .senders: feature = .feature_sender_pairing
        case .devices: feature = .feature_device_management
        case .nodes: feature = .feature_node_management
        }
        guard availability(feature) == .available else { return }
        readRevision[read] = UUID()
        if read == .approvals { approvals = [] }
        if read == .questions { questions = [] }
        if reading.contains(read) { dirty.insert(read); return }
        reading.insert(read)
        launch { [self] in
            repeat {
                dirty.remove(read)
                do {
                    let apply = try await fetch(read, connection: owner)
                    guard self.fence == fence, !Task.isCancelled else { return }
                    if !dirty.contains(read) {
                        readErrors[read] = nil
                        apply(self)
                    }
                } catch {
                    guard self.fence == fence, !Task.isCancelled else { return }
                    readErrors[read] = errorText(error)
                }
            } while dirty.contains(read)
            reading.remove(read)
        }
    }

    private static func sessionRows(_ rows: [JSONValue]) -> [Session] {
        var seen = Set<String>()
        return rows.compactMap { row in
            guard let key = row["key"]?.string, !key.isEmpty, seen.insert(key).inserted else { return nil }
            return Session(id: key, title: row["label"]?.string ?? row["displayName"]?.string ?? key,
                           agent: row["agentId"]?.string.flatMap { $0.isEmpty ? nil : $0 })
        }
    }

    private func restoreSnapshots() async {
        guard let cache, cache.enabled else { return }
        do {
            try await cache.reopenSaved()
            try Task.checkCancellation()
            pendingEditRevision += 1
            if let rows = try await cache.saved(.sessions)?.array {
                let restored = Self.sessionRows(rows)
                savedSessions = restored; sessions = restored; sessionsSaved = true
                durableComposer = cache.outbox != nil
                windows.values.forEach { $0.value?.refreshHistory() }
            }
            outboxRows = try await cache.outbox?.rows() ?? []
        } catch { /* Missing or locked cache is not an empty authoritative snapshot. */ }
    }

    private func fetch(_ read: Read, connection: any OperatorConnection) async throws -> (DaemonContext) -> Void {
        try Task.checkCancellation()
        switch read {
        case .sessions:
            let payload = try await connection.call(DesktopContract.Method.method_sessions_list.rawValue,
                                                    params: .object(["limit": .integer(100)]))
            guard let rows = payload?["sessions"]?.array else { throw GatewayFailure.protocolViolation }
            let result = Self.sessionRows(rows)
            var saved: [Session]?
            if let cache, cache.enabled, let device = connection.pairedDeviceID, device == cache.device {
                let allowed = Self.sessionRows(rows.filter { $0["cachePolicy"]?.string == "allowed" }.prefix(100).map { $0 })
                let projection: JSONValue = .array(allowed.map { row in
                    var fields: [String: JSONValue] = ["key": .string(row.id), "label": .string(row.title)]
                    if let agent = row.agent { fields["agentId"] = .string(agent) }
                    return .object(fields)
                })
                do { try await cache.save(.sessions, projection: projection); saved = allowed } catch { }
            }
            return {
                $0.savedSessions = saved; $0.sessionsSaved = false
                $0.sessions = result; $0.sessionsReconciled = true; $0.refreshOutbox(reconcile: true)
            }
        case .approvals:
            let payload = try await connection.call(DesktopContract.Method.method_exec_approval_list.rawValue, params: .object([:]))
            guard let rows = payload?.array else { throw GatewayFailure.protocolViolation }
            let result = unique(rows.compactMap(Approval.init))
            return {
                $0.approvals = result
                let ids = Set(result.map(\.id))
                if let old = $0.previousApprovals, !ids.subtracting(old).isEmpty,
                   let route = NotificationRoute(profile: $0.profile.id, section: .inbox) {
                    $0.integration?.notify(route)
                }
                $0.previousApprovals = ids
            }
        case .questions:
            let payload = try await connection.call(DesktopContract.Method.method_question_list.rawValue, params: .object([:]))
            guard let rows = payload?["questions"]?.array else { throw GatewayFailure.protocolViolation }
            let result = unique(rows.compactMap(QuestionRequest.init))
            return { $0.questions = result }
        case .channels, .memberships, .senders, .devices, .nodes:
            guard let method = ConnectionsContract.reads[read],
                  let payload = try await connection.call(method.rawValue, params: .object([:])),
                  payload.object != nil else { throw GatewayFailure.protocolViolation }
            return { $0.connectionReads[read] = payload }
        }
    }

    func invalidateInbox() { inboxRevision += 1 }

    private func receive(_ event: GatewayEvent) {
        let name = DesktopContract.Event(rawValue: event.push.name)
        if let read = ConnectionsContract.invalidatedRead(name) { refresh(read); return }
        switch name {
        case .event_memory_sync_pairing:
            if let fence, memorySync.fence == fence, let payload = event.push.payload { memorySync.receive(payload) }
        case .event_config_updated: configRevision += 1
        case .event_task:
            if event.push.payload?["kind"]?.string == "subagent" { subagentRevision += 1 }
            else { taskRevision += 1 }
        case .event_board_changed: boardRevision += 1
        case .event_memory_changed: memoryRevision += 1
        case .event_canvas_update, .event_canvas_deleted: canvasRevision += 1
        case .event_task_suggestion: suggestionRevision += 1
        case .event_cron_tick, .event_cron_result: cronRevision += 1
        case .event_health, .event_shutdown: healthRevision += 1
        case .event_sessions_changed:
            refresh(.sessions)
            for session in Set(windows.values.compactMap { $0.value?.session }) { refreshHistory(session, invalidate: true) }
        case .event_mcp_app_viewCreated:
            if availability(.feature_mcp_app_read) == .available,
               let app = event.push.payload.flatMap(McpAppReference.init), !mcpApps.contains(where: { $0.id == app.id }) {
                mcpApps = Array((mcpApps.filter { $0.expiresAt > .now } + [app]).suffix(256))
            }
        case .event_exec_approval_requested, .event_exec_approval_resolved: refresh(.approvals)
        case .event_question_requested, .event_question_resolved: refresh(.questions)
        case .event_plugin_approval_requested, .event_plugin_approval_resolved,
             .event_operator_input_requested, .event_operator_input_resolved: invalidateInbox()
        case .event_chat, .event_tool_start, .event_tool_progress, .event_tool_result, .event_tool_error, .event_thinking_delta:
            if let chat = try? ChatEvent(event.push), availability(.feature_history) == .available {
                if [.final, .error, .aborted].contains(chat.state) {
                    if activeRuns.removeValue(forKey: chat.runID) == chat.sessionKey, chat.state == .final,
                       let route = NotificationRoute(profile: profile.id, section: .session, session: chat.sessionKey) {
                        integration?.notify(route)
                    }
                } else if activeRuns.count < 128 { activeRuns[chat.runID] = chat.sessionKey }
            }
            if let chat = try? ChatEvent(event.push), [.final, .error, .aborted].contains(chat.state) {
                refreshOutbox()
                refresh(.sessions)
                if windows.values.contains(where: { $0.value?.session == chat.sessionKey }) {
                    refreshHistory(chat.sessionKey, invalidate: true)
                }
            }
            windows.values.forEach { $0.value?.receive(event) }
        default: break
        }
    }

    func connectionAction(_ action: ConnectionsContract.Action, fence: Fence,
                          confirmed: Bool) async throws -> JSONValue? {
        guard self.fence == fence, let owner,
              DesktopContract.features[action.feature]?.methods.contains(action.method) == true,
              availability(action.feature) == .available else { throw GatewayFailure.unsupported }
        try action.requireConfirmation(confirmed)
        defer {
            if self.fence == fence, let read = action.refresh { refresh(read) }
        }
        let result = try await owner.call(action.method.rawValue, params: .object(action.params))
        guard self.fence == fence, !Task.isCancelled else { throw GatewayFailure.closed }
        return result
    }

    var pendingEditRevision = 0
    private var pendingReviewPrompted = false

    func claimPendingReview(fence: Fence, hasRows: Bool) -> Bool {
        guard self.fence == fence, hasRows, !pendingReviewPrompted else { return false }
        pendingReviewPrompted = true
        return true
    }

    var pendingEditsForReview: DesktopPendingEdits? {
        guard let device = owner?.pairedDeviceID, device == cache?.device,
              grant?.role == .operator else { return nil }
        return pendingEdits
    }

    var pendingEdits: DesktopPendingEdits? {
        _ = pendingEditRevision
        return cache?.enabled == true ? cache?.pendingEdits : nil
    }

    func pendingEditApplied(_ target: DesktopPendingEdits.Target) {
        if target == .config { configRevision += 1 }
        else { taskRevision += 1 }
    }

    func pendingEditRPC(_ method: String, params: JSONValue, fence: Fence) async throws -> JSONValue? {
        let rpc: SurfaceRPC
        switch method {
        case "config.desktopSchema": rpc = SettingsRPC.schema
        case "config.desktopGet": rpc = SettingsRPC.read
        case "config.desktopPatch": rpc = SettingsRPC.patch
        case "tasks.get": rpc = TaskRPC.detail
        case "tasks.update": rpc = TaskRPC.update
        default: throw GatewayFailure.unsupported
        }
        try Task.checkCancellation()
        return try await surfaceCall(rpc, params: params.object ?? [:], fence: fence, preserveRejection: true)
    }

    func workspaceAgents() async -> [String] {
        guard let owner, let fence else {
            let saved = try? await cache?.saved(.agents)
            return saved?.array?.compactMap(\.string) ?? []
        }
        let result = try? await owner.call(DesktopContract.Method.method_agents_list.rawValue, params: .object([:]))
        guard self.fence == fence, let agents = result?["agents"]?.array else { return [] }
        let ids = Set(agents.compactMap { $0["agent_id"]?.string }).sorted()
        try? await cache?.save(.agents, projection: .array(ids.map(JSONValue.string)))
        return ids
    }

    func surfaceCall(_ rpc: SurfaceRPC, params: [String: JSONValue], fence: Fence, preserveRejection: Bool = false) async throws -> JSONValue {
        guard self.fence == fence, let owner else { throw GatewayFailure.closed }
        let reply = try await rpc.call(params: params, grant: grant,
                                      minimum: DesktopContract.features[rpc.feature]?.minimumDaemonBuild, preserveRejection: preserveRejection) {
            try await owner.call($0, params: $1)
        }
        guard self.fence == fence else { throw GatewayFailure.closed }
        return reply
    }

    private static func syncPairingAllowed(_ grant: GatewayGrant) -> Bool {
        guard let rule = DesktopContract.features[.feature_memory_sync_pairing] else { return false }
        return rule.events.allSatisfy { grant.events.contains($0.rawValue) } &&
            rule.methods.allSatisfy { (try? grant.require($0.rawValue)) != nil }
    }

    var syncPairingAllowed: Bool { fence != nil && grant.map(Self.syncPairingAllowed) == true }

    func syncAllows(_ method: DesktopContract.Method) -> Bool {
        fence != nil && grant.map { (try? $0.require(method.rawValue)) != nil } == true
    }

    func syncCall(_ method: DesktopContract.Method, _ params: [String: JSONValue], fence: Fence) async throws -> JSONValue {
        guard self.fence == fence, let owner, syncAllows(method) else { throw GatewayFailure.closed }
        let result = try await owner.call(method.rawValue, params: .object(params))
        guard self.fence == fence, let result else { throw GatewayFailure.closed }
        return result
    }

    // These methods have independent hello grants and no release-build floor.
    func memoryAllows(_ method: DesktopContract.Method) -> Bool {
        fence != nil && MemoryData.methods.contains(method) &&
            grant.map { (try? $0.require(method.rawValue)) != nil } == true
    }

    func memoryCall(_ method: DesktopContract.Method, _ params: [String: JSONValue],
                    fence: Fence) async throws -> JSONValue {
        try Task.checkCancellation()
        guard self.fence == fence, let owner else { throw GatewayFailure.closed }
        guard memoryAllows(method) else { throw GatewayFailure.permissionDenied }
        let reply = try await owner.call(method.rawValue, params: .object(params))
        try Task.checkCancellation()
        guard self.fence == fence else { throw GatewayFailure.closed }
        guard let reply else { throw GatewayFailure.protocolViolation }
        return reply
    }

    func runRoutine(_ id: String, fence: Fence) async throws {
        let key = "cron/" + id
        guard self.fence == fence, pendingWrites.insert(key).inserted else { throw GatewayFailure.closed }
        defer { if self.fence == fence { pendingWrites.remove(key) } }
        let result = try await surfaceCall(RoutineData.run, params: ["id": .string(id)], fence: fence)
        guard result["ok"]?.bool == true, result["run"]?["job_id"]?.string == id else {
            throw GatewayFailure.indeterminate
        }
    }

    func historyQuery(_ session: String) -> DesktopHistoryQuery? { historyQueries[session] }

    func allowsSavedHistory(_ session: String) -> Bool {
        cache?.enabled == true && savedSessions?.contains(where: { $0.id == session }) == true &&
            (phase != .connected || availability(.feature_history) == .available)
    }

    func refreshHistory(_ session: String, invalidate: Bool = false) {
        let live = availability(.feature_history) == .available ? owner : nil
        let allowSaved = allowsSavedHistory(session)
        guard live != nil || allowSaved else { return }
        let query = historyQueries[session] ?? DesktopHistoryQuery()
        if historyQueries[session] == nil { historyQueries[session] = query }
        query.refresh(session: session, context: self, owner: live, invalidate: invalidate, allowSaved: allowSaved)
    }

    func loadOlder(_ session: String) {
        guard availability(.feature_history) == .available, let owner else { return }
        historyQueries[session]?.loadOlder(session: session, context: self, owner: owner)
    }

    func decide(_ row: Approval, decision: String, window: WorkspaceState, fence: WorkspaceState.Fence) {
        let revision = readRevision[.approvals]
        guard window.matches(fence), availability(.feature_approvals_decide) == .available,
              approvals.contains(row), row.decisions.contains(decision), row.expires > nowMS() else { return }
        _ = mutate(.method_exec_approval_resolve, params: ["id": .string(row.id), "decision": .string(decision)],
                   key: "a/" + row.id, window: window, fence: fence, validate: { [self] in
                       guard readRevision[.approvals] == revision, approvals.contains(row), row.expires > nowMS() else {
                           refresh(.approvals)
                           return false
                       }
                       approvals.removeAll { $0.id == row.id }
                       return true
                   }, settled: { [self] in refresh(.approvals) }, completion: { $0.showNotice($1) })
    }

    func answer(_ row: QuestionRequest, answers: [String: [String]], window: WorkspaceState, fence: WorkspaceState.Fence) {
        let revision = readRevision[.questions]
        guard window.matches(fence), availability(.feature_questions_answer) == .available,
              questions.contains(row), row.expires > nowMS(), row.session == nil || row.session == window.session,
              row.accepts(answers) else { return }
        let data: JSONValue = .object(answers.mapValues { .array($0.map(JSONValue.string)) })
        _ = mutate(.method_question_resolve, params: ["id": .string(row.id), "answers": .object(["answers": data])],
                   key: "q/" + row.id, window: window, fence: fence, validate: { [self] in
                       guard readRevision[.questions] == revision, questions.contains(row), row.expires > nowMS() else {
                           refresh(.questions)
                           return false
                       }
                       questions.removeAll { $0.id == row.id }
                       return true
                   }, settled: { [self] in refresh(.questions) }, completion: { $0.showNotice($1) })
    }

    func mutate(_ method: DesktopContract.Method, params: [String: JSONValue], key: String,
                window: WorkspaceState, fence: WorkspaceState.Fence, validate: @escaping () -> Bool = { true },
                settled: @escaping () -> Void = {}, completion: @escaping (WorkspaceState, String?) -> Void = { _, _ in }) -> Bool {
        guard self.fence == fence.connection, window.matches(fence), let owner,
              pendingWrites.insert(key).inserted else { return false }
        launch { [self, weak window] in
            defer { if self.fence == fence.connection { pendingWrites.remove(key) } }
            guard window?.matches(fence) == true, validate(), !Task.isCancelled else { return }
            var message: String?
            do { _ = try await owner.call(method.rawValue, params: .object(params)) }
            catch { message = errorText(error) }
            guard self.fence == fence.connection, !Task.isCancelled else { return }
            settled()
            guard let window, window.matches(fence) else { return }
            completion(window, message)
        }
        return true
    }

    @discardableResult func launch(_ operation: @escaping @MainActor () async -> Void) -> Task<Void, Never> {
        let id = UUID()
        let task = Task { [weak self] in
            defer { self?.work[id] = nil }
            if !Task.isCancelled { await operation() }
        }
        work[id] = task
        return task
    }
}

func errorPhase(_ error: any Error) -> DaemonContext.Phase {
    if error is FIPSProfileError { return .unsupported }
    if error is DeviceVaultError { return .locked }
    if let rejection = error as? GatewayRejection {
        return rejection.details?["reason"]?.string == "protocol_mismatch" ? .unsupported : .denied
    }
    switch error as? GatewayFailure {
    case .permissionDenied: return .denied
    case .unsupported, .protocolViolation: return .unsupported
    default: return .disconnected
    }
}

func errorText(_ error: any Error) -> String {
    if let fips = error as? FIPSProfileError {
        switch fips {
        case .invalidBinding: return "Invalid FIPS profile or peer address mismatch."
        case .unavailable: return FIPSProfileError.unavailableMessage
        }
    }
    if let recovery = error as? PairingRecovery {
        switch recovery {
        case .remoteCodeRequired: return "Enter a setup code from an authorized operator."
        case .tokenNotConfirmed: return "Pairing did not confirm token storage. Check Keychain and the daemon’s device status; request a fresh setup code."
        case .profileNotSaved: return "Device token stored, but the profile could not be saved. Check profile storage and revoke the unused device on the daemon before pairing again."
        }
    }
    if error is PairingNeedsOperator { return "The selected 0600 bootstrap file is unavailable. Use an authorized operator to set up this device." }
    if let failure = error as? GatewayFailure {
        switch failure {
        case .unsupported: return "Not supported by this daemon or transport."
        case .permissionDenied: return "The daemon did not grant the required permission."
        case .pairingIncomplete: return "No usable device credential. Pair this profile before connecting."
        case .indeterminate: return "The daemon may have received the action. It was not retried."
        case .protocolViolation: return "Incompatible gateway response. This app requires gateway v4."
        default: return "Gateway: \(failure)."
        }
    }
    if error is DeviceVaultError { return "The device vault could not be accessed. No replacement credentials were created." }
    if let rejection = error as? GatewayRejection {
        if rejection.details?["reason"]?.string == "protocol_mismatch" { return "Update the daemon to a gateway v4 build." }
        return "The daemon rejected the request. Check its permissions and state."
    }
    return "The operation could not be completed."
}
