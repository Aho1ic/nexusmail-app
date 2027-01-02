import Testing
import Foundation
import NexusCore
@testable import NexusMailEngine

@Suite("MailEngine Protocol & DTO Tests")
struct MailEngineProtocolTests {
    @Test func rejectsInvalidConfigurationBeforeDialing() async throws {
        let engine = GoMailEngine()
        let invalidConfig = MailAccountConfig(host: "", username: "user", secret: "pass")
        await #expect(throws: PlatformError.self) {
            _ = try await engine.connect(config: invalidConfig)
        }
    }

    /// Port 1 on loopback is closed, so the real bridge must fail to dial. This
    /// is the production path: a failed connection must never yield a session.
    @Test func unreachableServerProducesClassifiedErrorNotASession() async throws {
        let engine = GoMailEngine()
        let config = MailAccountConfig(host: "127.0.0.1", port: 1, username: "user", secret: "pass")
        await #expect(throws: PlatformError.self) {
            _ = try await engine.connect(config: config)
        }
    }


    /// The reader tells a message that cannot be parsed from a connection that failed by this reason alone.
    @Test func aMessageThatCannotBeParsedIsMarked() {
        func mapped(_ text: String) -> PlatformError {
            GoMailEngine.map(NSError(domain: "go", code: 1, userInfo: [NSLocalizedDescriptionKey: text]))
        }
        #expect(mapped("malformed: the message could not be parsed").reason == PlatformErrorReason.messageUnreadable)
        #expect(mapped("network: reset").reason == nil)
        #expect(mapped("too_large: message exceeds the parse limit").code == .messageTooLarge)
    }

    @Test func dtoSerializationRoundtrip() throws {
        let header = MessageHeaderDTO(
            uid: 42,
            messageId: "<test42@domain.com>",
            from: "alice@domain.com",
            subject: "Quarterly Report",
            dateMs: 1791590400000,
            flags: ["\\Seen"],
            sizeBytes: 4096
        )

        let encoder = JSONEncoder()
        let data = try encoder.encode(header)

        let decoder = JSONDecoder()
        let decoded = try decoder.decode(MessageHeaderDTO.self, from: data)

        #expect(decoded.uid == 42)
        #expect(decoded.messageId == "<test42@domain.com>")
        #expect(decoded.subject == "Quarterly Report")
        #expect(decoded.flags == ["\\Seen"])
    }
}
