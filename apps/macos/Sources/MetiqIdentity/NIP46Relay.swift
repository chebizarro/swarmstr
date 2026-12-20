import Foundation

package struct RelaySocket: Sendable {
    private final class NoRedirect: NSObject, URLSessionTaskDelegate {
        let (ended, signal) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))

        func urlSession(_ session: URLSession, didBecomeInvalidWithError error: (any Error)?) {
            signal.yield(())
            signal.finish()
        }

        func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                        newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
            completionHandler(nil)
        }
    }

    private let session: URLSession
    private let ended: AsyncStream<Void>
    private let socket: URLSessionWebSocketTask
    let url: URL
    private let maxMessage: Int?

    package static func makeSession(resourceTimeout: TimeInterval = 120) -> URLSession {
        makeSession(resourceTimeout: resourceTimeout, delegate: NoRedirect())
    }

    private static func makeSession(resourceTimeout: TimeInterval, delegate: NoRedirect) -> URLSession {
        let config = URLSessionConfiguration.ephemeral
        config.httpShouldSetCookies = false
        config.httpCookieStorage = nil
        config.urlCredentialStorage = nil
        config.connectionProxyDictionary = [:]
        config.timeoutIntervalForRequest = 5
        config.timeoutIntervalForResource = resourceTimeout
        return URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
    }

    static func messageLimit(_ endpoint: URL) async throws -> Int? {
        struct Info: Decodable { let limitation: Limits? }
        struct Limits: Decodable { let max_message_length: Int? }
        guard var components = URLComponents(url: endpoint, resolvingAgainstBaseURL: false) else { return nil }
        components.scheme = endpoint.scheme == "wss" ? "https" : "http"
        guard let url = components.url else { return nil }
        var request = URLRequest(url: url)
        request.setValue("application/nostr+json", forHTTPHeaderField: "Accept")
        let session = makeSession()
        defer { session.invalidateAndCancel() }
        do {
            let (bytes, response) = try await session.bytes(for: request)
            guard (response as? HTTPURLResponse)?.statusCode == 200 else { return nil }
            var payload = Data()
            for try await byte in bytes {
                guard payload.count < 65_536 else { return nil }
                payload.append(byte)
            }
            let info = try? JSONDecoder().decode(Info.self, from: payload)
            return info?.limitation?.max_message_length.flatMap { $0 > 0 ? $0 : nil }
        } catch { try Task.checkCancellation(); return nil }
    }

    package init(_ endpoint: URL, maxMessage: Int?, receiveLimit: Int = 128 * 1024, resourceTimeout: TimeInterval = 120) {
        url = endpoint
        self.maxMessage = maxMessage
        let delegate = NoRedirect()
        ended = delegate.ended
        session = Self.makeSession(resourceTimeout: resourceTimeout, delegate: delegate)
        socket = session.webSocketTask(with: endpoint)
        socket.maximumMessageSize = receiveLimit
        socket.resume()
    }

    package func send(_ frame: [Any]) async throws {
        let data = try JSONSerialization.data(withJSONObject: frame, options: [.withoutEscapingSlashes])
        if let maxMessage, data.count > maxMessage { throw IdentityFailure.relayRejected("max_message_length") }
        try await socket.send(.string(String(decoding: data, as: UTF8.self)))
    }

    package func receive() async throws -> Data {
        guard case .string(let line) = try await socket.receive() else { throw IdentityFailure.invalidResponse }
        return Data(line.utf8)
    }

    package func close(normal: Bool = false) {
        socket.cancel(with: normal ? .normalClosure : .goingAway, reason: nil)
        if normal { session.finishTasksAndInvalidate() }
        else { session.invalidateAndCancel() }
    }

    package func finish() async {
        close(normal: true)
        for await _ in ended { break }
    }
}

package func signerRelayURL(_ raw: String) throws -> URL {
    guard let u = URLComponents(string: raw), let host = u.host?.lowercased(), !host.isEmpty,
          u.scheme == "wss" || (u.scheme == "ws" && ["127.0.0.1", "::1", "[::1]"].contains(host)),
          u.user == nil, u.password == nil, u.fragment == nil, u.query == nil,
          u.port.map({ (1...65535).contains($0) }) ?? true, let url = u.url else { throw IdentityFailure.invalidLink }
    return url
}

func validatedRelays(_ relays: [URL]) throws -> [URL] {
    guard (1...8).contains(relays.count) else { throw IdentityFailure.invalidLink }
    var seen = Set<URL>()
    return try relays.map { try signerRelayURL($0.absoluteString) }.filter { seen.insert($0).inserted }
}

enum RelayFrame: Decodable {
    case event(String, SignedNostrEvent), eose(String), ok(String, Bool, String), closed(String, String), auth(String), ignored

    init(from decoder: any Decoder) throws {
        var list = try decoder.unkeyedContainer()
        switch try list.decode(String.self) {
        case "EVENT": self = try .event(list.decode(String.self), list.decode(SignedNostrEvent.self))
        case "EOSE": self = try .eose(list.decode(String.self))
        case "OK": self = try .ok(list.decode(String.self), list.decode(Bool.self), list.decode(String.self))
        case "CLOSED": self = try .closed(list.decode(String.self), list.decode(String.self))
        case "AUTH": self = try .auth(list.decode(String.self))
        default: self = .ignored
        }
    }
}
