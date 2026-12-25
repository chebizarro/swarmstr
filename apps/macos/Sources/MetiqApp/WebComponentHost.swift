import AppKit
import MetiqKit
import WebKit

/// Native owners retain the host for the lifetime of its view. Static content
/// is a one-document component, not a browser or a gateway transport.
@MainActor
final class WebComponentHost: NSObject, WKNavigationDelegate, WKUIDelegate {
    static var engineAvailable: Bool { NSClassFromString("WKWebView") != nil }

    private let webView: WKWebView
    var view: NSView { webView }
    private var loadingInitialDocument = true
    private let document: URL
    private let scripted: Bool

    /// W9.6 accepts HTML bytes only for MCP. A board must use the exact
    /// daemon-issued frame URL; no Authorization headers are installed.
    static func makeScripted(
        _ content: ScriptedContent, grantedOrigins: [URL],
        authorize: @escaping (DesktopContract.Feature) -> Bool,
        handle: @escaping @MainActor (WebComponentBridge.Request) async throws -> Any?
    ) async throws -> WebComponentHost? {
        guard engineAvailable else { return nil }
        let document: URL
        let kind: WebComponentBridge.Kind
        let html: String?
        switch content {
        case .mcp(let bytes):
            guard let url = URL(string: "metiq-component://\(UUID().uuidString.lowercased())/index") else { return nil }
            (document, kind, html) = (url, .mcp, bytes)
        case .board(let url):
            guard Self.networkOrigin(url) != nil, url.fragment == nil,
                  let parts = URLComponents(url: url, resolvingAgainstBaseURL: false),
                  parts.percentEncodedPath.range(of: #"^/__metiq__/board/[^/]+/[^/]+/index\.html$"#, options: .regularExpression) != nil,
                  let items = parts.queryItems, items.count == 1, items[0].name == "bt",
                  items[0].value?.isEmpty == false else { return nil }
            (document, kind, html) = (url, .board, nil)
        }
        let origins = Set(grantedOrigins.compactMap { url -> String? in
            guard url.path.isEmpty || url.path == "/", url.query == nil, url.fragment == nil else { return nil }
            return Self.networkOrigin(url)
        })
        var allowed = ["^" + NSRegularExpression.escapedPattern(for: document.absoluteString) + "$", "^data:"]
        allowed += origins.map { "^" + NSRegularExpression.escapedPattern(for: $0) + "/" }
        guard let blocker = try await compileBlocker(allowed: allowed) else { return nil }
        let bridge = WebComponentBridge(kind: kind, document: document, authorize: authorize, handle: handle)
        return WebComponentHost(html: html, blocker: blocker, document: document, bridge: bridge,
                                connectSources: origins.sorted().joined(separator: " "))
    }

    enum ScriptedContent {
        case mcp(String)
        case board(URL)
    }

    private static func networkOrigin(_ url: URL) -> String? {
        guard let scheme = url.scheme, let host = url.host?.lowercased(),
              host.range(of: #"^[a-z0-9.-]+$"#, options: .regularExpression) != nil,
              url.user == nil, url.password == nil,
              scheme == "https" || (scheme == "http" && host == "127.0.0.1") else { return nil }
        let port = url.port.flatMap { $0 == (scheme == "https" ? 443 : 80) ? nil : $0 }
        return "\(scheme)://\(host)" + (port.map { ":\($0)" } ?? "")
    }

    static func makeStatic(html: String) async throws -> WebComponentHost? {
        guard engineAvailable else { return nil }
        guard let blocker = try await compileBlocker(allowed: ["^about:blank$", "^data:"]) else { return nil }
        return WebComponentHost(html: html, blocker: blocker, document: URL(string: "about:blank")!)
    }

    private static func compileBlocker(allowed: [String]) async throws -> WKContentRuleList? {
        // The rule list stores no website data. Do not leave compiled policy
        // artifacts in the user's default store (including when used in tests).
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: directory) }
        guard let store = WKContentRuleListStore(url: directory) else { return nil }
        let rules = [["trigger": ["url-filter": ".*"], "action": ["type": "block"]]] + allowed.map {
            ["trigger": ["url-filter": $0, "url-filter-is-case-sensitive": true],
             "action": ["type": "ignore-previous-rules"]]
        }
        let json = String(decoding: try JSONSerialization.data(withJSONObject: rules), as: UTF8.self)
        return try await store.compileContentRuleList(forIdentifier: "MetiqWebComponentV2", encodedContentRuleList: json)
    }

    private init(html: String?, blocker: WKContentRuleList, document: URL, bridge: WebComponentBridge? = nil,
                 connectSources: String = "") {
        self.document = document
        scripted = bridge != nil
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = .nonPersistent()
        configuration.defaultWebpagePreferences.allowsContentJavaScript = bridge != nil
        if let bridge {
            configuration.defaultWebpagePreferences.isLockdownModeEnabled = true
            let world = WKContentWorld.world(name: "Metiq Web Component")
            configuration.userContentController.addScriptMessageHandler(bridge, contentWorld: world, name: WebComponentBridge.channel)
            configuration.userContentController.addUserScript(WKUserScript(source: #"""
                window.addEventListener('message', async (event) => {
                    if (event.source !== window) return;
                    try {
                        const reply = await window.webkit.messageHandlers.metiqComponent.postMessage(event.data);
                        if (Array.isArray(reply)) {
                            for (const notification of reply) window.postMessage(notification, '*');
                        } else if (reply !== null) window.postMessage(reply, '*');
                    } catch { /* Rejected by the native bridge. */ }
                });
                """#, injectionTime: .atDocumentStart, forMainFrameOnly: true, in: world))
            if let html {
                let csp = "default-src 'none'; script-src 'unsafe-inline'; img-src data:; style-src 'unsafe-inline'; " +
                    "base-uri 'none'; form-action 'none'; connect-src " + (connectSources.isEmpty ? "'none'" : connectSources)
                configuration.setURLSchemeHandler(ComponentDocument(url: document, html: html, csp: csp),
                                                  forURLScheme: "metiq-component")
            }
        }
        configuration.preferences.javaScriptCanOpenWindowsAutomatically = false
        configuration.userContentController.add(blocker)
        webView = WKWebView(frame: .zero, configuration: configuration)
        super.init()
        webView.navigationDelegate = self
        webView.uiDelegate = self
        bridge?.view = webView
        if bridge != nil {
            webView.load(URLRequest(url: document, cachePolicy: .reloadIgnoringLocalCacheData))
        } else if let html {
            webView.loadHTMLString("""
            <!doctype html><meta charset=utf-8>
            <meta http-equiv=Content-Security-Policy content="default-src 'none'; img-src data:;
            style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
            \(html)
            """, baseURL: nil)
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        let url = action.request.url
        if loadingInitialDocument {
            loadingInitialDocument = false
            if action.navigationType == .other, action.targetFrame?.isMainFrame == true,
               url == document { return .allow }
        }
        if action.targetFrame?.isMainFrame == true, action.sourceFrame.isMainFrame,
           action.navigationType == .linkActivated, !action.shouldPerformDownload,
           let url, url.scheme == "https", url.host?.isEmpty == false,
           url.user == nil, url.password == nil {
            if !scripted {
                NSWorkspace.shared.open(url)
            } else if let window = webView.window, window.attachedSheet == nil {
                // WKNavigationAction has no public trusted-user-gesture bit.
                // Require confirmation outside the document before opening it.
                let alert = NSAlert()
                alert.messageText = "Open Link in Browser?"
                alert.informativeText = url.host ?? ""
                alert.addButton(withTitle: "Cancel")
                alert.addButton(withTitle: "Open Link")
                alert.beginSheetModal(for: window) { response in
                    if response == .alertSecondButtonReturn { NSWorkspace.shared.open(url) }
                }
            }
        }
        return .cancel
    }

    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse) async -> WKNavigationResponsePolicy {
        response.isForMainFrame && response.response.url == document &&
            response.response.mimeType == "text/html" ? .allow : .cancel
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor ([URL]?) -> Void) {
        completionHandler(nil)
    }

    func webView(_ webView: WKWebView, requestMediaCapturePermissionFor origin: WKSecurityOrigin,
                 initiatedByFrame frame: WKFrameInfo, type: WKMediaCaptureType,
                 decisionHandler: @escaping @MainActor (WKPermissionDecision) -> Void) {
        decisionHandler(.deny)
    }
}

@MainActor
private final class ComponentDocument: NSObject, WKURLSchemeHandler {
    let url: URL
    let bytes: Data
    let csp: String

    init(url: URL, html: String, csp: String) {
        self.url = url
        bytes = Data(html.utf8)
        self.csp = csp
    }

    func webView(_ webView: WKWebView, start urlSchemeTask: any WKURLSchemeTask) {
        guard urlSchemeTask.request.url == url, urlSchemeTask.request.httpMethod == "GET",
              let response = HTTPURLResponse(url: url, statusCode: 200, httpVersion: nil,
                headerFields: ["Content-Type": "text/html; charset=utf-8", "Content-Security-Policy": csp,
                               "Cache-Control": "no-store", "Referrer-Policy": "no-referrer"]) else {
            urlSchemeTask.didFailWithError(URLError(.unsupportedURL))
            return
        }
        urlSchemeTask.didReceive(response)
        urlSchemeTask.didReceive(bytes)
        urlSchemeTask.didFinish()
    }

    func webView(_ webView: WKWebView, stop urlSchemeTask: any WKURLSchemeTask) { }
}
