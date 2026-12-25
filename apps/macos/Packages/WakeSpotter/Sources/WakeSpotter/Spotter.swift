import Darwin
import Foundation

/// Local keyword spotting against the bundled model. Confine instances to
/// one executor. No network access, audio I/O or transcript API.
public final class Spotter {
    private typealias Open = @convention(c) (UnsafePointer<CChar>, UnsafePointer<CChar>) -> OpaquePointer?
    private typealias Feed = @convention(c) (OpaquePointer, UnsafePointer<Int16>, Int) -> Int32
    private typealias Close = @convention(c) (OpaquePointer) -> Void
    public enum Failure: Error { case package, model, audio }
    private let module: UnsafeMutableRawPointer
    private let decoder: OpaquePointer
    private let feed: Feed
    private let close: Close

    public init(package: URL) throws {
        let library = package.appendingPathComponent("libmetiq-wake.dylib").path
        guard let module = dlopen(library, RTLD_NOW | RTLD_LOCAL) else { throw Failure.package }
        do {
            guard let open = dlsym(module, "wake_spotter_open"),
                  let feed = dlsym(module, "wake_spotter_feed"),
                  let close = dlsym(module, "wake_spotter_close") else { throw Failure.package }
            let create = unsafeBitCast(open, to: Open.self)
            let acoustic = package.appendingPathComponent("acoustic").path
            let dictionary = package.appendingPathComponent("pronunciation.dict").path
            guard let decoder = acoustic.withCString({ model in
                dictionary.withCString { create(model, $0) }
            }) else { throw Failure.model }
            self.module = module
            self.decoder = decoder
            self.feed = unsafeBitCast(feed, to: Feed.self)
            self.close = unsafeBitCast(close, to: Close.self)
        } catch {
            dlclose(module)
            throw error
        }
    }

    public func detect(_ pcm: Data) throws -> Bool {
        guard !pcm.isEmpty, pcm.count.isMultiple(of: MemoryLayout<Int16>.size) else { throw Failure.audio }
        return try withUnsafeTemporaryAllocation(of: Int16.self, capacity: pcm.count / 2) { samples in
            _ = pcm.copyBytes(to: UnsafeMutableRawBufferPointer(samples))
            let result = feed(decoder, samples.baseAddress!, samples.count)
            guard result >= 0 else { throw Failure.audio }
            return result > 0
        }
    }

    deinit { close(decoder); dlclose(module) }
}
