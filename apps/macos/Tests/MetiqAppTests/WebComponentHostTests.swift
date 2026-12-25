import WebKit
import XCTest
@testable import MetiqApp

final class WebComponentHostTests: XCTestCase {
    @MainActor
    func testStaticDocumentLoadsInItsOwnNonpersistentStore() async throws {
        let component = try await WebComponentHost.makeStatic(html: """
            <title>Static preview</title><script>document.title = 'script ran'</script>
            """)
        let host = try XCTUnwrap(component)
        let view = try XCTUnwrap(host.view as? WKWebView)
        let other = try await WebComponentHost.makeStatic(html: "<p>Another preview</p>")
        let second = try XCTUnwrap(other?.view as? WKWebView)
        let title = expectation(description: "WebKit rendered the static document")
        let observation = view.observe(\.title, options: [.initial, .new]) { _, value in
            if value.newValue == "Static preview" { title.fulfill() }
        }
        await fulfillment(of: [title], timeout: 10)
        withExtendedLifetime(observation) { }
        XCTAssertEqual(view.title, "Static preview")
        XCTAssertEqual(view.url?.absoluteString, "about:blank")
        XCTAssertFalse(view.configuration.websiteDataStore.isPersistent)
        XCTAssertFalse(view.configuration.websiteDataStore === second.configuration.websiteDataStore)
        XCTAssertFalse(view.configuration.defaultWebpagePreferences.allowsContentJavaScript)
    }
}
