import Foundation
import Observation
import MetiqIdentity
import MetiqKit

@MainActor @Observable final class IdentityStore {
    private(set) var fingerprint: String?
    private(set) var deviceNotice: String?
    private(set) var publicIdentity: String?
    private(set) var signerKey: String?
    private(set) var invite: URL?
    private(set) var challenge: URL?
    private(set) var notice: String?
    private(set) var confirmed: Set<String> = []
    private(set) var busy = false
    private(set) var saved = false
    @ObservationIgnored private var vault: (any ManagedDeviceVault)?
    @ObservationIgnored private var client: NIP46Client?
    @ObservationIgnored private var binding: SignerBinding?
    @ObservationIgnored private var work: Task<Void, Never>?
    @ObservationIgnored private var deviceWork: Task<Void, Never>?
    @ObservationIgnored private var generation = UUID()

    func select(_ vault: (any ManagedDeviceVault)?) {
        generation = UUID()
        let previous = work, old = client
        previous?.cancel(); deviceWork?.cancel()
        self.vault = vault; client = nil; binding = nil; fingerprint = nil; deviceNotice = nil
        invite = nil; challenge = nil; publicIdentity = nil; signerKey = nil; confirmed = []; saved = false; notice = nil
        let generation = self.generation
        busy = vault != nil
        work = Task {
            await old?.close()
            await previous?.value
            guard self.generation == generation else { return }
            defer { busy = false }
            do {
                if let bytes = try await vault?.signerBinding() {
                    let binding = try JSONDecoder().decode(SignerBinding.self, from: bytes)
                    let npub = try nostrNPub(binding.user)
                    guard self.generation == generation else { return }
                    self.binding = binding; publicIdentity = npub; saved = true
                    signerKey = binding.signer
                    notice = "Saved identity. Reconnect to confirm the signer is still authorized."
                }
            } catch {
                guard self.generation == generation else { return }
                notice = "Signer credentials could not be read from Keychain. No replacement was created."
            }
        }
        refreshDevice()
    }

    func refreshDevice() {
        deviceWork?.cancel()
        guard let vault else { return }
        let generation = self.generation
        deviceWork = Task {
            do {
                let key = try await vault.loadKey()
                guard self.generation == generation, !Task.isCancelled else { return }
                fingerprint = key.map { gatewayDeviceID($0.publicKey.rawRepresentation) }
                deviceNotice = nil
            } catch {
                guard self.generation == generation, !Task.isCancelled else { return }
                fingerprint = nil
                deviceNotice = "Keychain is unavailable. No replacement device key was created."
            }
        }
    }

    func connect(_ link: BunkerLink) { pair(link: link, relays: []) }
    func createQR(_ relay: URL) { pair(link: nil, relays: [relay]) }

    private func pair(link: BunkerLink?, relays: [URL]) {
        guard !saved, let vault else { return }
        perform { store, epoch, auth in
            // A locked or unreadable vault is not an empty slot. Do not replace it.
            guard try await vault.signerBinding() == nil else { throw IdentityFailure.denied }
            let client = try link.map { try NIP46Client(bunker: $0) } ?? NIP46Client(relays: relays)
            try store.install(client, epoch: epoch)
            if link == nil { store.invite = try await client.invitation() }
            let binding = try await client.pair(bunker: link, auth: auth)
            try store.requireCurrent(epoch)
            try await vault.storeSignerBinding(JSONEncoder().encode(binding))
            try store.requireCurrent(epoch)
            store.admit(binding)
        }
    }

    func resume() {
        guard let binding else { return }
        perform { store, epoch, auth in
            let client = try NIP46Client(binding: binding)
            try store.install(client, epoch: epoch)
            let verified = try await client.resume(expected: binding.user, auth: auth)
            try store.requireCurrent(epoch)
            store.admit(verified)
        }
    }

    func verifySigning() {
        guard let client, confirmed.contains("get_public_key") else { return }
        perform { store, epoch, auth in
            _ = try await client.signEvent(.init(kind: 1, content: "Metiq signer permission check \(UUID().uuidString)", tags: []), auth: auth)
            try store.requireCurrent(epoch)
            store.confirmed.insert("sign_event:1")
            store.notice = "Signature verified. Metiq did not publish the signed note."
        }
    }

    func forget(rotating: Bool) {
        guard let vault else { return }
        perform { store, epoch, _ in
            await store.client?.close()
            try store.requireCurrent(epoch)
            store.client = nil; store.confirmed = []
            try await vault.storeSignerBinding(nil)
            try store.requireCurrent(epoch)
            store.binding = nil; store.publicIdentity = nil; store.signerKey = nil; store.saved = false
            store.notice = rotating ? "Old connection key removed. Pair again to generate a new key." : "Signer disconnected on this Mac. Revoke the old connection in your signer app."
        }
    }

    func cancel() {
        // Keep the same epoch so the in-flight operation can finish cleanup.
        work?.cancel()
    }

    func shutdown() async {
        select(nil)
        await work?.value
        await deviceWork?.value
    }

    private func requireCurrent(_ epoch: UUID) throws {
        try Task.checkCancellation()
        guard generation == epoch else { throw CancellationError() }
    }

    private func install(_ client: NIP46Client, epoch: UUID) throws {
        try requireCurrent(epoch)
        self.client = client
    }

    private func admit(_ binding: SignerBinding) {
        self.binding = binding; saved = true; signerKey = binding.signer
        publicIdentity = try? nostrNPub(binding.user)
        confirmed = ["get_public_key"]
        notice = "Signer identity confirmed. Signing permission has not been verified."
    }

    private func perform(_ run: @escaping @MainActor (IdentityStore, UUID, @escaping @Sendable (URL) async -> Void) async throws -> Void) {
        guard !busy else { return }
        busy = true; notice = nil
        let epoch = generation
        work = Task { [self] in
            do {
                try await run(self, epoch) { [weak self] url in await self?.showChallenge(url, epoch: epoch) }
            } catch {
                guard generation == epoch else { return }
                // Closed sessions must be re-admitted; never claim an old grant is still live.
                await client?.close()
                guard generation == epoch else { return }
                client = nil; confirmed = []
                if Task.isCancelled || error is CancellationError {
                    // A Keychain write may already have completed when Cancel was pressed.
                    select(vault)
                    notice = "Signer operation cancelled."
                    return
                }
                notice = (error as? IdentityFailure)?.errorDescription ?? "The signer operation could not complete. Check the relay and Keychain before retrying."
            }
            guard generation == epoch else { return }
            invite = nil; challenge = nil; busy = false
        }
    }

    private func showChallenge(_ url: URL, epoch: UUID) {
        guard generation == epoch else { return }
        challenge = url
    }
}
