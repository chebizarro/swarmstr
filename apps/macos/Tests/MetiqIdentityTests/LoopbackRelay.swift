import CryptoKit
import Foundation
import Network
import Testing

/// Test-only HTTP/WebSocket fixture, bound to literal loopback. Starts from
/// the listener readiness callback. The script controls every relay frame.
final class LoopbackRelay: Sendable {
    private let listener: NWListener
    private let queue = DispatchQueue(label: "metiq.nip46.fixture")
    let connections: AsyncStream<NWConnection>
    private let readiness: AsyncThrowingStream<UInt16, any Error>

    init() throws {
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        let listener = try NWListener(using: parameters)
        self.listener = listener
        let (connections, accept) = AsyncStream.makeStream(of: NWConnection.self)
        let (readiness, ready) = AsyncThrowingStream.makeStream(of: UInt16.self)
        self.connections = connections; self.readiness = readiness
        listener.stateUpdateHandler = { [weak listener] state in
            switch state {
            case .ready:
                if let port = listener?.port { ready.yield(port.rawValue) }
                ready.finish()
            case .failed(let error): ready.finish(throwing: error); accept.finish()
            case .cancelled: ready.finish(); accept.finish()
            default: break
            }
        }
        listener.newConnectionHandler = { [queue] connection in
            connection.start(queue: queue)
            accept.yield(connection)
        }
        listener.start(queue: queue)
    }

    func url() async throws -> URL {
        var iterator = readiness.makeAsyncIterator()
        let port = try #require(await iterator.next())
        return try #require(URL(string: "ws://127.0.0.1:\(port)/"))
    }

    func socket() async throws -> FixtureSocket {
        var iterator = connections.makeAsyncIterator()
        // Expect a real NIP-11 probe before subscription.
        let http = FixtureSocket(try #require(await iterator.next()))
        try await http.serveInfo()
        let socket = FixtureSocket(try #require(await iterator.next()))
        do { try await socket.upgrade(); return socket }
        catch { await socket.close(); throw error }
    }

    func close() { listener.cancel() }
}

actor FixtureSocket {
    private let connection: NWConnection
    private var buffer = Data()
    init(_ connection: NWConnection) { self.connection = connection }
    deinit { connection.cancel() }
    func close() { connection.cancel() }

    private func receive() async throws -> Data {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                connection.receive(minimumIncompleteLength: 1, maximumLength: 65536) { data, _, _, error in
                    if let error { continuation.resume(throwing: error) }
                    else if let data, !data.isEmpty { continuation.resume(returning: data) }
                    else { continuation.resume(throwing: URLError(.networkConnectionLost)) }
                }
            }
        } onCancel: { [connection] in connection.cancel() }
    }

    private func send(_ data: Data) async throws {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
            connection.send(content: data, completion: .contentProcessed { error in
                if let error { continuation.resume(throwing: error) }
                else { continuation.resume() }
            })
        }
    }

    private func header() async throws -> String {
        let end = Data("\r\n\r\n".utf8)
        while buffer.range(of: end) == nil {
            buffer.append(try await receive())
            guard buffer.count < 16384 else { throw URLError(.badServerResponse) }
        }
        let range = buffer.range(of: end)!
        let header = String(decoding: buffer[..<range.lowerBound], as: UTF8.self)
        buffer.removeSubrange(..<range.upperBound)
        return header
    }

    func serveInfo() async throws {
        defer { close() }
        let request = try await header()
        #expect(request.lowercased().contains("accept: application/nostr+json"))
        let body = #"{"supported_nips":[1,42]}"#
        try await send(Data("HTTP/1.1 200 OK\r\nContent-Type: application/nostr+json\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)".utf8))
    }

    func upgrade() async throws {
        let request = try await header()
        let key = try #require(request.components(separatedBy: "\r\n").first { $0.lowercased().hasPrefix("sec-websocket-key:") })
        let raw = key.split(separator: ":", maxSplits: 1)[1].trimmingCharacters(in: .whitespaces)
        let digest = Insecure.SHA1.hash(data: Data((raw + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").utf8))
        try await send(Data("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: \(Data(digest).base64EncodedString())\r\n\r\n".utf8))
    }

    private func take(_ n: Int) async throws -> [UInt8] {
        while buffer.count < n { buffer.append(try await receive()) }
        let value = Array(buffer.prefix(n)); buffer.removeFirst(n)
        return value
    }

    func read() async throws -> Data {
        let header = try await take(2)
        guard header[0] == 0x81, header[1] & 0x80 != 0 else { throw URLError(.badServerResponse) }
        var count = Int(header[1] & 0x7f)
        if count == 126 { let bytes = try await take(2); count = Int(bytes[0]) * 256 + Int(bytes[1]) }
        guard count != 127 || header[1] == 0xfe else { throw URLError(.badServerResponse) }
        let mask = try await take(4)
        return Data(try await take(count).enumerated().map { $0.element ^ mask[$0.offset % 4] })
    }

    func frame(_ data: Data) async throws {
        let n = data.count
        guard n <= 65535 else { throw URLError(.badServerResponse) }
        let header: [UInt8] = n < 126 ? [0x81, UInt8(n)] : [0x81, 126, UInt8(n >> 8), UInt8(n & 255)]
        try await send(Data(header) + data)
    }
}
