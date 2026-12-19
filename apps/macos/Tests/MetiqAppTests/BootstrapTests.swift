import Darwin
import Foundation
import Testing
@testable import MetiqApp

@Test func bootstrapOnlyReadsPrivateRegularFileWithoutSymlinks() throws {
    let fs = FileManager.default
    let temp = ProcessInfo.processInfo.environment["TMPDIR"].map { URL(fileURLWithPath: $0, isDirectory: true) }
        ?? fs.temporaryDirectory
    let root = temp.appendingPathComponent(UUID().uuidString)
    try fs.createDirectory(at: root, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
    defer { try? fs.removeItem(at: root) }
    let config = root.appendingPathComponent("daemon.json")
    let link = root.appendingPathComponent("link.json")
    let directoryLink = root.appendingPathComponent("dir-link")
    try Data(#"{"gateway_ws_token":"fixture"}"#.utf8).write(to: config)
    #expect(chmod(config.path, 0o600) == 0)
    let canonical = try #require(realpath(root.path, nil))
    defer { free(canonical) }
    let rootPath = String(cString: canonical)
    let configPath = rootPath + "/daemon.json"
    #expect(readBootstrapToken(configPath) == "fixture")
    try fs.createSymbolicLink(at: link, withDestinationURL: config)
    try fs.createSymbolicLink(at: directoryLink, withDestinationURL: root)
    #expect(readBootstrapToken(rootPath + "/link.json") == nil)
    #expect(readBootstrapToken(rootPath + "/dir-link/daemon.json") == nil)
    #expect(readBootstrapToken(rootPath) == nil)
    #expect(chmod(config.path, 0o640) == 0)
    #expect(readBootstrapToken(configPath) == nil)
}
