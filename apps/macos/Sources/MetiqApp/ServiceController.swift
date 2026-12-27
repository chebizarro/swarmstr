import Darwin
import Foundation
import Observation
import Security

@MainActor @Observable
final class ServiceController {
    enum Operation: String, CaseIterable, Sendable {
        case status, install, start, stop, restart, uninstall

        var title: String { self == .status ? "Check Status" : rawValue.capitalized }
    }

    enum State: String, Decodable, Sendable {
        case notInstalled = "not-installed", stopped, starting, running, failed, stopping
    }

    enum Result: Equatable, Sendable {
        case observed(State), reconciled(State), unknown, untrusted, busy, cancelled

        var state: State? {
            switch self {
            case let .observed(state), let .reconciled(state): state
            default: nil
            }
        }

        var message: String {
            switch self {
            case let .observed(state): state.rawValue.capitalized
            case let .reconciled(state): "Action not confirmed; current status: \(state.rawValue)"
            case .unknown: "Status unknown; check status before trying again."
            case .untrusted: "Could not verify the installed Metiq helper."
            case .busy: "Another service action is in progress."
            case .cancelled: "Service action cancelled."
            }
        }
    }

    static let local = ServiceController(
        helper: URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent(".local/bin/metiq"),
        verify: { HelperTrust.trusted($0.resolvingSymlinksInPath()) })

    private var preparingHelpers: Task<Bool, Never>?

    // Bundling the helpers does not register or start a daemon. The installer
    // only restarts a service that was already running from this prefix.
    func prepareBundledHelpers() {
        guard preparingHelpers == nil else { return }
        let helper = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/metiq")
        preparingHelpers = Task.detached {
            guard HelperTrust.trusted(helper) && HelperTrust.trusted(helper.deletingLastPathComponent().appendingPathComponent("metiqd")) else { return false }
            let child = Process()
            child.executableURL = helper
            child.arguments = ["self-install"]
            child.environment = ["PATH": "/usr/bin:/bin", "HOME": NSHomeDirectory()]
            child.standardInput = FileHandle.nullDevice
            child.standardOutput = FileHandle.nullDevice
            child.standardError = FileHandle.nullDevice
            return await withCheckedContinuation { continuation in
                child.terminationHandler = { child in
                    continuation.resume(returning: child.terminationReason == .exit && child.terminationStatus == 0)
                }
                do { try child.run() } catch { continuation.resume(returning: false) }
            }
        }
    }

    private let helper: URL
    private let verify: @Sendable (URL) -> Bool
    private var needsStatus = false
    private(set) var busy = false
    private(set) var lastResult: Result?

    init(helper: URL, verify: @escaping @Sendable (URL) -> Bool) {
        self.helper = helper
        self.verify = verify
    }

    @discardableResult
    func call(_ operation: Operation, autostart: Bool = false) async -> Result {
        guard !busy else { return .busy }
        guard !Task.isCancelled else { return .cancelled }
        guard operation == .status || !needsStatus else { return .unknown }
        busy = true
        defer { busy = false }
        if let preparingHelpers, !(await preparingHelpers.value) {
            // An existing verified generation remains usable after a failed
            // replacement. Never fall back to an unverified PATH helper.
            guard verify(helper) else { return .untrusted }
        }
        let helper = self.helper, verify = self.verify
        var result = await Task.detached {
            Self.invoke(helper, operation, autostart: autostart, verify: verify)
        }.value
        if operation != .status, result == .unknown || (Task.isCancelled && result.state != nil) {
            // Process exit is the barrier. Cancellation does not skip reconciliation.
            // Even a nonzero CLI exit can follow a completed mutation.
            let current = await Task.detached { Self.invoke(helper, .status, verify: verify) }.value
            result = current.state.map(Result.reconciled) ?? .unknown
        }
        if result.state != nil { needsStatus = false }
        else if result == .unknown { needsStatus = true }
        lastResult = result
        return result
    }

    private struct Receipt: Decodable {
        let schema_version: Int
        let mode: String
        let operation: String
        let ok: Bool
        let status: Status?
        let error: String?

        struct Status: Decodable { let state: State }
    }

    nonisolated private static func invoke(_ helper: URL, _ operation: Operation, autostart: Bool = false,
                                            verify: (URL) -> Bool) -> Result {
        let directory = helper.deletingLastPathComponent()
        let daemon = directory.appendingPathComponent("metiqd")
        guard verify(helper), operation != .install || verify(daemon) else { return .untrusted }
        var path = Array((NSTemporaryDirectory() as NSString).appendingPathComponent("metiq-service.XXXXXX").utf8CString)
        let fd = mkstemp(&path)
        guard fd >= 0 else { return .unknown }
        _ = path.withUnsafeBufferPointer { unlink($0.baseAddress!) }
        let stdout = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        _ = fcntl(fd, F_SETFD, FD_CLOEXEC)

        let process = Process()
        process.executableURL = helper
        process.currentDirectoryURL = directory
        process.arguments = ["daemon", "--service", "--json", operation.rawValue] +
            (operation == .install ? ["--bin", daemon.path] + (autostart ? ["--autostart"] : []) : [])
        process.environment = ["PATH": "/usr/bin:/bin", "HOME": NSHomeDirectory()]
        process.standardInput = FileHandle.nullDevice
        process.standardOutput = stdout
        process.standardError = FileHandle.nullDevice
        let completed = DispatchSemaphore(value: 0)
        process.terminationHandler = { _ in completed.signal() }
        do { try process.run() } catch { return .unknown }
        // The CLI has its own 60s deadline. This watchdog is failure, never completion.
        if completed.wait(timeout: .now() + 70) == .timedOut {
            if process.isRunning { _ = kill(process.processIdentifier, SIGKILL) }
            completed.wait()
            return .unknown
        }
        guard process.terminationReason == .exit, process.terminationStatus == 0 else { return .unknown }
        do {
            guard try stdout.seekToEnd() <= 65536 else { return .unknown }
            try stdout.seek(toOffset: 0)
            guard let bytes = try stdout.read(upToCount: 65536),
                  let receipt = try? JSONDecoder().decode(Receipt.self, from: bytes),
                  receipt.schema_version == 1, receipt.mode == "service", receipt.operation == operation.rawValue,
                  receipt.ok, receipt.error == nil, let state = receipt.status?.state else { return .unknown }
            return .observed(state)
        } catch { return .unknown }
    }
}

enum HelperTrust {
    static func trusted(_ url: URL) -> Bool {
        guard ownership(url) else { return false }
        var selfCode: SecCode?
        var app: SecStaticCode?
        var info: CFDictionary?
        guard SecCodeCopySelf([], &selfCode) == errSecSuccess, let selfCode,
              SecCodeCopyStaticCode(selfCode, [], &app) == errSecSuccess, let app,
              SecCodeCopySigningInformation(app, SecCSFlags(rawValue: kSecCSSigningInformation), &info) == errSecSuccess,
              let team = (info as? [String: Any])?[kSecCodeInfoTeamIdentifier as String] as? String,
              team.utf8.count == 10,
              team.utf8.allSatisfy({ (65...90).contains($0) || (48...57).contains($0) }) else { return false }
        return signatureMatches(url, team: team)
    }

    static func signatureMatches(_ url: URL, team: String) -> Bool {
        guard ["metiq", "metiqd"].contains(url.lastPathComponent) else { return false }
        var requirement: SecRequirement?
        var code: SecStaticCode?
        let identifier = "org.metiq.desktop.helpers.\(url.lastPathComponent)"
        let policy = "identifier \"\(identifier)\" and anchor apple generic and certificate leaf[subject.OU] = \"\(team)\""
        let flags = SecCSFlags(rawValue: kSecCSStrictValidate | kSecCSCheckAllArchitectures)
        guard SecRequirementCreateWithString(policy as CFString, [], &requirement) == errSecSuccess, let requirement,
              SecStaticCodeCreateWithPath(url as CFURL, [], &code) == errSecSuccess, let code else { return false }
        return SecStaticCodeCheckValidity(code, flags, requirement) == errSecSuccess
    }

    static func ownership(_ url: URL) -> Bool {
        guard url.isFileURL, url.path.hasPrefix("/"), url.path == url.standardizedFileURL.path else { return false }
        var path = url.path
        var file = true
        while true {
            var st = stat()
            guard lstat(path, &st) == 0, st.st_uid == 0 || st.st_uid == getuid() else { return false }
            let mode = st.st_mode
            guard mode & mode_t(S_IFMT) == mode_t(file ? S_IFREG : S_IFDIR), mode & S_IWOTH == 0,
                  (mode & S_IWGRP == 0 || (!file && st.st_uid == 0 && st.st_gid == 80)),
                  !hasAllowACL(path) else { return false }
            if file, mode & (S_ISUID | S_ISGID) != 0 || access(path, X_OK) != 0 { return false }
            if path == "/" { return true }
            path = (path as NSString).deletingLastPathComponent
            file = false
        }
    }

    private static func hasAllowACL(_ path: String) -> Bool {
        guard let acl = acl_get_link_np(path, ACL_TYPE_EXTENDED) else { return errno != ENOENT }
        defer { acl_free(UnsafeMutableRawPointer(acl)) }
        var entry: acl_entry_t?
        var cursor = Int32(ACL_FIRST_ENTRY.rawValue)
        while acl_get_entry(acl, cursor, &entry) == 0 {
            var tag = acl_tag_t(0)
            if acl_get_tag_type(entry, &tag) != 0 || tag == ACL_EXTENDED_ALLOW { return true }
            cursor = Int32(ACL_NEXT_ENTRY.rawValue)
        }
        return false
    }
}
