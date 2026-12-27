import Darwin
import Foundation
import XCTest
@testable import MetiqApp

@MainActor
final class ServiceControllerTests: XCTestCase {
    private struct Fixture {
        let directory: URL
        var helper: URL { directory.appendingPathComponent("metiq") }
        var daemon: URL { directory.appendingPathComponent("metiqd") }
        var log: URL { directory.appendingPathComponent("calls") }
        var bad: URL { directory.appendingPathComponent("bad") }
        var entered: URL { directory.appendingPathComponent("entered") }
        var release: URL { directory.appendingPathComponent("release") }

        init() throws {
            directory = FileManager.default.homeDirectoryForCurrentUser.resolvingSymlinksInPath()
                .appendingPathComponent("metiq-service-\(UUID())", isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false,
                                                    attributes: [.posixPermissions: 0o700])
            do {
                try write("", log)
                try write("#!/bin/sh\nexit 99\n", daemon)
                try write(#"""
                #!/bin/sh
                test "$1 $2 $3" = 'daemon --service --json' || exit 10
                if [ "$4" = install ]; then test "$5" = --bin && test "$6" = "$PWD/metiqd" || exit 11; fi
                echo "$4" >> calls
                if [ -p entered ]; then printf x > entered; read -r gate < release; fi
                if [ -f bad ]; then
                  kind=$(/bin/cat bad)
                  if [ "$kind" = all ] || [ "$4" != status ]; then
                    if [ "$kind" = crash ]; then kill -KILL $$; fi
                    echo 'malformed'; exit 0
                  fi
                fi
                case $4 in start|restart) state=running;; uninstall) state=not-installed;; *) state=stopped;; esac
                printf '{"schema_version":1,"operation":"%s","mode":"service","ok":true,"status":{"state":"%s"}}\n' "$4" "$state"
                """# + "\n", helper)
                guard chmod(helper.path, 0o700) == 0, chmod(daemon.path, 0o700) == 0 else { throw CocoaError(.fileWriteUnknown) }
            } catch { remove(); throw error }
        }

        func write(_ value: String, _ path: URL) throws { try Data(value.utf8).write(to: path) }
        func calls() throws -> String { try String(contentsOf: log, encoding: .utf8) }
        func remove() { try? FileManager.default.removeItem(at: directory) }
    }

    func testOperationsAndReconciliation() async throws {
        let f = try Fixture()
        defer { f.remove() }
        let controller = ServiceController(helper: f.helper, verify: { _ in true })
        let states: [ServiceController.State] = [.stopped, .stopped, .running, .stopped, .running, .notInstalled]
        for (verb, state) in zip(ServiceController.Operation.allCases, states) {
            let result = await controller.call(verb)
            XCTAssertEqual(result, .observed(state))
        }
        try f.write("malformed", f.bad)
        let malformed = await controller.call(.start)
        XCTAssertEqual(malformed, .reconciled(.stopped))
        try f.write("crash", f.bad)
        let crash = await controller.call(.restart)
        XCTAssertEqual(crash, .reconciled(.stopped))
        try f.write("all", f.bad)
        let unknown = await controller.call(.stop)
        let blocked = await controller.call(.install)
        XCTAssertEqual(unknown, .unknown)
        XCTAssertEqual(blocked, .unknown)
        try FileManager.default.removeItem(at: f.bad)
        let recovery = await controller.call(.status)
        XCTAssertEqual(recovery, .observed(.stopped))
        XCTAssertEqual(try f.calls(), "status\ninstall\nstart\nstop\nrestart\nuninstall\nstart\nstatus\nrestart\nstatus\nstop\nstatus\nstatus\n")
    }

    func testSerializesAndReconcilesCancelledMutation() async throws {
        let f = try Fixture()
        defer { f.remove() }
        XCTAssertEqual(mkfifo(f.entered.path, 0o600), 0)
        XCTAssertEqual(mkfifo(f.release.path, 0o600), 0)
        let controller = ServiceController(helper: f.helper, verify: { _ in true })
        let first = Task { await controller.call(.start) }
        let signal = try await Task.detached {
            let entrance = try FileHandle(forReadingFrom: f.entered)
            defer { try? entrance.close() }
            return try entrance.read(upToCount: 1)
        }.value
        XCTAssertEqual(signal, Data("x".utf8))
        let busy = await controller.call(.stop)
        XCTAssertEqual(busy, .busy)
        first.cancel()
        try FileManager.default.removeItem(at: f.entered)
        try await Task.detached {
            let gate = try FileHandle(forWritingTo: f.release)
            try gate.write(contentsOf: Data("go\n".utf8))
            try gate.close()
        }.value
        let result = await first.value
        XCTAssertEqual(result, .reconciled(.stopped))
        XCTAssertEqual(try f.calls(), "start\nstatus\n")
    }

    func testSignedBytesAndInstallerLinkLayout() throws {
        let f = try Fixture()
        defer { f.remove() }
        let bin = f.directory.appendingPathComponent("bin")
        let root = f.directory.appendingPathComponent(".metiq-install")
        let generation = root.appendingPathComponent("gen-42")
        let cli = generation.appendingPathComponent("metiq")
        let launcher = bin.appendingPathComponent("metiq")
        let daemon = bin.appendingPathComponent("metiqd")
        let active = root.appendingPathComponent("active")
        let fm = FileManager.default
        try fm.createDirectory(at: bin, withIntermediateDirectories: false)
        try fm.createDirectory(at: generation, withIntermediateDirectories: true)
        try fm.copyItem(at: URL(fileURLWithPath: "/usr/bin/true"), to: cli)
        let identifier = "org.metiq.fixture.helpers.metiq"
        let signer = Process()
        signer.executableURL = URL(fileURLWithPath: "/usr/bin/codesign")
        signer.arguments = ["--force", "--sign", "-", "--identifier", identifier, cli.path]
        try signer.run()
        signer.waitUntilExit()
        XCTAssertEqual(signer.terminationStatus, 0)
        try fm.createSymbolicLink(atPath: active.path, withDestinationPath: "gen-42")
        try fm.createSymbolicLink(atPath: launcher.path, withDestinationPath: "../.metiq-install/active/metiq")
        XCTAssertNil(HelperTrust.resolveLauncher(launcher, paired: true))
        try fm.createSymbolicLink(atPath: daemon.path, withDestinationPath: "../.metiq-install/active/metiqd")
        XCTAssertEqual(HelperTrust.resolveLauncher(launcher, paired: true)?.path, cli.path)
        let policy = "identifier \"\(identifier)\""
        XCTAssertTrue(HelperTrust.signatureSatisfies(cli, policy: policy))
        XCTAssertFalse(HelperTrust.signatureMatches(cli, identity: .init(macos_team_id: "ABCDEFGHIJ",
            macos_helper_identifier_prefix: "org.metiq.fixture.helpers")), "ad-hoc signatures are not release signatures")
        var bytes = try Data(contentsOf: cli)
        bytes[4096] ^= 1
        try bytes.write(to: cli, options: .atomic)
        XCTAssertFalse(HelperTrust.signatureSatisfies(cli, policy: policy))
        try fm.removeItem(at: active)
        try fm.createSymbolicLink(atPath: active.path, withDestinationPath: "../gen-42")
        XCTAssertNil(HelperTrust.resolveLauncher(launcher, paired: false))
    }

    func testRejectsInvalidSignatureAndUnsafeModes() async throws {
        let f = try Fixture()
        defer { f.remove() }
        XCTAssertTrue(HelperTrust.ownership(f.helper))
        let identity = HelperTrust.ReleaseIdentity(macos_team_id: "ABCDEFGHIJ",
            macos_helper_identifier_prefix: "org.metiq.fixture.helpers")
        XCTAssertFalse(HelperTrust.signatureMatches(f.helper, identity: identity))
        let signed = ServiceController(helper: f.helper, verify: { HelperTrust.trusted($0) })
        let unsigned = await signed.call(.status)
        XCTAssertEqual(unsigned, .untrusted)
        let owned = ServiceController(helper: f.helper, verify: { HelperTrust.ownership($0) })
        XCTAssertEqual(chmod(f.helper.path, 0o777), 0)
        let unsafeFile = await owned.call(.status)
        XCTAssertEqual(unsafeFile, .untrusted)
        XCTAssertEqual(chmod(f.helper.path, 0o700), 0)
        XCTAssertEqual(chmod(f.directory.path, 0o777), 0)
        let unsafeDirectory = await owned.call(.status)
        XCTAssertEqual(unsafeDirectory, .untrusted)
        XCTAssertEqual(try f.calls(), "")
    }
}
