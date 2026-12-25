import Foundation
import Testing
@testable import MetiqKit
@testable import MetiqApp

private actor Wire: OperatorConnection {
    nonisolated let generation = UUID()
    nonisolated let grant: GatewayGrant
    private let stream = AsyncThrowingStream<GatewayEvent, any Error>.makeStream()
    private let receipt: AsyncStream<String>.Continuation

    init(_ receipt: AsyncStream<String>.Continuation) throws {
        self.receipt = receipt
        let rule = DesktopContract.features[.feature_talk_relay]!
        let hello: [String: Any] = [
            "type": "hello-ok", "protocol": 4, "server": ["connId": "voice", "version": rule.minimumDaemonBuild!],
            "auth": ["role": "operator", "scopes": ["operator.admin", "operator.read", "operator.write"]],
            "features": ["methods": rule.methods.map(\.rawValue), "events": rule.events.map(\.rawValue),
                         "methodDescriptors": rule.methods.map { ["name": $0.rawValue, "scope": DesktopContract.methods[$0]!.scope!] }]
        ]
        grant = try GatewayGrant(hello: JSONDecoder().decode(Hello.self, from: JSONSerialization.data(withJSONObject: hello)))
    }

    func subscribe(_ names: [String], buffer: Int) async throws -> AsyncThrowingStream<GatewayEvent, any Error> { stream.stream }
    func chatHistory(session: String, previous: ChatHistorySnapshot?) async throws -> ChatHistory { throw GatewayFailure.unsupported }
    func call(_ method: String, params: JSONValue?) async throws -> JSONValue? {
        if method == "talk.session.create" {
            let pcm: JSONValue = .object(["encoding": .string("pcm16"), "sampleRateHz": .integer(24000), "channels": .integer(1)])
            return .object(["sessionId": .string("talk"), "inputAudio": pcm, "outputAudio": pcm])
        }
        if method == "talk.config" { return .object([:]) }
        receipt.yield(method)
        if method == "talk.session.appendAudio" { receipt.yield(params?["audioBase64"]?.string ?? "") }
        return .object(["cancelled": .bool(true)])
    }
    func close() async { stream.continuation.finish(); receipt.finish() }
    func play(_ data: Data) {
        stream.continuation.yield(GatewayEvent(generation: generation, push: GatewayPush(
            name: "talk.session.audio", payload: .object(["sessionId": .string("talk"),
                "format": .string("pcm16"), "audioBase64": .string(data.base64EncodedString())]), sequence: nil, stateVersion: nil)))
    }
}

@MainActor private final class Device: TalkAudioDevice {
    var input = AsyncThrowingStream<Data, any Error>.makeStream()
    var hasPlayback: Bool { !playback.isEmpty }
    var playback: [Data] = []
    let receipt: AsyncStream<String>.Continuation
    init(_ receipt: AsyncStream<String>.Continuation) { self.receipt = receipt }
    func configure(input: TalkPCM, output: TalkPCM?) throws { receipt.yield("ready") }
    func capture() throws -> AsyncThrowingStream<Data, any Error> {
        input = AsyncThrowingStream<Data, any Error>.makeStream()
        receipt.yield("capture")
        return input.stream
    }
    func stopCapture() { input.continuation.finish() }
    func play(_ data: Data) throws { playback.append(data); receipt.yield("play") }
    func flush() { playback.removeAll(); receipt.yield("flush") }
    func close() { stopCapture(); flush() }
}

@MainActor private func fixture() async throws -> (TalkMode, Wire, Device, AsyncStream<String>.Iterator) {
    let receipt = AsyncStream<String>.makeStream()
    let wire = try Wire(receipt.continuation)
    let device = Device(receipt.continuation)
    let profile = try NativeProfile(id: UUID(), transport: .local, endpoint: "ws://127.0.0.1:1/ws", credentialRef: UUID())
    let talk = TalkMode(profile: profile, dial: { _ in wire }, audio: { device }, permit: { true })
    var steps = receipt.stream.makeAsyncIterator()
    talk.start()
    #expect(await steps.next(isolation: #isolation) == "ready")
    return (talk, wire, device, steps)
}

@Test(.timeLimit(.minutes(1)), arguments: [false, true]) @MainActor
func TalkBargeInFlushesPlayback(speech: Bool) async throws {
    let (talk, wire, device, trace) = try await fixture()
    defer { talk.stop() }
    var steps = trace
    await wire.play(Data([0, 1]))
    #expect(await steps.next(isolation: #isolation) == "play")
    #expect(await steps.next(isolation: #isolation) == "capture")
    #expect(device.playback.count == 1)
    if speech {
        device.input.continuation.yield(Data(repeating: 0, count: 1920))
        #expect(device.hasPlayback)
        var pcm = Data()
        for i in 0..<960 {
            let amplitude: Int16 = i % 80 < 40 ? 4000 : -4000
            let sample = UInt16(bitPattern: amplitude)
            pcm.append(UInt8(truncatingIfNeeded: sample))
            pcm.append(UInt8(sample >> 8))
        }
        device.input.continuation.yield(pcm)
        device.input.continuation.yield(pcm)
    } else {
        talk.interrupt()
    }
    #expect(await steps.next(isolation: #isolation) == "flush")
    #expect(await steps.next(isolation: #isolation) == "talk.session.cancelOutput")
    #expect(device.playback.isEmpty)
}

@Test(.timeLimit(.minutes(1))) @MainActor func TalkAudioNeverPersisted() async throws {
    let (talk, _, device, trace) = try await fixture()
    defer { talk.stop() }
    var steps = trace
    let key = DesktopHotkey(talkAction: talk.setGlobalPressed)
    defer { key.stop() }
    #expect(key.configure(3, register: { $0 == 3 })?.contains("Hold") == true)
    key.dispatch(pressed: true)
    for event in ["flush", "talk.session.cancelOutput", "talk.session.startTurn", "capture"] {
        #expect(await steps.next(isolation: #isolation) == event)
    }
    let first = Data(repeating: 0x49, count: 32768)
    let second = Data([0x55, 0xab])
    device.input.continuation.yield(first + second)
    for chunk in [first, second] {
        #expect(await steps.next(isolation: #isolation) == "talk.session.appendAudio")
        #expect(await steps.next(isolation: #isolation) == chunk.base64EncodedString())
    }
    key.dispatch(pressed: false)
    #expect(await steps.next(isolation: #isolation) == "talk.session.endTurn")
}

@Test @MainActor func TalkGlobalShortcutConflictExplainsF8() {
    var edges: [Bool] = []
    let shortcut = DesktopHotkey(talkAction: { edges.append($0) })
    #expect(shortcut.configure(4, register: { _ in false })?.contains("F8") == true)
    shortcut.dispatch(pressed: true)
    #expect(edges.isEmpty)
    #expect(shortcut.configure(5, register: { $0 == 5 })?.contains("Hold") == true)
    shortcut.dispatch(pressed: true)
    shortcut.dispatch(pressed: true)
    shortcut.stop()
    #expect(edges == [true, false])
}

@MainActor private final class WakeProbe: WakeDetector {
    var match: (() -> Void)?
    var frames = 0
    let receipts: AsyncStream<String>.Continuation
    init(_ receipts: AsyncStream<String>.Continuation) { self.receipts = receipts }
    func start(match: @escaping @MainActor () -> Void, failed: @escaping @MainActor () -> Void) throws { self.match = match }
    func feed(_ pcm: Data) throws { frames += 1; receipts.yield("local") }
    func stop() { receipts.yield("detector stopped") }
}

@Test(.timeLimit(.minutes(1))) @MainActor func WakeWordAudioStaysOnDevice() async {
    let events = AsyncStream<String>.makeStream()
    var receipt = events.stream.makeAsyncIterator()
    let device = Device(events.continuation)
    let detector = WakeProbe(events.continuation)
    let wake = WakeListener(audio: { device }, detector: { detector })
    var gatewaySends = 0
    wake.bind(.init(profile: UUID(), owner: ObjectIdentifier(device), generation: UUID())) { gatewaySends += 1 }
    wake.setLocked(false)
    #expect(!wake.listening)
    wake.setEnabled(true)
    #expect(wake.listening)
    #expect(await receipt.next() == "ready")
    #expect(await receipt.next() == "capture")
    device.input.continuation.yield(Data([1, 0, 2, 0]))
    #expect(await receipt.next() == "local")
    #expect(detector.frames == 1)
    #expect(gatewaySends == 0)
    detector.match?()
    #expect(!wake.listening)
    #expect(gatewaySends == 1)
    #expect(await receipt.next() == "detector stopped")
    #expect(await receipt.next() == "flush")
    detector.match?()
    #expect(gatewaySends == 1)
    wake.setEnabled(false)
}

@Test @MainActor func WakeWordStopsWhenLocked() {
    let events = AsyncStream<String>.makeStream()
    let device = Device(events.continuation)
    let detector = WakeProbe(events.continuation)
    let wake = WakeListener(audio: { device }, detector: { detector })
    var gatewaySends = 0
    wake.bind(.init(profile: UUID(), owner: ObjectIdentifier(device), generation: UUID())) { gatewaySends += 1 }
    wake.setEnabled(true)
    #expect(!wake.listening)
    wake.setLocked(false)
    #expect(wake.listening)
    let late = detector.match
    wake.setLocked(true)
    #expect(!wake.listening)
    if case .terminated = device.input.continuation.yield(Data([1, 0])) {} else {
        Issue.record("capture was not closed by the lock event")
    }
    late?()
    #expect(gatewaySends == 0)
    wake.setLocked(false)
    #expect(wake.listening)
    late?()
    #expect(gatewaySends == 0)
    wake.setEnabled(false)
    #expect(!wake.listening)
}
