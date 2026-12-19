import CoreGraphics
import Foundation
import MetiqKit
import XCTest
@testable import MetiqNode

@MainActor final class MacCaptureAdapterTests: XCTestCase {
    private actor Permission {
        var granted = true
        func revoke() { granted = false }
    }

    func testPermissionRecheckedAndArtifactBounded() async throws {
        let permission = Permission()
        let adapter = MacCaptureAdapter(capability: "screen", command: "screen.capture", available: {
            await permission.granted
        }, snapshot: {
            let context = CGContext(data: nil, width: 16, height: 16, bitsPerComponent: 8, bytesPerRow: 0,
                                    space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue)!
            return context.makeImage()!
        })
        let dir = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        let staging = dir.appending(path: "capture")
        let available = await adapter.isAvailable()
        XCTAssertTrue(available)
        let mime = try await adapter.capture(args: .object([:]), staging: staging)
        XCTAssertEqual(mime, "image/jpeg")
        let data = try Data(contentsOf: staging)
        XCTAssertEqual(Array(data.prefix(2)), [0xff, 0xd8])
        XCTAssertLessThanOrEqual(data.count, 512 << 10)
        try FileManager.default.removeItem(at: staging)
        await permission.revoke()
        let revoked = await adapter.isAvailable()
        XCTAssertFalse(revoked)
        do {
            _ = try await adapter.capture(args: .object([:]), staging: staging)
            XCTFail("capture succeeded after permission was revoked")
        } catch {
            XCTAssertFalse(FileManager.default.fileExists(atPath: staging.path))
        }
    }
}
