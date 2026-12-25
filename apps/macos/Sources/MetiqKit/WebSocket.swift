import Foundation
@preconcurrency import Security

struct WebSocket: Sendable {
    static let readLimit = 16 << 20
    private let session: URLSession
    private let task: URLSessionWebSocketTask

    static func validate(_ endpoint: URL) throws {
        guard let host = endpoint.host(percentEncoded: false)?.lowercased(), !host.isEmpty,
              endpoint.user == nil, endpoint.password == nil, endpoint.query == nil, endpoint.fragment == nil else {
            throw GatewayFailure.invalidEndpoint
        }
        if endpoint.scheme == "wss" {
            // Do not let the URL loader resolve dot segments to a different binding.
            guard NativeProfile.validWSS(endpoint.absoluteString),
                  !endpoint.path.split(separator: "/").contains(where: { $0 == "." || $0 == ".." }) else {
                throw GatewayFailure.invalidEndpoint
            }
            return
        }
        let loopback = ["127.0.0.1", "::1", "[::1]", "localhost"].contains(host)
        guard endpoint.scheme == "ws", loopback else {
            throw GatewayFailure.invalidEndpoint
        }
    }

    // GatewayConnection always uses system trust. An isolated fixture can
    // supply a private root without changing the running user's trust store.
    init(_ endpoint: URL, fixtureRoot: SecCertificate? = nil) {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.httpShouldSetCookies = false
        configuration.httpCookieStorage = nil
        configuration.urlCredentialStorage = nil
        configuration.connectionProxyDictionary = [:]
        session = URLSession(configuration: configuration, delegate: NoRedirect(fixtureRoot: fixtureRoot), delegateQueue: nil)
        task = session.webSocketTask(with: endpoint)
        task.maximumMessageSize = Self.readLimit
        task.resume()
    }

    func send(_ text: String) async throws {
        try await send(.string(text))
    }

    func send(_ message: URLSessionWebSocketTask.Message) async throws {
        do { try await task.send(message) }
        catch { throw Self.failure(error, closeCode: task.closeCode) }
    }

    func receive() async throws -> GatewayFrame {
        let message: URLSessionWebSocketTask.Message
        do { message = try await task.receive() }
        catch { throw Self.failure(error, closeCode: task.closeCode) }
        guard case .string(let text) = message else { throw GatewayFailure.protocolViolation }
        guard text.utf8.count <= Self.readLimit else { throw GatewayFailure.readLimit }
        do { return try JSONDecoder().decode(GatewayFrame.self, from: Data(text.utf8)) }
        catch { throw GatewayFailure.protocolViolation }
    }

    func close() {
        task.cancel(with: .goingAway, reason: nil)
        session.invalidateAndCancel()
    }

    private static func failure(_ error: any Error, closeCode: URLSessionWebSocketTask.CloseCode) -> GatewayFailure {
        switch closeCode {
        case .messageTooBig: return .readLimit
        case .protocolError, .unsupportedData, .invalidFramePayloadData: return .protocolViolation
        case .policyViolation: return .trust
        default: break
        }
        let e = error as NSError
        if e.domain == NSPOSIXErrorDomain {
            switch POSIXErrorCode(rawValue: Int32(e.code)) {
            case .EMSGSIZE: return .readLimit
            case .ECONNRESET, .ECONNREFUSED, .ECONNABORTED, .ENETDOWN, .ENETUNREACH, .ETIMEDOUT, .EPIPE, .ENOTCONN: return .transport
            default: return .trust
            }
        }
        guard e.domain == NSURLErrorDomain else { return .trust }
        switch URLError.Code(rawValue: e.code) {
        case .dataLengthExceedsMaximum: return .readLimit
        case .timedOut, .cannotFindHost, .cannotConnectToHost, .networkConnectionLost, .notConnectedToInternet,
             .dnsLookupFailed: return .transport
        case .cancelled: return .closed
        default: return .trust
        }
    }
}

private final class NoRedirect: NSObject, URLSessionTaskDelegate {
    private let fixtureRoot: SecCertificate?

    init(fixtureRoot: SecCertificate?) { self.fixtureRoot = fixtureRoot }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping @Sendable (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        guard let fixtureRoot, challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust,
              let trust = challenge.protectionSpace.serverTrust else {
            completionHandler(.performDefaultHandling, nil)
            return
        }
        guard SecTrustSetAnchorCertificates(trust, [fixtureRoot] as CFArray) == errSecSuccess,
              SecTrustSetAnchorCertificatesOnly(trust, true) == errSecSuccess,
              SecTrustEvaluateWithError(trust, nil) else {
            completionHandler(.cancelAuthenticationChallenge, nil)
            return
        }
        completionHandler(.useCredential, URLCredential(trust: trust))
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

func encodeRequest(_ request: GatewayRequest) throws -> String {
    guard !wireTrim(request.id).isEmpty, !wireTrim(request.method).isEmpty else { throw GatewayFailure.invalidRequest }
    return String(decoding: try JSONEncoder().encode(request), as: UTF8.self)
}
