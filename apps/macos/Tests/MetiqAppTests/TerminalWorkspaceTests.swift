import Foundation
import Testing
@testable import MetiqApp

@Test func TerminalReplayGapIsMarked() throws {
    var replay = TerminalReplay()
    var rendered = Data()
    let render: (ArraySlice<UInt8>) -> Void = { rendered.append(contentsOf: $0) }
    #expect(try !replay.feed(Data([0xf0, 0x9f]), endingAt: 2, render: render))
    #expect(try !replay.feed(Data([0x92, 0xbb]), endingAt: 4, render: render))
    #expect(rendered == Data("💻".utf8))
    #expect(try replay.feed(Data("tail".utf8), endingAt: 12, render: render))
    #expect(try !replay.feed(Data("il+".utf8), endingAt: 13, render: render))
    #expect(try !replay.feed(Data("tail".utf8), endingAt: 12, render: render))
    #expect(rendered == Data(("💻" + TerminalReplay.marker + "tail+").utf8))
    #expect(replay.end == 13)
}
