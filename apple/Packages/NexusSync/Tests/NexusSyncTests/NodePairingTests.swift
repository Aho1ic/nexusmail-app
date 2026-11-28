import Foundation
import Testing
@testable import NexusSync

@Suite("Node pairing QR and redemption")
struct NodePairingTests {
    private func payload(
        v: Int = 1, origin: String = "https://node.example", apiMajor: Int = 1,
        scopes: [String] = ["a.read", "b.read", "sync.ciphertext"]
    ) -> String {
        let scopeList = scopes.map { "\"\($0)\"" }.joined(separator: ",")
        return """
        {"v":\(v),"origin":"\(origin)","instance_id":"inst-1","api_major":\(apiMajor),\
        "invite_id":"inv-1","pairing_code":"abc123","scopes":[\(scopeList)]}
        """
    }

    @Test func parsesValidHTTPSInvite() throws {
        let invite = try PairingInvite(qrPayload: payload())
        #expect(invite.instanceID == "inst-1")
        #expect(invite.pairingCode == "abc123")
        #expect(invite.scopes == [.aRead, .bRead, .syncCiphertext])
        #expect(invite.nodeFingerprint == "node.example")
        #expect(invite.redeemURL.absoluteString == "https://node.example/api/device/v1/pair/redeem")
        #expect(invite.capabilitySummary.count == 3)
    }

    @Test func rejectsInsecureOrigin() {
        #expect(throws: NodePairingError.insecureOrigin) {
            _ = try PairingInvite(qrPayload: payload(origin: "http://node.example"))
        }
    }

    @Test func rejectsUnsupportedVersion() {
        #expect(throws: NodePairingError.unsupportedVersion(2)) {
            _ = try PairingInvite(qrPayload: payload(v: 2))
        }
    }

    @Test func rejectsUnsupportedAPIMajor() {
        #expect(throws: NodePairingError.unsupportedAPIMajor(9)) {
            _ = try PairingInvite(qrPayload: payload(apiMajor: 9))
        }
    }

    @Test func rejectsUnknownScope() {
        #expect(throws: NodePairingError.unknownScope("domain.write")) {
            _ = try PairingInvite(qrPayload: payload(scopes: ["a.read", "domain.write"]))
        }
    }

    @Test func rejectsMalformedPayload() {
        #expect(throws: NodePairingError.malformedPayload) {
            _ = try PairingInvite(qrPayload: "not json")
        }
    }

    @Test func redeemBodyCarriesOnlyPairingMaterial() throws {
        let invite = try PairingInvite(qrPayload: payload())
        let request = PairingRedeemRequest(
            invite: invite, deviceName: "iPhone", devicePublicKey: Data([1, 2, 3])
        )
        let body = try request.jsonBody()
        let object = try #require(try JSONSerialization.jsonObject(with: body) as? [String: String])
        #expect(object["pairing_code"] == "abc123")
        #expect(object["device_name"] == "iPhone")
        #expect(object["device_public_key"] == Data([1, 2, 3]).base64EncodedString())
        // The body must never carry a master key or mailbox credential.
        let text = String(decoding: body, as: UTF8.self).lowercased()
        #expect(!text.contains("api_key"))
        #expect(!text.contains("master"))
        #expect(!text.contains("password"))
    }

    @Test func scopedConnectionHasNoWarningButLegacyDoes() throws {
        let invite = try PairingInvite(qrPayload: payload())
        let scoped = NodeConnectionMode.scoped(invite)
        #expect(scoped.warning == nil)
        #expect(!scoped.isLegacyFullAccess)

        let legacy = NodeConnectionMode.legacyFullAccess(origin: invite.origin)
        #expect(legacy.isLegacyFullAccess)
        #expect(legacy.warning != nil)
    }
}
