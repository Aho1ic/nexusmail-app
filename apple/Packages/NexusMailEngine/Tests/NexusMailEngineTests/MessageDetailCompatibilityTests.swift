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

    @Test func aBodyCachedBeforeSignaturesWereReadHasNoSecurity() throws {
        let old = Data("""
        {"uid":8,"inReplyTo":"","from":"sender","to":"local","cc":"","subject":"s","textBody":"","htmlBody":"","snippet":"","attachmentCount":1,"attachments":[{"Index":0,"Filename":"smime.p7s","ContentType":"application/pkcs7-signature","SizeBytes":5,"ContentID":""}]}
        """.utf8)
        let decoded = try JSONDecoder().decode(MessageDetailDTO.self, from: old)
        #expect(decoded.security == nil)
        #expect(decoded.predatesSecurityCheck)
    }

    @Test func securityRoundTripsInTheFormTheBodyCacheWrites() throws {
        let signature = MailSignatureDTO(
            status: .intact, name: "Bank", addresses: ["a@b.example"], issuer: "CA", notBefore: 1, notAfter: 2, fromMatches: true, certificates: [Data([1, 2])]
        )
        let dto = MessageDetailDTO(uid: 8, from: "a", to: "b", subject: "s", textBody: "t", htmlBody: "", security: .init(encrypted: .pgp, signature: signature))
        let decoded = try PropertyListDecoder().decode(MessageDetailDTO.self, from: PropertyListEncoder().encode(dto))
        #expect(decoded == dto)
        let future = try JSONDecoder().decode(MailSecurityDTO.self, from: Data(#"{"encrypted":"new","signature":{"status":"new"}}"#.utf8))
        #expect(future.encrypted == nil)
        #expect(future.signature?.status == .unchecked)
    }

    /// The real bridge on the messages OpenSSL signed for the Go tests: its keys and this type's must agree.
    @Test func aSignedMessageComesThroughTheBridge() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("../../../../../internal/mail/testdata/smime").standardizedFileURL
        for name in ["detached-ecdsa.eml", "opaque-stream.eml"] {
            let detail = try await POP3MailSession.parseDetail(try Data(contentsOf: fixtures.appendingPathComponent(name)), uid: 7)
            let signature = try #require(detail.security?.signature)
            #expect(detail.textBody == "お振込を受け付けました。")
            #expect(detail.attachments.map(\.filename) == ["receipt.txt"])
            #expect(signature.status == .intact && signature.fromMatches)
            #expect(signature.name == "Example Bank" && signature.issuer == "NexusMail Test Root")
            #expect(signature.addresses == ["info@bank.example"])
            #expect(signature.certificates.count == 2 && signature.notBefore > 0 && signature.notAfter > signature.notBefore)
            #expect(!detail.predatesSecurityCheck)
        }
    }
}
