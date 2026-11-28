import Foundation
import Testing
@testable import NexusMailEngine

struct MessageDetailCompatibilityTests {
    @Test func olderDTOsDecodeWithImagesBlockedAndNoInlineBytes() throws {
        let data = Data("""
        {"uid":8,"inReplyTo":"","from":"sender","to":"local","cc":"","subject":"body","textBody":"complete","htmlBody":"<p>clean</p>","snippet":"short","attachmentCount":0}
        """.utf8)
        let decoded = try JSONDecoder().decode(MessageDetailDTO.self, from: data)
        #expect(decoded.remoteImagesHTML == nil)
        #expect(decoded.inlineImages.isEmpty)
        #expect(decoded.textBody == "complete")
        #expect(decoded.replyTo.isEmpty)
        #expect(decoded.references.isEmpty)
    }

    @Test func inlinePresentationsRoundTripWithoutAnAttachmentDownloadAPI() throws {
        let image = InlineImageDTO(contentId: "pixel", mimeType: "image/png", data: Data([1, 2, 3]))
        let dto = MessageDetailDTO(uid: 8, from: "sender", to: "local", subject: "body", textBody: "full", htmlBody: "<img src='cid:pixel'>", remoteImagesHTML: "<img src='https://example.test/pixel'>", inlineImages: [image])
        let decoded = try JSONDecoder().decode(MessageDetailDTO.self, from: JSONEncoder().encode(dto))
        #expect(decoded == dto)
    }

    @Test func replyToRoundTripsInTheDetailDTO() throws {
        let dto = MessageDetailDTO(uid: 9, replyTo: "Reply Person <reply@example.test>", from: "from@example.test", to: "local@example.test", subject: "Reply", textBody: "body", htmlBody: "")
        let decoded = try JSONDecoder().decode(MessageDetailDTO.self, from: JSONEncoder().encode(dto))
        #expect(decoded.replyTo == "Reply Person <reply@example.test>")
    }

    @Test func mimeAncestorChainRoundTripsInTheDetailDTO() throws {
        let chain = ["<root@example.test>", "<ancestor@example.test>", "<parent@example.test>"]
        let dto = MessageDetailDTO(uid: 10, messageId: "<child@example.test>", inReplyTo: "<parent@example.test>", references: chain, from: "from@example.test", to: "local@example.test", subject: "Reply", textBody: "body", htmlBody: "")
        let decoded = try JSONDecoder().decode(MessageDetailDTO.self, from: JSONEncoder().encode(dto))
        #expect(decoded.references == chain)
        #expect(decoded.messageId == "<child@example.test>")
        #expect(decoded.inReplyTo == "<parent@example.test>")
    }
}
