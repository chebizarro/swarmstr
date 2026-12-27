import MetiqKit
import Testing
import Vision
@testable import MetiqApp

@MainActor struct MemorySyncTests {
    private func event(_ state: String, id: String = "ours", _ fields: [String: JSONValue] = [:]) -> JSONValue {
        .object(["id": .string(id), "kind": .string("pair"), "state": .string(state)].merging(fields) { _, value in value })
    }

    @Test func MemoryPairingShowsCodeBeforeTransfer() throws {
        let ceremony = MemorySyncCeremony()
        ceremony.begin("pair")
        #expect(ceremony.confirm(true, passphrase: "test secret") == nil)
        ceremony.receive(event("compare", id: "other", ["code": .string("999999")]))
        ceremony.receive(event("compare", ["code": .string("001234"), "ignoredOffers": .integer(1)]))
        #expect(ceremony.code == nil)
        ceremony.started(.object(["pairingId": .string("ours"), "uri": .string("nostrpair://example")]))
        #expect(ceremony.uri == "nostrpair://example")
        #expect(ceremony.code == "001234")
        #expect(ceremony.ignored == 1)
        let image = try #require(MemorySyncView.qrImage("nostrpair://example"))
        let scan = VNDetectBarcodesRequest()
        scan.symbologies = [.qr]
        try VNImageRequestHandler(cgImage: image).perform([scan])
        #expect(scan.results?.first?.payloadStringValue == "nostrpair://example")
        #expect(ceremony.confirm(true, passphrase: "") == nil)
        let request = ceremony.confirm(true, passphrase: "test secret")
        #expect(request?["passphrase"] == .string("test secret"))
        #expect(ceremony.code == nil)
        #expect(ceremony.confirm(true, passphrase: "test secret") == nil)
        #expect(!ceremony.message.contains("test secret"))
        ceremony.receive(event("transferring"))
        ceremony.receive(event("complete"))
        #expect(!ceremony.active)
    }

    @Test func MemoryPairingAbortsOnMismatch() {
        let ceremony = MemorySyncCeremony()
        ceremony.begin("pair")
        ceremony.started(.object(["pairingId": .string("ours")]))
        ceremony.receive(event("compare", ["code": .string("000001")]))
        let request = ceremony.confirm(false, passphrase: "must not leave the field")
        #expect(request?["matches"] == .bool(false))
        #expect(request?["passphrase"] == .string(""))
        ceremony.receive(event("failed", ["reason": .string("codes_do_not_match")]))
        #expect(!ceremony.active)
        #expect(ceremony.message == "The codes did not match. The copy ended.")
        ceremony.receive(event("compare", ["code": .string("123456")]))
        #expect(ceremony.code == nil)
    }

    @Test(arguments: ["codes_do_not_match", "code_mismatch", "pairing_expired", "transfer_outcome_unknown_check_target"])
    func MemoryPairingTerminalReasons(reason: String) {
        let ceremony = MemorySyncCeremony()
        ceremony.begin("pair")
        ceremony.started(.object(["pairingId": .string("ours")]))
        ceremony.receive(event("failed", ["reason": .string(reason)]))
        #expect(!ceremony.active)
        if reason == "pairing_expired" { #expect(ceremony.message.contains("expired")) }
        else if reason == "transfer_outcome_unknown_check_target" { #expect(ceremony.message.contains("Check the destination")) }
        else { #expect(ceremony.message.contains("did not match")) }
    }

    @Test func ApprovalBeforeReplyOpensOnlyTheMatchingSafeURL() {
        let ceremony = MemorySyncCeremony()
        var urls: [String] = []
        ceremony.approve = { urls.append($0.absoluteString) }
        ceremony.begin("connect")
        func authorization(_ id: String, _ url: String) -> JSONValue {
            .object(["id": .string(id), "kind": .string("connect"), "state": .string("authorize"), "authUrl": .string(url)])
        }
        ceremony.receive(authorization("other", "https://other.example"))
        ceremony.receive(authorization("ours", "file:///etc/passwd"))
        ceremony.receive(authorization("ours", "https://signer.example"))
        #expect(urls.isEmpty)
        ceremony.started(.object(["connectId": .string("ours")]))
        ceremony.receive(authorization("ours", "https://signer.example"))
        #expect(urls == ["https://signer.example"])
    }
}
