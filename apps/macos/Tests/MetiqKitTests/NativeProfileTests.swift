import Foundation
import Testing
import MetiqKit

private let assets = URL(fileURLWithPath: #filePath)
    .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    .deletingLastPathComponent().deletingLastPathComponent()
    .appendingPathComponent("docs/protocols/schema/gateway-v4")

@Test func sharedNativeProfileVectors() async throws {
    typealias Row = [String: Any]
    let doc = try #require(JSONSerialization.jsonObject(with: Data(contentsOf: assets.appendingPathComponent("vectors/native_profile.json"))) as? Row)
    let profiles = try #require(doc["profiles"] as? [String: Row])
    func decode(_ row: Row) throws -> NativeProfile {
        try JSONDecoder().decode(NativeProfile.self, from: JSONSerialization.data(withJSONObject: row))
    }
    for row in profiles.values {
        let profile = try decode(row)
        let encoded = try JSONEncoder().encode(profile)
        #expect(try JSONDecoder().decode(NativeProfile.self, from: encoded) == profile)
        #expect((try JSONSerialization.jsonObject(with: encoded) as? Row)?["schema_version"] as? Int == row["schema_version"] as? Int)
    }
    for (group, endpoints) in try #require(doc["endpoints"] as? [String: [String]]) {
        for endpoint in endpoints {
            var row = try #require(profiles["v2_wss"])
            row["endpoint"] = endpoint
            #expect(((try? decode(row)) != nil) == (group == "accept"), "\(group): \(endpoint)")
        }
    }
    for test in try #require(doc["reject_profiles"] as? [Row]) {
        let base = try #require(test["base"] as? String)
        var row = try #require(profiles[base])
        for (key, value) in try #require(test["changes"] as? Row) {
            row[key] = value is NSNull ? nil : value
        }
        #expect(throws: (any Error).self) { try decode(row) }
    }
    let layouts = try #require(doc["storage_layouts"] as? [[String: String]])
    let layout = try #require(layouts.first { $0["platform"] == "macos" })
    let legacy = try #require(layout["v1"]), remote = try #require(layout["v2"])
    for test in try #require(doc["storage_cases"] as? [Row]) {
        let temp = profileTemp()
        defer { try? FileManager.default.removeItem(at: temp) }
        let store = try NativeProfileStore(directory: temp.appendingPathComponent(legacy))
        for file in try #require(test["files"] as? [[String: String]]) {
            let name = try #require(file["profile"])
            let row = try #require(profiles[name])
            let directory = try #require(file["directory"])
                .replacingOccurrences(of: "v1", with: legacy).replacingOccurrences(of: "v2", with: remote)
            let folder = temp.appendingPathComponent(directory)
            try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true,
                                                    attributes: [.posixPermissions: 0o700])
            let id = try #require(row["id"] as? String)
            try JSONSerialization.data(withJSONObject: row).write(to: folder.appendingPathComponent(id + ".json"))
        }
        if test["error"] != nil {
            await #expect(throws: NativeProfileError.self) { try await store.list() }
        } else {
            let expected = try #require(test["merged"] as? [String]).map { try decode(try #require(profiles[$0])) }
            #expect(try await store.list() == expected)
        }
    }
}

private func profileTemp() -> URL {
    let root = ProcessInfo.processInfo.environment["TMPDIR"]
        .map { URL(fileURLWithPath: $0, isDirectory: true) } ?? FileManager.default.temporaryDirectory
    return root.appendingPathComponent("metiq-profiles-" + UUID().uuidString, isDirectory: true)
}

@Test func persistentProfileStoreReopensWithoutVault() async throws {
    // Foundation's temporaryDirectory can ignore the conformance process's
    // private TMPDIR on macOS; give that explicit test directory precedence.
    let root = profileTemp()
    let directory = root.appendingPathComponent("Profiles", isDirectory: true)
    defer { try? FileManager.default.removeItem(at: root) }
    let profile = try NativeProfile(id: UUID(), transport: .local,
                                    endpoint: "ws://[::1]:1338", credentialRef: UUID())
    let store = try NativeProfileStore(directory: directory)
    try await store.save(profile)
    let wss = try NativeProfile(id: UUID(), transport: .wss, endpoint: "wss://127.0.0.1:1338/", credentialRef: UUID())
    try await store.save(wss)
    #expect(FileManager.default.fileExists(atPath: root.appendingPathComponent("Profiles-v2/" + wss.id.uuidString.lowercased() + ".json").path))
    let reopened = try NativeProfileStore(directory: directory)
    #expect(try await reopened.load(profile.id) == profile)
    #expect(try await reopened.load(wss.id) == wss)
    try await reopened.remove(wss.id)
    #expect(try await store.load(wss.id) == nil)
    try await reopened.remove(profile.id)
    #expect(try await store.load(profile.id) == nil)
}
