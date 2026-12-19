import CryptoKit
import Foundation
import MetiqKit
import MetiqNode

private actor FixtureCapture: NodeAdapter {
    nonisolated let capability = "fixture"
    nonisolated let command = "fixture.capture"
    private(set) var count = 0

    func capture(args: JSONValue, staging: URL) async throws -> String? {
        count += 1
        if args["hold"] == .bool(true) {
            let (events, continuation) = AsyncStream<Void>.makeStream()
            defer { continuation.finish() }
            for await _ in events {}
            try Task.checkCancellation()
        }
        try Data("fixture\0capture".utf8).write(to: staging)
        return "application/octet-stream"
    }
}

func runNodeFixture(endpoint: URL, token: String) async throws {
    let key = try Curve25519.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 32))
    let vault = MemoryDeviceVault(key: key, token: token)
    let capture = FixtureCapture()
    let runtime: NodeRuntime
    do {
        runtime = try await NodeRuntime.start(
            endpoint: endpoint, client: ClientMetadata(id: "contract-node-swift", version: "test", platform: "test", mode: "node"),
            vault: vault, adapters: [capture], allowlist: [capture.command], consent: { $0 == "fixture.capture" }
        )
    } catch let error as GatewayRejection {
        try FileHandle.standardOutput.write(contentsOf: Data("denied \(error.details?["code"]?.string ?? error.code)\n".utf8))
        return
    }
    try FileHandle.standardOutput.write(contentsOf: Data("ready\n".utf8))
    _ = readLine() // a test-driver command, not a gateway polling loop
    try await runtime.quit()
    try FileHandle.standardOutput.write(contentsOf: Data("\(await capture.count)\n".utf8))
}
