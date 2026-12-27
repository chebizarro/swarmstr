import Foundation
import XCTest
@testable import MetiqApp

@MainActor
final class HelperDiscoveryTests: XCTestCase {
    func testMissingPairEntersInstallingAndReverifiesBeforeLaunching() async throws {
        let executable = URL(fileURLWithPath: "/fixture/gen-1/metiq")
        var verified: URL?
        var events: [String] = []
        let helper = try await OnboardingStore.discoverHelper(
            resolve: { events.append("verify"); return verified },
            install: { events.append("stage"); verified = executable; return true },
            installing: { events.append("installing") })
        XCTAssertEqual(helper, executable)
        XCTAssertEqual(events, ["verify", "installing", "stage", "verify"])
    }

    func testInstallerSuccessAloneDoesNotAuthorizeLaunch() async {
        do {
            _ = try await OnboardingStore.discoverHelper(resolve: { nil }, install: { true }, installing: {})
            XCTFail("an installer exit status cannot substitute for helper verification")
        } catch {}
    }

    func testAlreadyVerifiedPairDoesNotInstall() async throws {
        let executable = URL(fileURLWithPath: "/fixture/gen-1/metiq")
        let helper = try await OnboardingStore.discoverHelper(resolve: { executable },
            install: { XCTFail("unexpected install"); return false },
            installing: { XCTFail("unexpected installing state") })
        XCTAssertEqual(helper, executable)
    }
}
