import Foundation
import Network
import Observation
import MetiqKit

@MainActor @Observable final class AppStore {
    private(set) var profiles: [NativeProfile] = []
    private(set) var profileID: UUID?
    private(set) var contexts: [UUID: DaemonContext] = [:]
    private(set) var quitting = false
    private(set) var pairing = false
    private(set) var pairingNotice: String?
    private(set) var pendingDevice: String?
    let identity = IdentityStore()

    private let service: DaemonProfiles
    private let connect: DaemonContext.Dial
    private let delay: DaemonContext.Delay
    private let defaults: UserDefaults?
    private let monitor: NWPathMonitor?
    private var startup: Task<Void, Never>?
    private var credentialWork: Task<Void, Never>?
    private var pendingProfile: (profile: NativeProfile, path: String)?
    private static let selectionKey = "LastDaemonProfile"

    init(profiles: DaemonProfiles, defaults: UserDefaults? = nil, monitorNetwork: Bool = false,
         delay: @escaping DaemonContext.Delay = { try await Task.sleep(for: $0) },
         connect: DaemonContext.Dial? = nil) {
        service = profiles
        self.defaults = defaults
        self.delay = delay
        self.connect = connect ?? { try await profiles.connect($0) }
        monitor = monitorNetwork ? NWPathMonitor() : nil
    }

    var selectedContext: DaemonContext? { profileID.flatMap { contexts[$0] } }
    var phase: DaemonContext.Phase { quitting ? .quitting : pairing ? .pairing : selectedContext?.phase ?? .disconnected }
    var notice: String? { pairingNotice ?? selectedContext?.notice }

    func start() {
        guard startup == nil, !quitting else { return }
        monitor?.pathUpdateHandler = { [weak self] _ in
            Task { @MainActor in self?.networkChanged() }
        }
        monitor?.start(queue: DispatchQueue(label: "org.metiq.desktop.network"))
        startup = Task { [weak self] in
            guard let self else { return }
            do {
                let rows = try await service.store.list()
                guard !quitting else { return }
                profiles = rows
                if profileID == nil, let saved = defaults?.string(forKey: Self.selectionKey),
                   let id = UUID(uuidString: saved) { activate(id) }
            } catch {
                guard !quitting else { return }
                pairingNotice = "Profiles could not be read. Existing files were not changed."
            }
        }
    }

    func networkChanged() {
        guard !quitting else { return }
        for context in contexts.values { context.networkChanged() }
    }

    @discardableResult func activate(_ id: UUID) -> DaemonContext? {
        guard !quitting, !pairing, let profile = profiles.first(where: { $0.id == id }) else { return nil }
        let context = contexts[id] ?? DaemonContext(profile: profile, delay: delay, connect: connect)
        contexts[id] = context
        if profileID != id {
            profileID = id
            defaults?.set(id.uuidString.lowercased(), forKey: Self.selectionKey)
            identity.select(service.vault(profile) as? any ManagedDeviceVault)
        }
        context.start()
        return context
    }

    func pair(endpoint: String, transport: NativeProfile.Transport = .local, path: String, code: String, rePair: NativeProfile? = nil) {
        guard !quitting, !pairing else { return }
        guard transport == .local || transport == .wss else { return }
        let bootstrapPath = transport == .local ? path : ""
        let profile: NativeProfile
        do {
            if let rePair {
                guard profiles.contains(where: { $0.id == rePair.id }), profileID == rePair.id,
                      rePair.endpoint == endpoint, rePair.transport == transport else { return }
                profile = rePair
            } else if let pendingProfile, pendingProfile.profile.endpoint == endpoint,
                      pendingProfile.profile.transport == transport, pendingProfile.path == bootstrapPath {
                profile = pendingProfile.profile
            } else {
                profile = try NativeProfile(id: UUID(), transport: transport, endpoint: endpoint, credentialRef: UUID())
            }
        } catch {
            pairingNotice = transport == .local ? "Enter a literal loopback WebSocket URL." : "Enter a wss:// URL with no credentials, query or fragment."
            return
        }
        pendingProfile = (profile, bootstrapPath)
        pendingDevice = nil
        pairing = true
        pairingNotice = nil
        let stopped = contexts[profile.id]?.stop()
        credentialWork = Task {
            _ = await stopped?.value
            defer { pairing = false }
            do {
                try Task.checkCancellation()
                try await service.pair(profile, bootstrapPath: bootstrapPath, setupCode: code)
                guard !quitting else { return }
                pendingProfile = nil
                if rePair == nil { profiles.append(profile) }
                pairing = false
                activate(profile.id)
                identity.refreshDevice()
            } catch {
                guard !quitting else { return }
                if let needsOperator = error as? PairingNeedsOperator { pendingDevice = needsOperator.deviceID }
                pairingNotice = errorText(error)
            }
        }
    }

    func manageDevice(replace: Bool) {
        guard !quitting, !pairing, let context = selectedContext,
              let vault = service.vault(context.profile) as? any ManagedDeviceVault else { return }
        pairing = true
        pairingNotice = nil
        let stopped = context.stop()
        credentialWork = Task {
            _ = await stopped.value
            defer { pairing = false }
            guard !quitting else { return }
            do {
                try await vault.resetDevice(replace: replace)
                pairingNotice = "Device credentials removed locally. Revoke the old device on the daemon. To reconnect, review trust and pair again."
            } catch {
                pairingNotice = "Keychain could not complete the change. Check the device status before trying again."
            }
            if !quitting { identity.refreshDevice() }
        }
    }

    func shutdown() async -> [String] {
        guard !quitting else { return [] }
        quitting = true
        monitor?.cancel()
        startup?.cancel()
        credentialWork?.cancel()
        let drains = contexts.values.map { $0.stop(quitting: true) }
        await identity.shutdown()
        await startup?.value
        await credentialWork?.value
        var failed: [String] = []
        for drain in drains { failed += await drain.value }
        return failed
    }
}
