import MetiqKit
import Testing

@Test func desktopContractTables() throws {
    let history = try #require(DesktopContract.methods[.method_chat_history])
    #expect(history.paramsRequired)
    #expect(history.requestDef == "ChatHistory")
    #expect(history.resultDef == "HistoryResult")
    #expect(DesktopContract.schemaDefs["ChatHistory"]?.contains("\"beforeCursor\"") == true)
    #expect(DesktopContract.events[.event_chat]?.payloadDef == "Chat")
    #expect(DesktopContract.features[.feature_history]?.route == .route_chat)
    for feature in DesktopContract.features.values where feature.status == "planned" || feature.status == "unqualified" {
        #expect(feature.minimumDaemonBuild == nil)
    }
}
