import Foundation
import Testing
@testable import MetiqApp

struct DesktopEntryTests {
    @Test func SharedDeepLinkVectors() throws {
        let fixture = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appending(path: "../../../../docs/protocols/desktop-link-vectors.tsv")
        for line in try String(contentsOf: fixture, encoding: .utf8).split(separator: "\n") where !line.hasPrefix("#") {
            let fields = line.split(separator: "\t")
            let link = DesktopLink(String(fields[1]))
            let actual = link.map { $0.section.rawValue + ($0.session.map { ":" + $0 } ?? "") } ?? "reject"
            #expect(actual == fields[0], Comment(rawValue: String(line)))
        }
    }

    @Test func LinkWaitsForCurrentAuthorization() throws {
        let link = try #require(DesktopLink("metiq://open?profile=12345678-abcd-4111-8111-123456789abc&section=chat&session=one"))
        func resolve(_ loaded: Bool, _ known: Bool, _ auth: Bool, _ allowed: Bool, _ ready: Bool, _ visible: Bool) -> DesktopLink.Resolution {
            link.resolve(loaded: loaded, known: known, authenticating: auth, allowed: allowed,
                         sessionsReady: ready, sessionsAllowed: allowed, hasSession: visible)
        }
        #expect(resolve(false, false, false, false, false, false) == .waiting)
        #expect(resolve(true, false, false, false, false, false) == .unavailable)
        #expect(resolve(true, true, true, false, false, false) == .waiting)
        #expect(resolve(true, true, false, false, true, true) == .unavailable)
        #expect(resolve(true, true, false, true, false, false) == .waiting)
        #expect(resolve(true, true, false, true, true, false) == .unavailable)
        #expect(resolve(true, true, false, true, true, true) == .navigate(.init(session: "one")))
    }

    @Test @MainActor func HotkeyConflictExplainsFallback() {
        let hotkey = DesktopHotkey {}
        var attempted: [Int] = []
        let register: (Int) -> Bool = { attempted.append($0); return false }
        #expect(hotkey.configure(0, register: register) == nil)
        #expect(attempted.isEmpty)
        let conflict = hotkey.configure(2, register: register)
        #expect(attempted == [2])
        #expect(conflict?.contains("⌘⇧J") == true)
        #expect(conflict?.contains("menu") == true)
        hotkey.stop()
    }
}
