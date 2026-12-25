import Foundation
import MetiqKit

/// App-local metadata and cache ownership for one immutable profile binding.
/// The caller serializes updates with connection start/stop. Service
/// association may only be recorded by managed onboarding, not manual pairing.
@MainActor final class DesktopStorageLifecycle {
    static let notice = "Saves eligible chat data and queued messages on this device in an encrypted store. Offline data may not reflect access revoked while disconnected."
    private let profile: NativeProfile
    private let root: URL
    private let defaults: UserDefaults
    private let vault: any DesktopCacheVault
    private var store: DesktopStore?
    private(set) var outbox: DesktopOutbox?
    private(set) var pendingEdits: DesktopPendingEdits?

    init(profile: NativeProfile, root: URL, defaults: UserDefaults, vault: any DesktopCacheVault) {
        self.profile = profile
        self.root = root
        self.defaults = defaults
        self.vault = vault
    }

    private static func key(_ profile: NativeProfile, _ field: String) -> String {
        "DesktopStorage.\(profile.id.uuidString).\(profile.credentialRef.uuidString).\(field)"
    }

    static func enabled(for profile: NativeProfile, defaults: UserDefaults) -> Bool {
        if let choice = defaults.object(forKey: key(profile, "choice")) as? Bool { return choice }
        return profile.transport == .local &&
            defaults.string(forKey: key(profile, "managedService")).map { !$0.isEmpty } == true
    }

    static func recordManagedServiceAssociation(_ service: String, for profile: NativeProfile, defaults: UserDefaults) {
        guard profile.transport == .local, !service.isEmpty else { return }
        defaults.set(service, forKey: key(profile, "managedService"))
    }

    static func setChoice(_ choice: Bool, for profile: NativeProfile, defaults: UserDefaults) {
        defaults.set(choice, forKey: key(profile, "choice"))
    }

    var enabled: Bool { Self.enabled(for: profile, defaults: defaults) }

    private var savedBinding: DesktopCacheNamespace? {
        guard let device = defaults.string(forKey: Self.key(profile, "device")), !device.isEmpty else { return nil }
        return DesktopCacheNamespace(profile: profile.id, credential: profile.credentialRef,
                                     device: device, role: "operator")
    }

    var device: String? { savedBinding?.device }

    func reopenSaved() async throws {
        guard enabled, store == nil, let binding = savedBinding else { return }
        let opened = try await DesktopStore.open(root: root, namespace: binding, authenticated: nil,
                                                enabled: true, vault: vault)
        if Task.isCancelled { try await opened.close(); throw CancellationError() }
        store = opened
        outbox = DesktopOutbox(binding: binding, store: opened)
        pendingEdits = DesktopPendingEdits(binding: binding, store: opened)
    }

    func saved(_ kind: DesktopStore.SnapshotKind, session: String = "") async throws -> JSONValue? {
        guard enabled, let binding = savedBinding, let store,
              let body = try await store.snapshot(for: binding, kind: kind, lookup: session,
                  incognito: false, cacheAllowed: true, now: nowMS()) else { return nil }
        let record = try JSONDecoder().decode(JSONValue.self, from: Data(body.utf8))
        return record["source"]?.string == session ? record["projection"] : nil
    }

    func save(_ kind: DesktopStore.SnapshotKind, session: String = "", projection: JSONValue) async throws {
        guard enabled, let binding = savedBinding, let store else { return }
        try Task.checkCancellation()
        let bytes = try JSONEncoder().encode(JSONValue.object(["source": .string(session), "projection": projection]))
        try await store.saveSnapshot(for: binding, kind: kind, lookup: session,
            displayJSON: String(decoding: bytes, as: UTF8.self), incognito: false, cacheAllowed: true, now: nowMS())
    }

    func removeSavedHistory(_ session: String) async throws {
        guard enabled, let binding = savedBinding, let store else { return }
        try Task.checkCancellation()
        try await store.removeHistory(for: binding, session: session)
    }

    func authenticate(device: String, role: GatewayRole) async throws {
        guard Self.enabled(for: profile, defaults: defaults), role == .operator, !device.isEmpty else { return }
        let binding = DesktopCacheNamespace(profile: profile.id, credential: profile.credentialRef,
                                            device: device, role: role.rawValue)
        if savedBinding == binding, let store {
            if pendingEdits == nil { pendingEdits = DesktopPendingEdits(binding: binding, store: store) }
            return
        }
        if let previous = savedBinding, previous != binding { try await purge() }
        try Task.checkCancellation()
        defaults.set(device, forKey: Self.key(profile, "device"))
        let opened = try await DesktopStore.open(root: root, namespace: binding, authenticated: binding,
                                                enabled: true, vault: vault)
        if Task.isCancelled { try await opened.close(); throw CancellationError() }
        store = opened
        outbox = DesktopOutbox(binding: binding, store: opened)
        pendingEdits = DesktopPendingEdits(binding: binding, store: opened)
    }

    func close() async throws {
        outbox = nil
        pendingEdits = nil
        try await store?.close()
        store = nil
    }

    func disable() async throws {
        Self.setChoice(false, for: profile, defaults: defaults)
        try await purge()
    }

    func purge() async throws {
        outbox = nil
        pendingEdits = nil
        if let store {
            try await store.purge(.removal)
            self.store = nil
        } else if let binding = savedBinding {
            try await DesktopStore.purge(root: root, namespace: binding, vault: vault, reason: .removal)
        }
        defaults.removeObject(forKey: Self.key(profile, "device"))
    }
}
