import MetiqKit
import Network
import WebKit
import XCTest
@testable import MetiqApp

final class WebComponentHostTests: XCTestCase {
    private static let traceRoot = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .appending(path: "docs/protocols/schema/gateway-v4/traces/desktop-w9.1")

    private func trace(_ name: String) throws -> [String] {
        try String(contentsOf: Self.traceRoot.appending(path: name + "-bridge.jsonl"), encoding: .utf8)
            .split(separator: "\n").map { row in
                let object = try JSONSerialization.jsonObject(with: Data(row.utf8)) as? [String: Any]
                let message = try XCTUnwrap(object?["message"])
                return String(decoding: try JSONSerialization.data(withJSONObject: message), as: UTF8.self)
            }
    }

    @MainActor
    private func waitForTitle(_ expected: String, on view: WKWebView) async {
        let loaded = expectation(description: expected)
        let observation = view.observe(\.title, options: [.initial, .new]) { _, value in
            if value.newValue == expected { loaded.fulfill() }
        }
        await fulfillment(of: [loaded], timeout: 10)
        withExtendedLifetime(observation) { }
    }

    @MainActor
    func testWebBridgeRejectsUnknownVerb() async throws {
        let mcp = try trace("mcp")
        let reply = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(mcp[1].utf8)) as? [String: Any])
        var verbs: [WebComponentBridge.Verb] = []
        let component = try await WebComponentHost.makeScripted(.mcp("""
            <script>
            addEventListener('message', e => {
                if (e.data.result?.protocolVersion === '2026-01-26') {
                    postMessage(\(mcp[2]), '*');
                    document.title = 'MCP trace response';
                }
            });
            postMessage({jsonrpc:'2.0', id:99, method:'gateway/call', params:{}}, '*');
            postMessage(\(mcp[0]), '*');
            </script>
            """), grantedOrigins: [], authorize: { $0 == .feature_mcp_app_read }) { request in
                verbs.append(request.verb)
                return request.verb == .initialize ? reply : nil
            }
        let host = try XCTUnwrap(component)
        let view = try XCTUnwrap(host.view as? WKWebView)
        await waitForTitle("MCP trace response", on: view)
        XCTAssertTrue(verbs.first == .initialize)
        XCTAssertFalse(verbs.contains { $0 != .initialize && $0 != .initialized })
        withExtendedLifetime(host) { }
    }

    @MainActor
    func testMcpAppReadOnlyViewCannotCallTool() async throws {
        let expiry = JSONValue.integer(Int64(Date.now.addingTimeInterval(60).timeIntervalSince1970 * 1000))
        let reference = try XCTUnwrap(McpAppReference(.object([
            "sessionKey": .string("session"), "viewId": .string("view"), "expiresAtMs": expiry
        ])))
        var methods: [DesktopContract.Method] = []
        var now = Date.now
        let bridge = try McpAppSession(app: reference, payload: .object([
            "expiresAtMs": expiry, "messageSupported": .bool(false), "updateModelContextSupported": .bool(false),
            "toolResultPayload": .object(["structuredContent": .object(["result": .string("clock")])])
        ]), now: { now }, available: { _ in true }) { rpc, params in
            methods.append(rpc.method)
            XCTAssertEqual(params["sessionKey"], .string("session"))
            XCTAssertEqual(params["viewId"], .string("view"))
            XCTAssertEqual(params["uri"], .string("ui://clock/view"))
            return .object(["contents": .array([])])
        }
        let initialize = try trace("mcp")[0]
        let component = try await WebComponentHost.makeScripted(.mcp("""
            <script>
            const received = new Set();
            const send = (id, method, params) => postMessage({jsonrpc:'2.0', id, method, params}, '*');
            addEventListener('message', ({data}) => {
                if (data.id === 1 && data.result?.protocolVersion === '2026-01-26')
                    postMessage({jsonrpc:'2.0',method:'ui/notifications/initialized'}, '*');
                if (data.method === 'ui/notifications/tool-result' && data.params.structuredContent.result === 'clock') {
                    send(2, 'tools/call', {name:'write'});
                    send(3, 'ui/update-model-context', {content:[{type:'text',text:'write'}]});
                    send(4, 'resources/read', {uri:'ui://clock/view'});
                }
                if ((data.id === 2 || data.id === 3) && data.error?.message === 'View is read-only') received.add(data.id);
                if (data.id === 4 && Array.isArray(data.result?.contents)) received.add(4);
                if (received.size === 3) document.title = 'read-only verified';
            });
            postMessage(\(initialize), '*');
            </script>
            """), grantedOrigins: [], authorize: { _ in true }) { await bridge.dispatch($0) }
        let host = try XCTUnwrap(component)
        await waitForTitle("read-only verified", on: try XCTUnwrap(host.view as? WKWebView))
        XCTAssertEqual(methods, [.method_mcp_app_readResource])
        now = bridge.expiresAt
        let denied = await bridge.dispatch(.init(verb: .readResource, id: 5, params: ["uri": "ui://clock/view"])) as? [String: Any]
        XCTAssertNotNil(denied?["error"])
        XCTAssertEqual(methods.count, 1)
    }

    @MainActor
    func testBoardTraceRoundTrip() async throws {
        try await boardRoundTrip(foreignMessage: false)
    }

    @MainActor
    func testBoardFrameBridgeRejectsForeignFrame() async throws {
        try await boardRoundTrip(foreignMessage: true)
    }

    @MainActor
    private func boardRoundTrip(foreignMessage: Bool) async throws {
        let board = try trace("board")
        let path = "/__metiq__/board/test/widget/index.html?bt=fixture-ticket"
        let page = """
            <iframe id="other" title="Foreign sender fixture"></iframe>
            <script>
            const messages = [\(board[0]),\(board[2]),\(board[4]),\(board[6])];
            let n = 0;
            addEventListener('message', e => {
                if (e.data.source !== 'metiq-board-host' || e.data.id !== messages[n].id || !e.data.ok) return;
                if (++n === messages.length) document.title = 'board trace complete';
                else parent.postMessage(messages[n], '*');
            });
            if (\(foreignMessage)) {
                const other = document.getElementById('other').contentWindow;
                if (!other || other === window) throw Error('Missing separate frame');
                dispatchEvent(new MessageEvent('message', {data: {...messages[0], id: 'foreign'}, source: other}));
            }
            parent.postMessage(messages[0], '*');
            </script>
            """
        let server = try await FixtureHTTP.start(body: page, path: path,
            headers: "Content-Type: text/html; charset=utf-8\r\n" +
                "Content-Security-Policy: default-src 'none'; script-src 'unsafe-inline'; sandbox allow-scripts\r\n")
        defer { server.listener.cancel() }
        let url = try XCTUnwrap(URL(string: "http://127.0.0.1:\(server.port)" + path))
        var count = 0
        let component = try await WebComponentHost.makeScripted(.board(url), grantedOrigins: [],
            authorize: { $0 == .feature_board_frame }) { request in
                let id = try XCTUnwrap(request.id as? String)
                count += 1
                let index = try XCTUnwrap(Int(id))
                guard index < 4 else { return nil }
                return try JSONSerialization.jsonObject(with: Data(board[index * 2 + 1].utf8)) as? [String: Any]
            }
        let host = try XCTUnwrap(component)
        let view = try XCTUnwrap(host.view as? WKWebView)
        await waitForTitle("board trace complete", on: view)
        XCTAssertEqual(count, 4)
        XCTAssertEqual(server.requests, 1)
        withExtendedLifetime(host) { }
    }

    @MainActor
    func testWebComponentNavigationLocked() async throws {
        let component = try await WebComponentHost.makeScripted(.mcp("""
            <script>location.assign('https://foreign.invalid/'); document.title = 'still in component';</script>
            """), grantedOrigins: [], authorize: { _ in false }, handle: { _ in nil })
        let host = try XCTUnwrap(component)
        let view = try XCTUnwrap(host.view as? WKWebView)
        await waitForTitle("still in component", on: view)
        XCTAssertEqual(view.url?.scheme, "metiq-component")
        XCTAssertFalse(view.canGoBack)
        withExtendedLifetime(host) { }
    }

    @MainActor
    func testWebComponentCannotReadCredentials() async throws {
        let component = try await WebComponentHost.makeScripted(.mcp("""
            <script>
            let noCookies; try { noCookies = !document.cookie; } catch { noCookies = true; }
            document.title = noCookies && typeof RTCPeerConnection === 'undefined' &&
                !('gateway' in window) && !document.URL.includes('credential') ? 'isolated' : 'unexpected exposure';
            </script>
            """), grantedOrigins: [], authorize: { _ in false }, handle: { _ in nil })
        let host = try XCTUnwrap(component)
        let view = try XCTUnwrap(host.view as? WKWebView)
        await waitForTitle("isolated", on: view)
        XCTAssertFalse(view.configuration.websiteDataStore.isPersistent)
        withExtendedLifetime(host) { }
    }
    @MainActor
    func testWebComponentNetworkDeniedByDefault() async throws {
        let allowed = try await FixtureHTTP.start()
        let denied = try await FixtureHTTP.start()
        defer { allowed.listener.cancel(); denied.listener.cancel() }
        let mcp = """
            <script>
            const allowed = 'http://127.0.0.1:\(allowed.port)/fixture';
            const denied = 'http://127.0.0.1:\(denied.port)/fixture';
            const xhr = url => new Promise(resolve => {
                const x = new XMLHttpRequest(); x.onload = () => resolve(x.status === 200);
                x.onerror = () => resolve(false); x.open('GET', url); x.send();
            });
            const socket = url => new Promise(resolve => {
                try {
                    const s = new WebSocket(url.replace('http:', 'ws:'));
                    s.onerror = () => resolve(false); s.onopen = () => { s.close(); resolve(true); };
                } catch { resolve(false); }
            });
            const img = url => new Promise(resolve => {
                const i = new Image(); i.onerror = () => resolve(false); i.onload = () => resolve(true); i.src = url;
            });
            const frame = document.createElement('iframe'); frame.src = denied;
            document.documentElement.append(frame);
            (async () => {
                const values = await Promise.all([
                    fetch(denied).then(() => true, () => false), xhr(denied), socket(denied), img(denied),
                    fetch(allowed).then(r => r.ok, () => false), xhr(allowed)
                ]);
                document.title = JSON.stringify(values);
            })();
            </script>
            """
        let origin = try XCTUnwrap(URL(string: "http://127.0.0.1:\(allowed.port)"))
        let component = try await WebComponentHost.makeScripted(.mcp(mcp), grantedOrigins: [origin],
            authorize: { _ in false }, handle: { _ in nil })
        let host = try XCTUnwrap(component)
        let view = try XCTUnwrap(host.view as? WKWebView)
        await waitForTitle("[false,false,false,false,true,true]", on: view)
        XCTAssertEqual(denied.requests, 0)
        XCTAssertEqual(allowed.requests, 2)
        withExtendedLifetime(host) { }
    }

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

private final class FixtureHTTP: @unchecked Sendable {
    let listener: NWListener
    private let queue = DispatchQueue(label: "metiq.web-component-fixture")
    private var count = 0
    var requests: Int { queue.sync { count } }
    var port: UInt16 { listener.port!.rawValue }

    private init(body: String, path: String?, headers: String) throws {
        let params = NWParameters.tcp
        params.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: params)
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else { connection.cancel(); return }
            count += 1
            connection.start(queue: queue)
            connection.receive(minimumIncompleteLength: 1, maximumLength: 8192) { bytes, _, _, _ in
                let valid = path.map { String(decoding: bytes ?? Data(), as: UTF8.self).hasPrefix("GET \($0) HTTP/") } ?? true
                let payload = valid ? body : ""
                let reply = "HTTP/1.1 \(valid ? "200 OK" : "404 Not Found")\r\n\(headers)Content-Length: \(payload.utf8.count)\r\n" +
                    "Access-Control-Allow-Origin: *\r\nConnection: close\r\n\r\n" + payload
                connection.send(content: Data(reply.utf8), completion: .contentProcessed { _ in connection.cancel() })
            }
        }
    }

    static func start(body: String = "ok", path: String? = nil,
                      headers: String = "Content-Type: text/plain\r\n") async throws -> FixtureHTTP {
        let fixture = try FixtureHTTP(body: body, path: path, headers: headers)
        let updates = AsyncThrowingStream<Void, Error> { events in
            fixture.listener.stateUpdateHandler = { state in
                switch state {
                case .ready: events.yield(()); events.finish()
                case .failed(let error): events.finish(throwing: error)
                default: break
                }
            }
        }
        fixture.listener.start(queue: fixture.queue)
        for try await _ in updates { return fixture }
        throw URLError(.cannotConnectToHost)
    }
}
