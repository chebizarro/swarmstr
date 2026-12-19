import Foundation
import CryptoKit
import Security
import Testing
@testable import MetiqKit

private func checkLifecycle(_ vault: any ManagedDeviceVault) async throws {
    #expect(try await vault.loadKey() == nil)
    let initial = try await vault.createKey().rawRepresentation
    let loaded = try #require(await vault.loadKey())
    let nonce = Data("device-proof".utf8)
    #expect(try loaded.publicKey.isValidSignature(loaded.signature(for: nonce), for: nonce))
    #expect(loaded.publicKey.rawRepresentation == initial)
    #expect(try await vault.createKey().rawRepresentation == initial)
    try await vault.storeDeviceToken("old-fixture-token")
    try await vault.storeDeviceToken("new-fixture-token")
    #expect(try await vault.loadDeviceToken() == "new-fixture-token")
    try await vault.storeSignerBinding(Data("fixture-bunker-binding".utf8))
    try await vault.resetDevice(replace: true)
    let rotated = try #require(await vault.loadKey())
    #expect(gatewayDeviceID(rotated.publicKey.rawRepresentation) != gatewayDeviceID(initial))
    #expect(try await vault.loadDeviceToken() == nil)
    #expect(try await vault.signerBinding() == Data("fixture-bunker-binding".utf8))
    try await vault.storeDeviceToken("fresh-pairing-token")
    try await vault.resetDevice(replace: false)
    #expect(try await vault.loadKey() == nil)
    #expect(try await vault.loadDeviceToken() == nil)
    try await vault.storeSignerBinding(nil)
    #expect(try await vault.signerBinding() == nil)
}

@Test func inMemoryDeviceKeyManagement() async throws { try await checkLifecycle(MemoryDeviceVault()) }

@Test(.enabled(if: ProcessInfo.processInfo.environment["METIQ_TEST_FILE_KEYCHAIN"] == "1"))
func fileKeychainDeviceKeyManagement() async throws {
    let directory = FileManager.default.temporaryDirectory.appending(path: "metiq-vault-\(UUID().uuidString)")
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false,
                                            attributes: [.posixPermissions: 0o700])
    defer { try? FileManager.default.removeItem(at: directory) }
    let path = directory.appending(path: "fixture.keychain").path
    let password = UUID().uuidString
    var keychain: SecKeychain?
    let status = SecKeychainCreate(path, UInt32(password.utf8.count), password, false, nil, &keychain)
    try #require(status == errSecSuccess)
    let file = try #require(keychain)
    defer { #expect(SecKeychainDelete(file) == errSecSuccess) }
    let id = UUID(), service = "org.metiq.fixture.\(UUID().uuidString)"
    // The file handle is selected on every CRUD query: never the default,
    // login, or production Data Protection Keychain.
    let vault = try KeychainDeviceVault(service: service, profile: id, testKeychainPath: path)
    try await checkLifecycle(vault)
    let key = try await vault.createKey()
    let reopened = try KeychainDeviceVault(service: service, profile: id, testKeychainPath: path)
    #expect(try await reopened.loadKey()?.publicKey.rawRepresentation == key.rawRepresentation)
    let differentProfile = try KeychainDeviceVault(service: service, profile: UUID(), testKeychainPath: path)
    #expect(try await differentProfile.loadKey() == nil)
}
