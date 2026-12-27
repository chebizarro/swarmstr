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

    private static let bundledHelper = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/metiq")
    private static let installedHelper = URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent(".local/bin/metiq")
    static let local = ServiceController(
        helper: HelperTrust.developmentMode ? bundledHelper : installedHelper,
        installedLayout: !HelperTrust.developmentMode,
        verify: { HelperTrust.trusted($0) })

    private var preparingHelpers: Task<Bool, Never>?

    // Bundling the helpers does not register or start a daemon. The installer
    // only restarts a service that was already running from this prefix.
    func refreshInstalledHelpers() {
        guard !HelperTrust.developmentMode else { return }
        Task {
            guard await Self.onboardingHelper() != nil else { return }
            _ = await prepareBundledHelpers()
        }
    }

    static func onboardingHelper() async -> URL? {
        let bundled = bundledHelper, installed = installedHelper
        return await Task.detached {
            let executable = HelperTrust.developmentMode ? bundled :
                HelperTrust.resolveLauncher(installed, paired: true)
            guard let executable, HelperTrust.trusted(executable),
                  HelperTrust.trusted(executable.deletingLastPathComponent().appendingPathComponent("metiqd")) else { return nil }
            return executable
        }.value
    }

    func prepareBundledHelpers() async -> Bool {
        if let preparingHelpers { return await preparingHelpers.value }
        guard !HelperTrust.developmentMode else { return false }
        let helper = Self.bundledHelper
        let install = Task.detached { () -> Bool in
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
        preparingHelpers = install
        defer { preparingHelpers = nil }
        return await install.value
    }

    private let helper: URL
    private let installedLayout: Bool
    private let verify: @Sendable (URL) -> Bool
    private var needsStatus = false
    private(set) var busy = false
    private(set) var lastResult: Result?

    init(helper: URL, installedLayout: Bool = false, verify: @escaping @Sendable (URL) -> Bool) {
        self.helper = helper
        self.installedLayout = installedLayout
        self.verify = verify
    }

    @discardableResult
    func call(_ operation: Operation, autostart: Bool = false) async -> Result {
        guard !busy else { return .busy }
        guard !Task.isCancelled else { return .cancelled }
        guard operation == .status || !needsStatus else { return .unknown }
        busy = true
        defer { busy = false }
        if let preparingHelpers { _ = await preparingHelpers.value }
        let helper = self.helper, verify = self.verify, installedLayout = self.installedLayout
        var result = await Task.detached {
            Self.invoke(helper, operation, autostart: autostart, installedLayout: installedLayout, verify: verify)
        }.value
        if operation != .status, result == .unknown || (Task.isCancelled && result.state != nil) {
            // Process exit is the barrier. Cancellation does not skip reconciliation.
            // Even a nonzero CLI exit can follow a completed mutation.
            let current = await Task.detached { Self.invoke(helper, .status, installedLayout: installedLayout, verify: verify) }.value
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
                                            installedLayout: Bool, verify: (URL) -> Bool) -> Result {
        let directory = helper.deletingLastPathComponent()
        let daemon = directory.appendingPathComponent("metiqd")
        let installing = operation == .install
        guard let executable = installedLayout ? HelperTrust.resolveLauncher(helper, paired: installing) : helper,
              verify(executable), !installing || verify(executable.deletingLastPathComponent().appendingPathComponent("metiqd"))
        else { return .untrusted }
        var path = Array((NSTemporaryDirectory() as NSString).appendingPathComponent("metiq-service.XXXXXX").utf8CString)
        let fd = mkstemp(&path)
        guard fd >= 0 else { return .unknown }
        _ = path.withUnsafeBufferPointer { unlink($0.baseAddress!) }
        let stdout = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        _ = fcntl(fd, F_SETFD, FD_CLOEXEC)

        let process = Process()
        process.executableURL = executable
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
    struct ReleaseIdentity: Decodable {
        let macos_team_id: String
        let macos_helper_identifier_prefix: String
    }

    static let developmentMode: Bool = {
        #if DEBUG
        ProcessInfo.processInfo.environment["METIQ_DEV_UNSIGNED_HELPERS"] == "1"
        #else
        false
        #endif
    }()
    static let windowTitle = developmentMode ? "Metiq — Development (Unsigned Helpers)" : "Metiq"

    private static let identity: ReleaseIdentity? = {
        guard let path = Bundle.main.url(forResource: "release-identity", withExtension: "json"),
              let data = try? Data(contentsOf: path) else { return nil }
        return try? JSONDecoder().decode(ReleaseIdentity.self, from: data)
    }()

    static func trusted(_ url: URL) -> Bool {
        guard ownership(url) else { return false }
        if developmentMode { return true }
        guard let identity else { return false }
        return signatureMatches(url, identity: identity)
    }

    // Resolve only the installer's known two-link layout, and launch the exact
    // generation selected for verification rather than re-following active.
    static func resolveLauncher(_ url: URL, paired: Bool) -> URL? {
        var st = stat()
        guard lstat(url.path, &st) == 0 else { return nil }
        if st.st_mode & S_IFMT == S_IFREG { return url }
        let bin = url.deletingLastPathComponent()
        let root = bin.deletingLastPathComponent().appendingPathComponent(".metiq-install")
        func link(_ url: URL) -> String? {
            var st = stat()
            guard lstat(url.path, &st) == 0, st.st_mode & S_IFMT == S_IFLNK,
                  st.st_uid == getuid() else { return nil }
            return try? FileManager.default.destinationOfSymbolicLink(atPath: url.path)
        }
        guard directoryOwnership(bin), bin.lastPathComponent == "bin",
              link(url) == "../.metiq-install/active/metiq",
              !paired || link(bin.appendingPathComponent("metiqd")) == "../.metiq-install/active/metiqd",
              let generation = link(root.appendingPathComponent("active")), generation.hasPrefix("gen-"),
              generation.count > 4, generation.utf8.dropFirst(4).allSatisfy({ (48...57).contains($0) }) else { return nil }
        return root.appendingPathComponent(generation).appendingPathComponent("metiq")
    }

    static func signatureMatches(_ url: URL, identity: ReleaseIdentity) -> Bool {
        let team = identity.macos_team_id, prefix = identity.macos_helper_identifier_prefix
        guard ["metiq", "metiqd"].contains(url.lastPathComponent), team.utf8.count == 10,
              team.utf8.allSatisfy({ (65...90).contains($0) || (48...57).contains($0) }),
              !prefix.isEmpty, prefix.utf8.allSatisfy({ (65...90).contains($0) || (97...122).contains($0) ||
                  (48...57).contains($0) || $0 == 45 || $0 == 46 }) else { return false }
        let identifier = "\(prefix).\(url.lastPathComponent)"
        let policy = "identifier \"\(identifier)\" and anchor apple generic and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = \"\(team)\""
        return signatureSatisfies(url, policy: policy)
    }

    static func signatureSatisfies(_ url: URL, policy: String) -> Bool {
        var requirement: SecRequirement?
        var code: SecStaticCode?
        let flags = SecCSFlags(rawValue: kSecCSStrictValidate | kSecCSCheckAllArchitectures)
        guard SecRequirementCreateWithString(policy as CFString, [], &requirement) == errSecSuccess, let requirement,
              SecStaticCodeCreateWithPath(url as CFURL, [], &code) == errSecSuccess, let code else { return false }
        return SecStaticCodeCheckValidity(code, flags, requirement) == errSecSuccess
    }

    static func ownership(_ url: URL) -> Bool { ownership(url, executable: true) }
    private static func directoryOwnership(_ url: URL) -> Bool { ownership(url, executable: false) }

    private static func ownership(_ url: URL, executable: Bool) -> Bool {
        guard url.isFileURL, url.path.hasPrefix("/"), url.path == url.standardizedFileURL.path else { return false }
        var path = url.path
        var file = executable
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
