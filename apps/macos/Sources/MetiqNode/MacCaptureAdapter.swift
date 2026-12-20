import AVFoundation
import CoreGraphics
import Foundation
import ImageIO
import MetiqKit
import ScreenCaptureKit
import UniformTypeIdentifiers

/// Opt-in still captures. The host also supplies the runtime allowlist and
/// per-invocation consent; these adapters never request system permission.
public struct MacCaptureAdapter: NodeAdapter {
    public let capability: String
    public let command: String
    private let available: @Sendable () async -> Bool
    private let snapshot: @Sendable () async throws -> CGImage

    init(capability: String, command: String, available: @escaping @Sendable () async -> Bool,
         snapshot: @escaping @Sendable () async throws -> CGImage) {
        self.capability = capability
        self.command = command
        self.available = available
        self.snapshot = snapshot
    }

    public static let screen = Self(capability: "screen", command: "screen.capture", available: {
        guard CGPreflightScreenCaptureAccess() else { return false }
        return (try? await Self.mainDisplay()) != nil
    }, snapshot: {
        let display = try await Self.mainDisplay()
        let config = SCStreamConfiguration()
        let scale = min(1, 1280.0 / Double(max(display.width, display.height)))
        config.width = max(1, Int(Double(display.width) * scale))
        config.height = max(1, Int(Double(display.height) * scale))
        try Task.checkCancellation()
        return try await SCScreenshotManager.captureImage(
            contentFilter: SCContentFilter(display: display, excludingWindows: []), configuration: config)
    })

    public static let camera = Self(capability: "camera", command: "camera.snap", available: {
        AVCaptureDevice.authorizationStatus(for: .video) == .authorized && AVCaptureDevice.default(for: .video) != nil
    }, snapshot: {
        guard AVCaptureDevice.authorizationStatus(for: .video) == .authorized,
              let device = AVCaptureDevice.default(for: .video) else { throw CaptureError.unavailable }
        let session = AVCaptureSession()
        let input = try AVCaptureDeviceInput(device: device)
        let output = AVCapturePhotoOutput()
        guard session.canAddInput(input) else { throw CaptureError.unavailable }
        session.addInput(input)
        guard session.canAddOutput(output) else { throw CaptureError.unavailable }
        session.addOutput(output)
        try Task.checkCancellation()
        session.startRunning()
        defer { session.stopRunning() }
        guard session.isRunning else { throw CaptureError.unavailable }
        try Task.checkCancellation()
        let delegate = PhotoDelegate()
        let image = try await withCheckedThrowingContinuation { continuation in
            delegate.completion = continuation
            output.capturePhoto(with: AVCapturePhotoSettings(), delegate: delegate)
        }
        withExtendedLifetime(delegate) {}
        return image
    })

    public func isAvailable() async -> Bool { await available() }

    public func capture(args: JSONValue, staging: URL) async throws -> String? {
        guard args.object?.isEmpty == true else { throw CaptureError.unsupportedArguments }
        guard await available() else { throw CaptureError.unavailable }
        try Task.checkCancellation()
        let image = try await snapshot()
        try Task.checkCancellation()
        let scale = min(1, 1280.0 / Double(max(image.width, image.height)))
        guard let context = CGContext(data: nil, width: max(1, Int(Double(image.width) * scale)),
                                      height: max(1, Int(Double(image.height) * scale)), bitsPerComponent: 8,
                                      bytesPerRow: 0, space: CGColorSpace(name: CGColorSpace.sRGB)!,
                                      bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue) else { throw CaptureError.encoding }
        context.draw(image, in: CGRect(x: 0, y: 0, width: context.width, height: context.height))
        guard let scaled = context.makeImage() else { throw CaptureError.encoding }
        for quality in [0.8, 0.55, 0.3] {
            let data = NSMutableData()
            guard let dest = CGImageDestinationCreateWithData(data, UTType.jpeg.identifier as CFString, 1, nil)
            else { throw CaptureError.encoding }
            CGImageDestinationAddImage(dest, scaled, [kCGImageDestinationLossyCompressionQuality: quality] as CFDictionary)
            guard CGImageDestinationFinalize(dest) else { throw CaptureError.encoding }
            if (1...(512 << 10)).contains(data.length) {
                try Task.checkCancellation()
                try (data as Data).write(to: staging)
                return "image/jpeg"
            }
        }
        throw NodeRuntimeError.artifactSize
    }

    private static func mainDisplay() async throws -> SCDisplay {
        guard CGPreflightScreenCaptureAccess(),
              let display = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
                .displays.first(where: { $0.displayID == CGMainDisplayID() }) else { throw CaptureError.unavailable }
        return display
    }
}

private enum CaptureError: Error { case unavailable, unsupportedArguments, encoding }

// AVFoundation serializes the callbacks for one photo request. The caller sets
// completion before submitting and keeps the delegate alive until completion.
private final class PhotoDelegate: NSObject, AVCapturePhotoCaptureDelegate {
    var completion: CheckedContinuation<CGImage, any Error>?
    private var image: CGImage?

    func photoOutput(_ output: AVCapturePhotoOutput, didFinishProcessingPhoto photo: AVCapturePhoto, error: (any Error)?) {
        if error == nil { image = photo.cgImageRepresentation() }
    }

    func photoOutput(_ output: AVCapturePhotoOutput, didFinishCaptureFor resolvedSettings: AVCaptureResolvedPhotoSettings,
                     error: (any Error)?) {
        if let image, error == nil { completion?.resume(returning: image) }
        else { completion?.resume(throwing: error ?? CaptureError.unavailable) }
    }
}
