import AppKit
import AVFoundation
import MetiqKit
import Observation
import SwiftUI

@MainActor @Observable final class TalkMode {
    let profile: NativeProfile
    private let dial: DaemonContext.Dial
    private let makeAudio: () -> any TalkAudioDevice
    private let permit: () async -> Bool
    private var peer: (any OperatorConnection)?
    private var driver: Task<Void, Never>?
    private var writer: Task<Void, any Error>?
    private var monitor: Task<Void, Never>?
    private var cancellingOutput = false
    private var epoch = UUID()
    private var audio: (any TalkAudioDevice)?
    private var session: String?
    private var suppressOutput = false
    private var changingTurn = false
    private var wantsTurn = false
    private var globalPressed = false
    private var speech: AVAudioPlayer?
    private(set) var recording = false
    private(set) var ready = false
    private(set) var denied = false
    private(set) var message = ""
    private(set) var transcript = ""
    var open: Bool { driver != nil }

    init(profile: NativeProfile, dial: @escaping DaemonContext.Dial,
         audio: @escaping () -> any TalkAudioDevice = { NativeTalkAudio() },
         permit: @escaping () async -> Bool = { await AVCaptureDevice.requestAccess(for: .audio) }) {
        self.profile = profile
        self.dial = dial
        self.makeAudio = audio
        self.permit = permit
    }

    func start(transcription: Bool = false) {
        guard driver == nil else { return }
        speech?.stop()
        let run = epoch
        denied = false
        transcript = ""
        message = "Connecting Talk…"
        driver = Task { [weak self] in await self?.run(run, transcription: transcription) }
    }

    private func run(_ run: UUID, transcription: Bool) async {
        var connection: (any OperatorConnection)?
        var opened = false
        do {
            let fresh = try await dial(profile)
            connection = fresh
            guard run == epoch else { throw CancellationError() }
            guard FeatureAvailability(.feature_talk_relay, grant: fresh.grant) == .available else { throw GatewayFailure.unsupported }
            guard await permit() else {
                if run == epoch {
                    denied = true
                    message = "Microphone access was denied."
                }
                throw CancellationError()
            }
            guard run == epoch else { throw CancellationError() }
            let config = try await call(.method_talk_config, fresh, [:])
            let setting = config["config"]?["talk"]?["barge_in_sensitivity"]
            let sensitivity: Double
            switch setting {
            case .number(let n): sensitivity = NSDecimalNumber(decimal: n).doubleValue
            case .integer(let n): sensitivity = Double(n)
            default: sensitivity = 0.5
            }
            let events = try await fresh.subscribe(["talk.session.audio", "talk.session.transcript", "talk.session.closed"], buffer: 32)
            let response = try await call(.method_talk_session_create, fresh, ["mode": .string(transcription ? "transcription" : "realtime")])
            guard run == epoch else { throw CancellationError() }
            guard let id = response["sessionId"]?.string, !id.isEmpty else { throw GatewayFailure.protocolViolation }
            let output = response["outputAudio"]?["encoding"]?.string == "none" ? nil : try TalkPCM(response["outputAudio"])
            let device = makeAudio()
            audio = device
            let input = try TalkPCM(response["inputAudio"])
            try device.configure(input: input, output: output)
            session = id
            peer = fresh
            ready = true
            opened = true
            message = "Talk is ready."
            for try await event in events {
                guard run == epoch else { break }
                guard event.generation == fresh.generation,
                      let payload = event.push.payload, payload["sessionId"]?.string == id else { continue }
                switch event.push.name {
                case "talk.session.audio":
                    guard !suppressOutput, !recording else { continue }
                    guard output != nil, payload["format"]?.string == "pcm16",
                          let encoded = payload["audioBase64"]?.string,
                          let bytes = Data(base64Encoded: encoded) else { throw GatewayFailure.protocolViolation }
                    try device.play(bytes)
                    try monitorSpeech(device, input: input, sensitivity: sensitivity, epoch: run)
                case "talk.session.transcript":
                    transcript = String((payload["text"]?.string ?? "").prefix(8192))
                case "talk.session.closed":
                    throw GatewayFailure.closed
                default: break
                }
            }
        } catch {}
        if run == epoch {
            finish(denied ? message : opened ? "Talk ended. Start Talk to reconnect." : "Talk is unavailable on this daemon or audio device.")
        }
        await connection?.close()
    }

    private func call(_ method: DesktopContract.Method, _ connection: any OperatorConnection,
                      _ params: [String: JSONValue]) async throws -> JSONValue {
        guard let result = try await connection.call(method.rawValue, params: .object(params)) else {
            throw GatewayFailure.protocolViolation
        }
        return result
    }

    private func monitorSpeech(_ device: any TalkAudioDevice, input: TalkPCM, sensitivity: Double, epoch run: UUID) throws {
        guard monitor == nil, !changingTurn, !recording else { return }
        let stream = try device.capture()
        monitor = Task {
            var vad = TalkVAD()
            do {
                for try await pcm in stream {
                    guard run == epoch, !Task.isCancelled else { return }
                    guard device.hasPlayback else { stopMonitor(); return }
                    if vad.speech(pcm, format: input, sensitivity: sensitivity) {
                        interrupt()
                        return
                    }
                }
            } catch {
                if run == epoch && !Task.isCancelled { stopMonitor() }
            }
        }
    }

    private func stopMonitor() {
        guard let monitor else { return }
        monitor.cancel()
        self.monitor = nil
        audio?.stopCapture()
    }

    func setGlobalPressed(_ pressed: Bool) {
        globalPressed = ready && pressed
        setPressed(globalPressed)
    }

    func setFocusedPressed(_ pressed: Bool) {
        if !globalPressed { setPressed(pressed) }
    }

    func setPressed(_ pressed: Bool) {
        wantsTurn = pressed
        guard ready, !changingTurn, !cancellingOutput, pressed != recording else { return }
        let run = epoch
        changingTurn = true
        Task {
            defer {
                if run == epoch {
                    changingTurn = false
                    if wantsTurn != recording { setPressed(wantsTurn) }
                }
            }
            guard run == epoch, let peer, let id = session, let audio else { return }
            let ref = ["session_id": JSONValue.string(id)]
            do {
                if pressed {
                    if !suppressOutput { try await cancelOutput(on: peer, id: id) }
                    guard run == epoch else { return }
                    _ = try await call(.method_talk_session_startTurn, peer, ref)
                    guard run == epoch else { return }
                    let chunks = try audio.capture()
                    recording = true
                    writer = Task {
                        do {
                            for try await chunk in chunks {
                                for start in stride(from: 0, to: chunk.count, by: 32768) {
                                    try Task.checkCancellation()
                                    let end = min(start + 32768, chunk.count)
                                    _ = try await call(.method_talk_session_appendAudio, peer,
                                        ["session_id": .string(id), "audioBase64": .string(chunk[start..<end].base64EncodedString())])
                                }
                            }
                        } catch {
                            if run == epoch { stop(message: "Talk audio stopped. Start Talk to try again.") }
                            throw error
                        }
                    }
                } else {
                    audio.stopCapture()
                    try await writer?.value
                    guard run == epoch else { return }
                    writer = nil
                    recording = false
                    suppressOutput = false
                    _ = try await call(.method_talk_session_endTurn, peer, ref)
                }
            } catch {
                if run == epoch { stop(message: "Talk audio stopped. Start Talk to try again.") }
            }
        }
    }

    private func cancelOutput(on peer: any OperatorConnection, id: String) async throws {
        suppressOutput = true
        stopMonitor()
        audio?.flush()
        let response = try await call(.method_talk_session_cancelOutput, peer, ["session_id": .string(id)])
        guard response["cancelled"]?.bool == true else { throw GatewayFailure.protocolViolation }
    }

    func interrupt() {
        guard let peer, let session, !changingTurn, !cancellingOutput, !suppressOutput else { return }
        cancellingOutput = true
        let run = epoch
        Task {
            guard run == epoch else { return }
            defer {
                if run == epoch {
                    cancellingOutput = false
                    if wantsTurn != recording { setPressed(wantsTurn) }
                }
            }
            do { try await cancelOutput(on: peer, id: session) }
            catch { if run == epoch { stop(message: "Talk ended. Start Talk to try again.") } }
        }
    }

    func speak(_ text: String) async {
        let run = epoch
        do {
            let connection = try await dial(profile)
            defer { Task { await connection.close() } }
            guard FeatureAvailability(.feature_talk_speak, grant: connection.grant) == .available else { throw GatewayFailure.unsupported }
            let result = try await call(.method_talk_speak, connection, ["text": .string(text), "inlineOnly": .bool(true)])
            guard run == epoch else { return }
            guard let data = result["audioBase64"]?.string.flatMap({ Data(base64Encoded: $0) }) else { throw GatewayFailure.protocolViolation }
            speech?.stop()
            speech = try AVAudioPlayer(data: data)
            guard speech?.play() == true else { throw GatewayFailure.unsupported }
        } catch {
            if run == epoch { message = "Read Aloud is unavailable." }
        }
    }

    func stop(message: String = "") {
        let connection = peer
        driver?.cancel()
        finish(message)
        if let connection { Task { await connection.close() } }
    }

    private func finish(_ message: String) {
        epoch = UUID()
        stopMonitor()
        writer?.cancel()
        writer = nil
        audio?.close()
        audio = nil
        speech?.stop()
        speech = nil
        driver = nil
        peer = nil
        session = nil
        ready = false
        recording = false
        changingTurn = false
        cancellingOutput = false
        wantsTurn = false
        globalPressed = false
        suppressOutput = false
        transcript = ""
        self.message = message
    }
}

struct TalkControls: View {
    let talk: TalkMode
    let available: Bool
    @State private var explaining = false

    var body: some View {
        if available || talk.open || !talk.message.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                HStack {
                    if talk.open {
                        Button("End Talk") { talk.stop() }
                        Button(talk.recording ? "End Turn" : "Start Turn") { talk.setPressed(!talk.recording) }
                            .disabled(!talk.ready)
                        Button("Interrupt") { talk.interrupt() }.disabled(!talk.ready)
                    } else if available {
                        Button("Start Talk") { explaining = true }
                    }
                    if talk.denied {
                        Link("Microphone Settings", destination: URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone")!)
                    }
                }
                if !talk.message.isEmpty { Text(talk.message).font(.caption) }
                if !talk.transcript.isEmpty { Text(verbatim: talk.transcript) }
            }
            .background(TalkKeyMonitor(enabled: talk.ready, action: talk.setFocusedPressed).frame(width: 0, height: 0))
            .confirmationDialog("Use the microphone for Talk?", isPresented: $explaining) {
                Button("Start Voice Conversation") { talk.start() }
                Button("Start Transcription") { talk.start(transcription: true) }
            } message: {
                Text("Metiq sends microphone audio to this daemon during your turn. Metiq does not save the recording.")
            }
        }
    }
}

private struct TalkKeyMonitor: NSViewRepresentable {
    let enabled: Bool
    let action: (Bool) -> Void

    final class View: NSView {
        var action: ((Bool) -> Void)?
        var held = false
        var monitor: Any?
        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            stop()
            guard let window else { return }
            NotificationCenter.default.addObserver(self, selector: #selector(releaseKey),
                                                   name: NSWindow.didResignKeyNotification, object: window)
            monitor = NSEvent.addLocalMonitorForEvents(matching: [.keyDown, .keyUp]) { [weak self] event in
                guard let self, event.keyCode == 100, event.window == self.window,
                      let action = self.action else { return event }
                let down = event.type == .keyDown
                if down != self.held { self.held = down; action(down) }
                return nil
            }
        }
        @objc private func releaseKey() {
            if held { held = false; action?(false) }
        }
        func stop() {
            releaseKey()
            NotificationCenter.default.removeObserver(self, name: NSWindow.didResignKeyNotification, object: nil)
            if let monitor { NSEvent.removeMonitor(monitor); self.monitor = nil }
        }
    }

    func makeNSView(context: Context) -> View { View() }
    func updateNSView(_ view: View, context: Context) {
        view.action = enabled ? action : nil
    }
    static func dismantleNSView(_ view: View, coordinator: ()) { view.stop() }
}
