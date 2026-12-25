import AVFoundation
import MetiqKit
import Observation
import Speech
import WakeSpotter

@MainActor protocol WakeDetector: AnyObject {
    func start(match: @escaping @MainActor () -> Void, failed: @escaping @MainActor () -> Void) throws
    func feed(_ pcm: Data) throws
    func stop()
}

@MainActor final class AppleWakeDetector: WakeDetector {
    static var canRecognizeOnDevice: Bool { SFSpeechRecognizer(locale: .current)?.supportsOnDeviceRecognition == true }
    private let recognizer = SFSpeechRecognizer(locale: .current)
    private var request: SFSpeechAudioBufferRecognitionRequest?
    private var task: SFSpeechRecognitionTask?
    private var generation = UUID()

    func start(match: @escaping @MainActor () -> Void, failed: @escaping @MainActor () -> Void) throws {
        guard let recognizer, recognizer.supportsOnDeviceRecognition, recognizer.isAvailable,
              SFSpeechRecognizer.authorizationStatus() == .authorized else { throw GatewayFailure.unsupported }
        let request = SFSpeechAudioBufferRecognitionRequest()
        request.requiresOnDeviceRecognition = true
        request.shouldReportPartialResults = true
        request.contextualStrings = ["Hey Metiq"]
        self.request = request
        let run = generation
        task = recognizer.recognitionTask(with: request) { [weak self] result, error in
            let words = result?.bestTranscription.formattedString.lowercased().split { !$0.isLetter }
            let found = words?.suffix(2).joined(separator: " ") == "hey metiq"
            let final = result?.isFinal == true
            let broken = error != nil
            Task { @MainActor in
                guard let self, self.generation == run else { return }
                if found && !broken { match() }
                else if broken { failed() }
                else if final {
                    self.stop()
                    do { try self.start(match: match, failed: failed) }
                    catch { failed() }
                }
            }
        }
    }

    func feed(_ pcm: Data) throws {
        guard let request, !pcm.isEmpty, pcm.count.isMultiple(of: 2),
              let buffer = AVAudioPCMBuffer(pcmFormat: WakeListener.format.format,
                                            frameCapacity: AVAudioFrameCount(pcm.count / 2)),
              let address = buffer.mutableAudioBufferList.pointee.mBuffers.mData else {
            throw GatewayFailure.protocolViolation
        }
        buffer.frameLength = buffer.frameCapacity
        pcm.copyBytes(to: address.assumingMemoryBound(to: UInt8.self), count: pcm.count)
        request.append(buffer)
    }

    func stop() {
        generation = UUID()
        task?.cancel()
        task = nil
        request = nil
    }
}

@MainActor final class BundledWakeDetector: WakeDetector {
    private var spotter: Spotter?
    private var match: (() -> Void)?

    func start(match: @escaping @MainActor () -> Void, failed: @escaping @MainActor () -> Void) throws {
        guard let path = Bundle.main.resourceURL?.appendingPathComponent("WakeSpotter") else {
            throw GatewayFailure.unsupported
        }
        spotter = try Spotter(package: path)
        self.match = match
    }

    func feed(_ pcm: Data) throws {
        if try spotter?.detect(pcm) == true { match?() }
    }

    func stop() { match = nil; spotter = nil }
}

@MainActor @Observable final class WakeListener {
    static let format = TalkPCM(rate: 16000, channels: 1)
    private let makeAudio: () -> any TalkAudioDevice
    private let makeDetector: () -> any WakeDetector
    private var task: Task<Void, Never>?
    private var detector: (any WakeDetector)?
    private var device: (any TalkAudioDevice)?
    private var epoch = UUID()
    private var locked = true
    private var target: DaemonContext.Fence?
    private var activate: (() -> Void)?
    private(set) var enabled = false
    private(set) var listening = false
    private(set) var message: String?

    init(audio: @escaping () -> any TalkAudioDevice = { NativeTalkAudio() },
         detector: @escaping () -> any WakeDetector = {
             AppleWakeDetector.canRecognizeOnDevice ? AppleWakeDetector() : BundledWakeDetector()
         }) {
        makeAudio = audio
        makeDetector = detector
    }

    func setEnabled(_ enabled: Bool) {
        guard enabled != self.enabled else { return }
        self.enabled = enabled
        if enabled { reconcile() } else { stop(); message = nil }
    }

    func setLocked(_ locked: Bool) {
        guard locked != self.locked else { return }
        self.locked = locked
        if locked { stop() } else { reconcile() }
    }

    func bind(_ fence: DaemonContext.Fence?, activate: (() -> Void)?) {
        guard fence != target else { return }
        stop()
        target = fence
        self.activate = activate
        reconcile()
    }

    private func reconcile() {
        guard enabled, !locked, target != nil, task == nil else { return }
        let run = epoch
        let local = makeDetector()
        let mic = makeAudio()
        device = mic
        detector = local
        do {
            try local.start(match: { [weak self] in
                guard let self, self.epoch == run, self.listening else { return }
                self.stop()
                self.activate?()
            }, failed: { [weak self] in self?.fail(run) })
            try mic.configure(input: Self.format, output: nil)
            let stream = try mic.capture()
            listening = true
            message = nil
            task = Task { [weak self] in
                do {
                    for try await chunk in stream {
                        guard let self, self.epoch == run else { return }
                        try self.detector?.feed(chunk)
                    }
                } catch {}
                self?.fail(run)
            }
        } catch { fail(run) }
    }

    private func fail(_ run: UUID) {
        guard epoch == run else { return }
        stop()
        message = "Wake word is unavailable. Check your microphone and on-device speech settings."
    }

    private func stop() {
        epoch = UUID()
        task?.cancel()
        task = nil
        detector?.stop()
        detector = nil
        device?.close()
        device = nil
        listening = false
    }
}
