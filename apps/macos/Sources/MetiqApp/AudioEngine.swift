import AVFoundation
import Foundation
import MetiqKit

struct TalkPCM: Equatable {
    let rate: Int
    let channels: Int

    init(_ descriptor: JSONValue?) throws {
        guard descriptor?["encoding"]?.string == "pcm16",
              let rate = descriptor?["sampleRateHz"]?.integer, (8000...96000).contains(rate),
              let channels = descriptor?["channels"]?.integer, (1...2).contains(channels) else {
            throw GatewayFailure.unsupported
        }
        self.rate = Int(rate)
        self.channels = Int(channels)
    }

    var format: AVAudioFormat {
        AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: Double(rate),
                      channels: AVAudioChannelCount(channels), interleaved: true)!
    }
}

@MainActor protocol TalkAudioDevice: AnyObject {
    func configure(input: TalkPCM, output: TalkPCM?) throws
    func capture() throws -> AsyncThrowingStream<Data, any Error>
    func stopCapture()
    func play(_ data: Data) throws
    func flush()
    func close()
}

@MainActor final class NativeTalkAudio: TalkAudioDevice {
    private let engine = AVAudioEngine()
    private let player = AVAudioPlayerNode()
    private var input: TalkPCM?
    private var output: TalkPCM?
    private var tap = false
    private var receipt: AsyncThrowingStream<Data, any Error>.Continuation?
    private var pendingFrames: AVAudioFrameCount = 0
    private var generation = UUID()

    func configure(input: TalkPCM, output: TalkPCM?) throws {
        self.input = input
        self.output = output
        let mic = engine.inputNode
        try mic.setVoiceProcessingEnabled(true)
        if let output {
            engine.attach(player)
            engine.connect(player, to: engine.mainMixerNode,
                           format: AVAudioFormat(standardFormatWithSampleRate: Double(output.rate),
                                                 channels: AVAudioChannelCount(output.channels)))
        }
        try engine.start()
    }

    func capture() throws -> AsyncThrowingStream<Data, any Error> {
        guard !tap, let input else { throw GatewayFailure.busy }
        let mic = engine.inputNode
        let source = mic.outputFormat(forBus: 0)
        let target = input.format
        guard let converter = AVAudioConverter(from: source, to: target) else { throw GatewayFailure.unsupported }
        let (stream, sink) = AsyncThrowingStream<Data, any Error>.makeStream(bufferingPolicy: .bufferingOldest(16))
        receipt = sink
        tap = true
        mic.installTap(onBus: 0, bufferSize: 1024, format: source) { buffer, _ in
            let capacity = AVAudioFrameCount(ceil(Double(buffer.frameLength) * target.sampleRate / source.sampleRate)) + 64
            guard let converted = AVAudioPCMBuffer(pcmFormat: target, frameCapacity: capacity) else {
                sink.finish(throwing: GatewayFailure.protocolViolation)
                return
            }
            var supplied = false
            var error: NSError?
            let status = converter.convert(to: converted, error: &error) { _, status in
                status.pointee = supplied ? .noDataNow : .haveData
                if supplied { return nil }
                supplied = true
                return buffer
            }
            if let error { sink.finish(throwing: error); return }
            guard status != .error, let bytes = converted.audioBufferList.pointee.mBuffers.mData else {
                sink.finish(throwing: GatewayFailure.protocolViolation)
                return
            }
            let count = Int(converted.audioBufferList.pointee.mBuffers.mDataByteSize)
            if count > 0, case .dropped = sink.yield(Data(bytes: bytes, count: count)) {
                sink.finish(throwing: GatewayFailure.overflow)
            }
        }
        return stream
    }

    func stopCapture() {
        if tap { engine.inputNode.removeTap(onBus: 0); tap = false }
        receipt?.finish()
        receipt = nil
    }

    func play(_ data: Data) throws {
        guard let output, !data.isEmpty, data.count.isMultiple(of: output.channels * 2) else {
            throw GatewayFailure.protocolViolation
        }
        let frames = AVAudioFrameCount(data.count / (output.channels * 2))
        guard Int(pendingFrames) + Int(frames) <= output.rate * 5 else { throw GatewayFailure.overflow }
        guard let pcm = AVAudioPCMBuffer(pcmFormat: output.format, frameCapacity: frames),
              let target = AVAudioFormat(standardFormatWithSampleRate: Double(output.rate),
                                        channels: AVAudioChannelCount(output.channels)),
              let converter = AVAudioConverter(from: output.format, to: target),
              let rendered = AVAudioPCMBuffer(pcmFormat: target, frameCapacity: frames),
              let address = pcm.mutableAudioBufferList.pointee.mBuffers.mData else {
            throw GatewayFailure.unsupported
        }
        pcm.frameLength = frames
        data.copyBytes(to: address.assumingMemoryBound(to: UInt8.self), count: data.count)
        try converter.convert(to: rendered, from: pcm)
        let generation = generation
        pendingFrames += frames
        player.scheduleBuffer(rendered, completionCallbackType: .dataPlayedBack) { [weak self] _ in
            Task { @MainActor in
                guard let self, generation == self.generation else { return }
                self.pendingFrames -= frames
            }
        }
        if !player.isPlaying { player.play() }
    }

    func flush() {
        generation = UUID()
        pendingFrames = 0
        player.stop()
    }

    func close() {
        stopCapture()
        flush()
        engine.stop()
    }
}
