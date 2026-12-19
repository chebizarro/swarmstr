import Foundation
import Observation
import MetiqKit

protocol OperatorConnection: AnyObject, Sendable {
    var generation: UUID { get }
    var grant: GatewayGrant { get }
    func subscribe(_ names: [String], buffer: Int) async throws -> AsyncThrowingStream<GatewayEvent, any Error>
    func chatHistory(session: String, previous: ChatHistorySnapshot?) async throws -> ChatHistory
    func call(_ method: String, params: JSONValue?) async throws -> JSONValue?
    func close() async
}
extension GatewayConnection: OperatorConnection {}

@MainActor @Observable final class AppStore {
    enum Phase: String {
        case loading = "Connecting…", disconnected = "Disconnected", reconnecting = "Reconnecting…"
        case connected = "Connected", denied = "Permission Denied", unsupported = "Unsupported Daemon or Transport"
        case locked = "Keychain Unavailable", pairing = "Pairing…", quitting = "Quitting…"
    }
    struct Fence: Hashable {
        let owner: ObjectIdentifier
        let generation: UUID
        let selection: UUID
    }
    struct Session: Identifiable {
        let id: String
        let title: String
    }
    enum Read: Hashable { case sessions, history, approvals, questions }

    private(set) var phase: Phase = .disconnected
    private(set) var profiles: [NativeProfile] = []
    private(set) var profileID: UUID?
    private(set) var sessions: [Session] = []
    private(set) var session: String?
    private(set) var history: ChatHistorySnapshot?
    private(set) var previews: [String: ChatPreview] = [:]
    private(set) var tools: [String: String] = [:]
    private(set) var approvals: [Approval] = []
    private(set) var questions: [QuestionRequest] = []
    private(set) var readErrors: [Read: String] = [:]
    private(set) var notice: String?
    private(set) var pendingDevice: String?
    private(set) var sending = false
    private(set) var grant: GatewayGrant?
    private(set) var quitting = false
    private var selection = UUID()
    private var route = UUID()
    @ObservationIgnored private var owner: (any OperatorConnection)?
    @ObservationIgnored private var driver: Task<Void, Never>?
    @ObservationIgnored private var work: [UUID: Task<Void, Never>] = [:]
    private(set) var reading: Set<Read> = []
    @ObservationIgnored private var readRevision: [Read: UUID] = [:]
    @ObservationIgnored private var dirty: Set<Read> = []
    @ObservationIgnored private var pendingWrites: Set<String> = []
    @ObservationIgnored private var pendingProfile: (profile: NativeProfile, path: String)?
    @ObservationIgnored private var started = false
    @ObservationIgnored private let profilesService: DaemonProfiles
    @ObservationIgnored private let connect: @Sendable (NativeProfile, GatewayFailure?) async throws -> any OperatorConnection
    let node = NodeCoordinator()
    let identity = IdentityStore()

    init(profiles: DaemonProfiles, connect: (@Sendable (NativeProfile, GatewayFailure?) async throws -> any OperatorConnection)? = nil) {
        profilesService = profiles
        self.connect = connect ?? { try await profiles.connect($0, after: $1) }
    }

    var fence: Fence? {
        guard let owner, !quitting, phase == .connected else { return nil }
        return Fence(owner: ObjectIdentifier(owner), generation: owner.generation, selection: selection)
    }

    func allows(_ method: String) -> Bool { (try? grant?.require(method)) != nil && grant != nil }

    func start() {
        guard !started, !quitting else { return }
        started = true
        replaceDriver { store, route in
            do {
                let rows = try await store.profilesService.store.list()
                guard store.isCurrent(route) else { return }
                store.profiles = rows
                store.phase = .disconnected
                if let first = rows.first { store.activate(first.id) }
            } catch {
                guard store.isCurrent(route) else { return }
                store.notice = "Profiles could not be read. Existing files were not changed."
                store.phase = .disconnected
            }
        }
    }

    func pair(endpoint: String, path: String, code: String, rePair: NativeProfile? = nil) {
        guard !quitting, phase != .pairing else { return }
        let profile: NativeProfile
        do {
            if let rePair {
                guard profiles.contains(where: { $0.id == rePair.id }), profileID == rePair.id,
                      rePair.endpoint == endpoint, rePair.transport == .local else { return }
                profile = rePair
            } else if let pendingProfile, pendingProfile.profile.endpoint == endpoint, pendingProfile.path == path {
                profile = pendingProfile.profile
            }
            else { profile = try NativeProfile(id: UUID(), transport: .local, endpoint: endpoint, credentialRef: UUID()) }
        } catch { notice = "Enter a literal loopback WebSocket URL."; return }
        pendingProfile = (profile, path)
        pendingDevice = nil
        prepare(profileID: rePair?.id, phase: .pairing)
        replaceDriver { store, route in
            do {
                try await store.profilesService.pair(profile, bootstrapPath: path, setupCode: code)
                guard store.isCurrent(route) else { return }
                store.pendingProfile = nil
                if rePair == nil { store.profiles.append(profile) }
                store.identity.refreshDevice()
                store.activate(profile.id)
            } catch {
                guard store.isCurrent(route) else { return }
                store.phase = errorPhase(error)
                if let needsOperator = error as? PairingNeedsOperator { store.pendingDevice = needsOperator.deviceID }
                store.notice = errorText(error)
            }
        }
    }

    func activate(_ id: UUID) {
        guard !quitting, let profile = profiles.first(where: { $0.id == id }) else { return }
        let sameProfile = profileID == id
        prepare(profileID: id, phase: .loading, preserveSession: sameProfile)
        replaceDriver { store, route in await store.run(profile, route: route) }
    }

    func manageDevice(replace: Bool) {
        guard !quitting, phase != .pairing, let profileID,
              let profile = profiles.first(where: { $0.id == profileID }),
              let vault = profilesService.vault(profile) as? any ManagedDeviceVault else { return }
        prepare(profileID: profileID, phase: .pairing)
        replaceDriver { store, route in
            do {
                try await vault.resetDevice(replace: replace)
                guard store.isCurrent(route) else { return }
                store.phase = .disconnected
                store.notice = "Device credentials removed locally. Revoke the old device on the daemon. To reconnect, review trust and pair again."
            } catch {
                guard store.isCurrent(route) else { return }
                store.phase = .locked
                store.notice = "Keychain could not complete the change. Check the device status before trying again."
            }
            store.identity.refreshDevice()
        }
    }

    private func prepare(profileID: UUID?, phase: Phase, preserveSession: Bool = false) {
        if profileID != self.profileID {
            let profile = profiles.first(where: { $0.id == profileID })
            identity.select(profile.flatMap { profilesService.vault($0) as? any ManagedDeviceVault })
        }
        invalidate()
        owner = nil
        grant = nil
        self.profileID = profileID
        self.phase = phase
        notice = nil
        if !preserveSession {
            sessions = []; session = nil; history = nil; previews = [:]; tools = [:]
        }
    }

    private func replaceDriver(_ run: @escaping @MainActor (AppStore, UUID) async -> Void) {
        route = UUID()
        let route = self.route
        let previous = driver
        previous?.cancel()
        let previousWork = Array(work.values)
        driver = Task { [weak self] in
            await previous?.value
            for task in previousWork { await task.value }
            guard let self, self.isCurrent(route) else { return }
            await run(self, route)
        }
    }

    private func isCurrent(_ route: UUID) -> Bool { !quitting && !Task.isCancelled && self.route == route }

    private func run(_ profile: NativeProfile, route: UUID) async {
        var failure: GatewayFailure?
        while isCurrent(route) {
            let connection: any OperatorConnection
            do { connection = try await connect(profile, failure) }
            catch {
                guard isCurrent(route) else { return }
                if failure == nil, let transient = error as? GatewayFailure, transient == .transport || transient == .deadline {
                    failure = transient; phase = .reconnecting; continue
                }
                phase = errorPhase(error); notice = errorText(error); return
            }
            guard isCurrent(route) else { await connection.close(); return }
            var end: any Error = GatewayFailure.closed
            do {
                let names = ["chat", "exec.approval.requested", "exec.approval.resolved", "question.requested",
                             "question.resolved", "tool.start", "tool.result"].filter(connection.grant.events.contains)
                guard names.contains("chat") else { throw GatewayFailure.unsupported }
                let stream = try await connection.subscribe(names, buffer: 32)
                if isCurrent(route) {
                    owner = connection
                    grant = connection.grant
                    phase = .connected
                    notice = nil
                    refreshAll()
                    for try await event in stream {
                        guard isCurrent(route), let fence, fence.owner == ObjectIdentifier(connection),
                              fence.generation == event.generation else { continue }
                        receive(event, fence: fence)
                    }
                }
            } catch { end = error }
            let endingWork: [Task<Void, Never>]
            if isCurrent(route) {
                invalidate()
                endingWork = Array(work.values)
                owner = nil; grant = nil
                failure = end as? GatewayFailure
                if failure == .transport || failure == .deadline { phase = .reconnecting }
                else { phase = errorPhase(end) }
                notice = errorText(end)
            } else { endingWork = [] }
            await connection.close()
            for task in endingWork { await task.value }
            guard isCurrent(route), failure == .transport || failure == .deadline else { return }
        }
    }

    func select(_ key: String?) {
        guard !quitting, key != session else { return }
        invalidate()
        session = key
        history = nil; previews = [:]; tools = [:]
        refreshAll()
    }

    private func invalidate() {
        selection = UUID()
        for task in work.values { task.cancel() }
        reading = []; dirty = []; pendingWrites = []; readRevision = [:]
        approvals = []; questions = []; readErrors = [:]; sending = false
        for key in previews.keys { previews[key]?.interrupt() }
    }

    private func refreshAll() {
        for read in [Read.sessions, .history, .approvals, .questions] { refresh(read) }
    }

    func refresh(_ read: Read) {
        guard let owner, let fence, read != .history || session != nil else { return }
        readRevision[read] = UUID()
        if read == .approvals { approvals = [] }
        if read == .questions { questions = [] }
        if reading.contains(read) { dirty.insert(read); return }
        reading.insert(read)
        launch { store in
            repeat {
                store.dirty.remove(read)
                do {
                    let update = try await store.fetch(read, connection: owner)
                    guard store.fence == fence, !Task.isCancelled else { return }
                    if !store.dirty.contains(read) {
                        store.readErrors[read] = nil
                        update(store)
                    }
                } catch {
                    guard store.fence == fence, !Task.isCancelled else { return }
                    store.readErrors[read] = errorText(error)
                }
            } while store.fence == fence && store.dirty.contains(read)
            if store.fence == fence { store.reading.remove(read) }
        }
    }

    private func fetch(_ read: Read, connection: any OperatorConnection) async throws -> (AppStore) -> Void {
        try Task.checkCancellation()
        switch read {
        case .sessions:
            let payload = try await connection.call("sessions.list", params: .object(["limit": .integer(100)]))
            guard let rows = payload?["sessions"]?.array else { throw GatewayFailure.protocolViolation }
            var seen = Set<String>()
            let result = rows.compactMap { row -> Session? in
                guard let key = row["key"]?.string, !key.isEmpty, seen.insert(key).inserted else { return nil }
                return Session(id: key, title: row["label"]?.string ?? row["displayName"]?.string ?? key)
            }
            return { $0.sessions = result }
        case .history:
            guard let session else { throw GatewayFailure.invalidRequest }
            let previous = history
            let result = try await connection.chatHistory(session: session, previous: previous).reconciling(previous)
            return { store in
                store.history = result
                // A successful authoritative read supersedes old-generation previews.
                store.previews = store.previews.filter { $0.value.generation == connection.generation }
            }
        case .approvals:
            guard ["exec.approval.requested", "exec.approval.resolved"].allSatisfy(connection.grant.events.contains) else {
                throw GatewayFailure.unsupported
            }
            let payload = try await connection.call("exec.approval.list", params: .object([:]))
            guard let rows = payload?.array else { throw GatewayFailure.protocolViolation }
            let result = unique(rows.compactMap(Approval.init))
            return { $0.approvals = result }
        case .questions:
            guard ["question.requested", "question.resolved"].allSatisfy(connection.grant.events.contains) else {
                throw GatewayFailure.unsupported
            }
            let payload = try await connection.call("question.list", params: .object([:]))
            guard let rows = payload?["questions"]?.array else { throw GatewayFailure.protocolViolation }
            let result = unique(rows.compactMap(QuestionRequest.init))
            return { $0.questions = result }
        }
    }

    private func receive(_ event: GatewayEvent, fence: Fence) {
        guard self.fence == fence else { return }
        let payload = event.push.payload
        switch event.push.name {
        case "chat":
            guard let chat = try? ChatEvent(event.push), chat.sessionKey == session else { return }
            var preview = previews[chat.runID].flatMap { $0.generation == event.generation ? $0 : nil }
                ?? ChatPreview(generation: event.generation)
            guard (try? preview.apply(event)) == true else { return }
            previews[chat.runID] = preview
            if preview.terminal { refresh(.history); refresh(.sessions) }
        case "tool.start", "tool.result":
            guard let session, payload?["session_id"]?.string == session, let id = payload?["tool_call_id"]?.string,
                  let name = payload?["tool_name"]?.string else { return }
            let state = event.push.name == "tool.start" ? "Running" : (payload?["error"] != nil ? "Failed" : "Finished")
            tools[id] = "\(name) — \(state)"
        case "exec.approval.requested", "exec.approval.resolved": refresh(.approvals)
        case "question.requested", "question.resolved": refresh(.questions)
        default: break
        }
    }

    @discardableResult func send(_ draft: String, fence: Fence?) -> Bool {
        let text = wireTrim(draft)
        guard let fence, self.fence == fence, !text.isEmpty, let session, !sending, allows("agent") else { return false }
        sending = true
        mutate("agent", params: ["session_id": .string(session), "message": .string(text)], fence: fence) { store in
            store.sending = false
            store.refresh(.history)
            store.refresh(.sessions)
        }
        return true
    }

    func abort(fence: Fence?) {
        guard let fence, self.fence == fence, let session, allows("chat.abort") else { return }
        mutate("chat.abort", params: ["session_id": .string(session)], fence: fence) { $0.refresh(.history) }
    }

    func decide(_ row: Approval, decision: String, fence: Fence?) {
        guard let fence, self.fence == fence else { return }
        guard approvals.contains(row), row.expires > nowMS(), row.decisions.contains(decision),
              allows("exec.approval.resolve"), pendingWrites.insert("a/" + row.id).inserted else { refresh(.approvals); return }
        approvals.removeAll { $0.id == row.id }
        let revision = readRevision[.approvals]
        mutate("exec.approval.resolve", params: ["id": .string(row.id), "decision": .string(decision)], fence: fence,
               validate: { $0.readRevision[.approvals] == revision && row.expires > nowMS() }) {
            $0.pendingWrites.remove("a/" + row.id)
            $0.refresh(.approvals)
        }
    }

    func answer(_ row: QuestionRequest, answers: [String: [String]], fence: Fence?) {
        guard let fence, self.fence == fence else { return }
        guard questions.contains(row), row.expires > nowMS(), row.session == nil || row.session == session,
              row.accepts(answers), allows("question.resolve"), pendingWrites.insert("q/" + row.id).inserted else {
            refresh(.questions); return
        }
        questions.removeAll { $0.id == row.id }
        let data: JSONValue = .object(answers.mapValues { .array($0.map(JSONValue.string)) })
        let revision = readRevision[.questions]
        mutate("question.resolve", params: ["id": .string(row.id), "answers": .object(["answers": data])], fence: fence,
               validate: { $0.readRevision[.questions] == revision && row.expires > nowMS() }) {
            $0.pendingWrites.remove("q/" + row.id)
            $0.refresh(.questions)
        }
    }

    private func mutate(_ method: String, params: [String: JSONValue], fence: Fence,
                        validate: @escaping (AppStore) -> Bool = { _ in true }, reconcile: @escaping (AppStore) -> Void) {
        guard let owner else { return }
        launch { store in
            guard store.fence == fence, !Task.isCancelled else { return }
            guard validate(store) else { reconcile(store); return }
            do { _ = try await owner.call(method, params: .object(params)) }
            catch {
                guard store.fence == fence, !Task.isCancelled else { return }
                store.notice = errorText(error)
            }
            guard store.fence == fence, !Task.isCancelled else { return }
            reconcile(store)
        }
    }

    private func launch(_ operation: @escaping @MainActor (AppStore) async -> Void) {
        let id = UUID()
        work[id] = Task { [weak self] in
            guard let self else { return }
            defer { self.work[id] = nil }
            guard !Task.isCancelled else { return }
            await operation(self)
        }
    }

    func shutdown() async -> [String] {
        guard !quitting else { return [] }
        quitting = true; phase = .quitting
        await identity.shutdown()
        // Fence callbacks immediately. Keep the transports until node reporting is done.
        invalidate()
        let failed = await node.shutdown()
        route = UUID()
        driver?.cancel()
        await owner?.close()
        await driver?.value
        for job in Array(work.values) { await job.value }
        owner = nil; grant = nil; driver = nil
        return failed
    }
}

private func errorPhase(_ error: any Error) -> AppStore.Phase {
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

private func errorText(_ error: any Error) -> String {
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
