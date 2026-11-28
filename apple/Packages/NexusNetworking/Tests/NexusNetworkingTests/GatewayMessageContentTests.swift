import Foundation
import Testing
import NexusCore
@testable import NexusNetworking

/// Opening a received message: `GET /messages/{id}` on both protocols, the read flag, deletion and attachments.
@Suite("Gateway message content")
struct GatewayMessageContentTests {
    @Test func v2DetailDecodesTheOpenAPIShape() async throws {
        let body = """
        {"id":"msg-1","mailbox_id":"mb-1","from":"Example <no-reply@example.com>","to":"x@t.example",
         "subject":"Your code","received_at":1791590000000,"text_body":"Use 246810","html_body":"<p>Use <b>246810</b></p>",
         "otp_codes":["246810"],"is_read":false,"is_starred":false,
         "attachments":[{"id":"att-1","filename":"logo.png","content_type":"image/png","size_bytes":512,"cid":"logo@x"}],
         "revision":3}
        """
        let transport = CannedGatewayTransport([
            ("/api/gateway/v2/messages/msg-1", .init(status: 200, body: body)),
            ("/api/gateway/v2/messages/msg-1/attachments/att-1", .init(status: 200, body: "PNG")),
        ])
        let client = GatewayClient(baseURL: URL(string: "https://gw.example/api/gateway/v2")!, transport: transport)
        let detail = try await client.getMessage(id: "msg-1")
        #expect(detail.htmlBody == "<p>Use <b>246810</b></p>")
        #expect(detail.textBody == "Use 246810")
        #expect(detail.otpCodes == ["246810"])
        #expect(detail.attachments == [GatewayAttachment(id: "att-1", filename: "logo.png", contentType: "image/png", sizeBytes: 512, cid: "logo@x")])
        let data = try await client.attachmentData(messageID: "msg-1", attachmentID: "att-1")
        #expect(String(decoding: data, as: UTF8.self) == "PNG")
    }

    @Test func v2ReadAndDeleteUseTheMessageRoute() async throws {
        let summary = """
        {"id":"msg-1","mailbox_id":"mb-1","from":"a","subject":"s","received_at":1,"has_attachments":false,
         "is_read":true,"is_starred":false,"revision":4}
        """
        let transport = CannedGatewayTransport([("/api/gateway/v2/messages/msg-1", .init(status: 200, body: summary))])
        let client = GatewayClient(baseURL: URL(string: "https://gw.example/api/gateway/v2")!, transport: transport)
        try await client.setMessageRead(id: "msg-1", read: true)
        try await client.deleteMessage(id: "msg-1")
        let requests = transport.requests
        #expect(requests.map(\.httpMethod) == ["PATCH", "DELETE"])
        let patch = try #require(requests.first?.httpBody)
        let json = try #require(try JSONSerialization.jsonObject(with: patch) as? [String: Bool])
        #expect(json == ["is_read": true])
    }

    @Test func legacyDetailMapsTheNodeMessage() async throws {
        let message = """
        {"id":31,"mailbox_id":7,"envelope_from":"bounce@mailer.example","sender":"Example <no-reply@example.com>",
         "recipients":"x@t.example","subject":"Your code","snippet":"Use 246810","body_text":"Use 246810",
         "body_html":"<p>Use 246810</p>","otp_code":"246810",
         "attachments_json":"[{\\"index\\":1,\\"filename\\":\\"a.pdf\\",\\"content_type\\":\\"application/pdf\\",\\"size_bytes\\":2048}]",
         "has_attachments":true,"is_read":false,"received_at":1791590000000,"created_at":1791590000000}
        """
        let transport = CannedGatewayTransport([
            ("/api/v1/gateway/messages/31", .init(status: 200, body: message)),
            ("/api/v1/gateway/messages/31/attachments/1", .init(status: 200, body: "%PDF")),
        ])
        let adapter = LegacyGatewayAdapter(baseURL: URL(string: "https://node.example")!, transport: transport)
        let detail = try await adapter.getMessage(id: "31")
        #expect(detail.id == "31")
        #expect(detail.mailboxId == "7")
        #expect(detail.from == "Example <no-reply@example.com>")
        #expect(detail.htmlBody == "<p>Use 246810</p>")
        #expect(detail.otpCodes == ["246810"])
        #expect(detail.attachments == [GatewayAttachment(id: "1", filename: "a.pdf", contentType: "application/pdf", sizeBytes: 2048)])
        let data = try await adapter.attachmentData(messageID: "31", attachmentID: "1")
        #expect(String(decoding: data, as: UTF8.self) == "%PDF")
    }

    /// Old rows store "null" or "" for the attachment list; the body still opens with no attachments.
    @Test func legacyDetailToleratesAnEmptyAttachmentList() async throws {
        for stored in ["null", "", "not json"] {
            let message = """
            {"id":32,"mailbox_id":7,"envelope_from":"only@mailer.example","sender":"","subject":"x",
             "body_text":"hi","body_html":"","attachments_json":"\(stored)","is_read":true,"received_at":1}
            """
            let adapter = LegacyGatewayAdapter(
                baseURL: URL(string: "https://node.example")!,
                transport: CannedGatewayTransport([("/api/v1/gateway/messages/32", .init(status: 200, body: message))])
            )
            let detail = try await adapter.getMessage(id: "32")
            #expect(detail.attachments.isEmpty)
            #expect(detail.from == "only@mailer.example")
        }
    }

    @Test func legacyRefusesANonNumericAttachmentIndex() async throws {
        let adapter = LegacyGatewayAdapter(
            baseURL: URL(string: "https://node.example")!, transport: CannedGatewayTransport([])
        )
        await #expect(throws: PlatformError.self) { _ = try await adapter.attachmentData(messageID: "31", attachmentID: "../x") }
    }
}
