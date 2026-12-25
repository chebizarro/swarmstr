import AppKit
import WebKit

/// Native owners retain the host for the lifetime of its view. Static content
/// is a one-document component, not a browser or a gateway transport.
@MainActor
final class WebComponentHost: NSObject, WKNavigationDelegate, WKUIDelegate {
    static var engineAvailable: Bool { NSClassFromString("WKWebView") != nil }

    private let webView: WKWebView
    var view: NSView { webView }
    private var loadingInitialDocument = true

    static func makeStatic(html: String) async throws -> WebComponentHost? {
        guard engineAvailable else { return nil }
        // The rule list stores no website data. Do not leave compiled policy
        // artifacts in the user's default store (including when used in tests).
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: directory) }
        guard let store = WKContentRuleListStore(url: directory),
              let blocker = try await store.compileContentRuleList(
            forIdentifier: "MetiqStaticWebComponentV1",
            encodedContentRuleList: #"""
                [{"trigger":{"url-filter":".*"},"action":{"type":"block"}},
                 {"trigger":{"url-filter":"^about:blank$"},"action":{"type":"ignore-previous-rules"}},
                 {"trigger":{"url-filter":"^data:"},"action":{"type":"ignore-previous-rules"}}]
                """#
        ) else { return nil }
        return WebComponentHost(html: html, blocker: blocker)
    }

    private init(html: String, blocker: WKContentRuleList) {
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = .nonPersistent()
        configuration.defaultWebpagePreferences.allowsContentJavaScript = false
        configuration.preferences.javaScriptCanOpenWindowsAutomatically = false
        configuration.userContentController.add(blocker)
        webView = WKWebView(frame: .zero, configuration: configuration)
        super.init()
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.loadHTMLString("""
            <!doctype html><meta charset=utf-8>
            <meta http-equiv=Content-Security-Policy content="default-src 'none'; img-src data:;
            style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
            \(html)
            """, baseURL: nil)
    }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        let url = action.request.url
        if loadingInitialDocument {
            loadingInitialDocument = false
            if action.navigationType == .other, action.targetFrame?.isMainFrame == true,
               url?.absoluteString == "about:blank" { return .allow }
        }
        if action.targetFrame?.isMainFrame == true, action.sourceFrame.isMainFrame,
           action.navigationType == .linkActivated, !action.shouldPerformDownload,
           let url, url.scheme == "https", url.host?.isEmpty == false,
           url.user == nil, url.password == nil {
            NSWorkspace.shared.open(url)
        }
        return .cancel
    }

    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse) async -> WKNavigationResponsePolicy {
        response.isForMainFrame && response.response.url?.absoluteString == "about:blank" &&
            response.response.mimeType == "text/html" ? .allow : .cancel
    }

    func webView(_ webView: WKWebView, requestMediaCapturePermissionFor origin: WKSecurityOrigin,
                 initiatedByFrame frame: WKFrameInfo, type: WKMediaCaptureType,
                 decisionHandler: @escaping @MainActor (WKPermissionDecision) -> Void) {
        decisionHandler(.deny)
    }
}
