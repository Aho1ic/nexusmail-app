import Foundation
import Testing
import NexusCore
@testable import NexusNetworking

@Suite("Gateway realtime events")
struct GatewayEventTests {
    /// The gateway's frame: numeric ids inside `data`, snake-case time. Ids become strings, as everywhere else.
    @Test func aMailReceivedFrameDecodes() throws {
        let frame = #"{"type":"TEMP_MAIL_RECEIVED","sequence":3,"occurred_at":1700000000000,"data":{"mailbox_id":12,"message_id":34}}"#
        let event = try JSONDecoder().decode(GatewayEvent.self, from: Data(frame.utf8))
        #expect(event.type == GatewayEvent.mailReceived)
        #expect(event.sequence == 3)
        #expect(event.occurredAt == 1_700_000_000_000)
        #expect(event.mailboxID == "12")
        #expect(event.messageID == "34")
    }

    /// A frame of another type, or without data, still decodes: the client skips what it does not use rather
    /// than failing the stream.
    @Test func anUnknownFrameDecodesWithoutIdentifiers() throws {
        let frame = #"{"type":"SOMETHING_NEW","sequence":1,"occurred_at":2}"#
        let event = try JSONDecoder().decode(GatewayEvent.self, from: Data(frame.utf8))
        #expect(event.type == "SOMETHING_NEW")
        #expect(event.mailboxID == nil)
    }

    /// The socket carries the credential of its own origin. It used to carry none: the credential is bound to the
    /// `https` origin and the socket URL is `wss`, so the origin check never matched and every upgrade was a 401.
    @Test func theSocketCarriesTheCredentialOfItsOwnOriginOnly() async throws {
        let store = InMemoryCredentialStore()
        let profile = ProfileID(rawValue: "gateway.selfHosted")
        let token = String(repeating: "t", count: 40)
        try store.saveCredential(
            StoredGatewayCredential(origin: URL(string: "https://gw.example:8443")!, credential: .ownerToken(token)),
            for: profile
        )
        let client = APIClient(session: ProfileSession(profileId: profile), credentialStore: store)

        let own = try await client.authorizedWebSocketTask(
            for: URLRequest(url: URL(string: "wss://gw.example:8443/api/gateway/v2/events")!)
        )
        #expect(own.originalRequest?.value(forHTTPHeaderField: "Authorization") == "Bearer \(token)")

        let otherHost = try await client.authorizedWebSocketTask(
            for: URLRequest(url: URL(string: "wss://elsewhere.example:8443/api/gateway/v2/events")!)
        )
        #expect(otherHost.originalRequest?.value(forHTTPHeaderField: "Authorization") == nil)

        let plaintext = try await client.authorizedWebSocketTask(
            for: URLRequest(url: URL(string: "ws://gw.example:8443/api/gateway/v2/events")!)
        )
        #expect(plaintext.originalRequest?.value(forHTTPHeaderField: "Authorization") == nil)
        own.cancel(); otherHost.cancel(); plaintext.cancel()
    }
}
