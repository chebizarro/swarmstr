import Foundation
import Testing
import MetiqKit

@Test func persistentProfileStoreReopensWithoutVault() async throws {
    // Foundation's temporaryDirectory can ignore the conformance process's
    // private TMPDIR on macOS; give that explicit test directory precedence.
    let root = ProcessInfo.processInfo.environment["TMPDIR"]
        .map { URL(fileURLWithPath: $0, isDirectory: true) } ?? FileManager.default.temporaryDirectory
    let directory = root.appendingPathComponent("metiq-profiles-" + UUID().uuidString, isDirectory: true)
    defer { try? FileManager.default.removeItem(at: directory) }
    let profile = try NativeProfile(id: UUID(), transport: .local,
                                    endpoint: "ws://[::1]:1338", credentialRef: UUID())
    let store = try NativeProfileStore(directory: directory)
    try await store.save(profile)
    let reopened = try NativeProfileStore(directory: directory)
    #expect(try await reopened.load(profile.id) == profile)
    try await reopened.remove(profile.id)
    #expect(try await store.load(profile.id) == nil)
}
