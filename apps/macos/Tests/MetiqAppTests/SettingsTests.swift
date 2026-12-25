import Testing
import MetiqKit
@testable import MetiqApp

struct SettingsTests {
    @Test func ConfigEventDuringEdit() throws {
        let fields = [SettingsField(path: "dm.policy", label: "DM policy", group: "DM Policy", type: "enum",
            nullable: false, sensitive: false, restart: false, editable: true, choices: ["pairing", "disabled", "allowlist"])]
        func snapshot(_ hash: String, _ value: String) throws -> SettingsSnapshot {
            try SettingsSnapshot(.object(["baseHash": .string(String(repeating: hash, count: 64)),
                "values": .object(["dm.policy": .string(value)])]), fields: fields)
        }
        var draft = SettingsDraft()
        draft.receive(try snapshot("a", "pairing"))
        draft.changes["dm.policy"] = .string("disabled")
        draft.receive(try snapshot("b", "allowlist"))
        #expect(draft.stale)
        #expect(draft.overlap == ["dm.policy"])
        #expect(draft.base?.values["dm.policy"] == .string("pairing"))
        #expect(draft.changes["dm.policy"] == .string("disabled"))
        draft.review(keepDraft: ["dm.policy"])
        #expect(!draft.stale)
        #expect(draft.base?.baseHash == String(repeating: "b", count: 64))
        draft.receive(try snapshot("c", "allowlist"))
        #expect(draft.overlap.isEmpty)
        #expect(draft.stale)
        draft.review(keepDraft: [])
        #expect(draft.changes["dm.policy"] == .string("disabled"))
    }

    @MainActor @Test func DeferredRestartPausesOutbox() async {
        let (release, finish) = AsyncStream<Void>.makeStream()
        let (pauseNotice, paused) = AsyncStream<Void>.makeStream()
        let (active, started) = AsyncStream<Void>.makeStream()
        var draining = true
        var requestSent = false
        let drain = Task { @MainActor in
            started.yield(())
            for await _ in release { break }
            draining = false
        }
        var start = active.makeAsyncIterator()
        _ = await start.next()
        let restart = Task { @MainActor in
            await SettingsRestartBarrier.pauseAndWait(pause: { paused.yield(()) }, drain: drain)
            #expect(!draining)
            requestSent = true
        }
        var pause = pauseNotice.makeAsyncIterator()
        _ = await pause.next()
        #expect(!requestSent)
        finish.yield(())
        finish.finish()
        await restart.value
        #expect(requestSent)
    }
}
