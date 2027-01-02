import Foundation
import Testing
@testable import NexusMailEngine

struct MessageDetailCompatibilityTests {
    /// What the engine makes of a letter now, through the framework the app has: the app counts the marks and shows the fold.
    @Test func aLetterComesWithoutTrackersAndWithItsHistoryFolded() async throws {
        let raw = """
            From: Ann <ann@example.test>\r\nTo: me@example.test\r\nSubject: Re: Plan\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n\
            <p>Yes.</p><img src="https://a.example/open.gif" width="1" height="1"><img src="https://a.example/plan.png" width="600">\
            <blockquote type="cite"><div>On Dec 1, 2026, at 10:00, B &lt;b@example.test&gt; wrote:</div><p>One</p><p>Two</p></blockquote>\r\n
            """
        let detail = try await POP3MailSession.parseDetail(Data(raw.utf8), uid: 1)
        for page in [detail.htmlBody, try #require(detail.remoteImagesHTML)] {
            #expect(page.components(separatedBy: #"<img data-nexusmail-tracker="""#).count == 2 && !page.contains("open.gif"), "\(page)")
            #expect(page.contains(#"<details data-nexusmail-earlier="1"><summary></summary>"#) && page.contains("plan.png"), "\(page)")
        }
        #expect(detail.parser == 3 && !detail.isFromOlderParser)
        #expect(detail.htmlBody.contains("data-nexusmail-remote-src") && detail.textBody.contains("Yes."))
    }

    /// A body kept from before the engine told a forged result from the provider's own says nothing of who sent it, until it is read again.
    @Test func aBadgeFromBeforeIsNotShown() throws {
        func badge(_ parser: String) throws -> String? {
            try JSONDecoder().decode(MessageDetailDTO.self, from: Data("""
                {"uid":8,"inReplyTo":"","from":"s","to":"l","cc":"","subject":"b","textBody":"","htmlBody":"","snippet":"","attachmentCount":0,
                 "verifiedDomain":"bank.example"\(parser)}
                """.utf8)).verifiedDomain
        }
        #expect(try badge("") == nil && badge(#","parser":0"#) == nil)
        #expect(try badge(#","parser":1"#) == "bank.example" && badge(#","parser":2"#) == "bank.example")
    }

    /// The request and the report as the framework reads them, and a body from before either was.
    @Test func aBodySaysWhatItAsksAndWhatItReports() async throws {
        let letter = """
            From: Ann <ann@example.test>\r\nTo: me@example.test\r\nSubject: Plan\r\nDisposition-Notification-To: "Ann" <Ann@example.test>\r\n\
            List-Id: <plans.example.test>\r\n\r\nHello\r\n
            """
        let asks = try await POP3MailSession.parseDetail(Data(letter.utf8), uid: 1)
        #expect(asks.receiptRequest == MailReceiptRequestDTO(to: ["ann@example.test"], isFromList: true) && asks.report == nil)
        let receipt = """
            From: Lin <lin@example.test>\r\nTo: me@example.test\r\nSubject: Read: Plan\r\nReferences: <old@x> <plan@x>\r\n\
            Content-Type: multipart/report; report-type=disposition-notification; boundary=b\r\n\r\n--b\r\n\r\nRead.\r\n--b\r\n\
            Content-Type: message/disposition-notification\r\n\r\nFinal-Recipient: rfc822;Lin@example.test\r\nDisposition: x/y; deleted\r\n--b--\r\n
            """
        let report = try await POP3MailSession.parseDetail(Data(receipt.utf8), uid: 2)
        #expect(report.report == MailReportDTO(kind: .receipt, outcome: MailReportDTO.deleted, originalIDs: ["<plan@x>"], recipient: "lin@example.test"))
        #expect(report.receiptRequest == MailReceiptRequestDTO())
        for detail in [asks, report] { #expect(try PropertyListDecoder().decode(MessageDetailDTO.self, from: PropertyListEncoder().encode(detail)) == detail) }
        let old = try JSONDecoder().decode(MessageDetailDTO.self, from: Data("""
            {"uid":8,"inReplyTo":"","from":"s","to":"l","cc":"","subject":"b","textBody":"","htmlBody":"","snippet":"","attachmentCount":0,"parser":3}
            """.utf8))
        #expect(old.receiptRequest == nil && old.report == nil && !old.isFromOlderParser)
    }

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
        #expect(decoded.maskCodes == nil && decoded.maskLinks == nil)
        #expect(decoded.isFromOlderParser)
        // What it is from is kept with it, or it would be fetched again each time it is opened.
        #expect(try !JSONDecoder().decode(MessageDetailDTO.self, from: JSONEncoder().encode(MessageDetailDTO(uid: 8, from: "", to: "", subject: "", textBody: "", htmlBody: ""))).isFromOlderParser)
        #expect(try JSONDecoder().decode(MessageDetailDTO.self, from: JSONEncoder().encode(decoded)).isFromOlderParser)
    }

    /// What is only to be hidden is kept with the body: the next launch reads it from the cache, and hides it as well.
    @Test func whatIsOnlyToBeHiddenRoundTripsBesideWhatIsOffered() throws {
        let links = ["https://example.test/confirm-deletion/1", "https://example.test/cancel/2"]
        let dto = MessageDetailDTO(uid: 8, from: "sender", to: "local", subject: "body", textBody: "full", htmlBody: "", maskCodes: ["619274"], maskLinks: links)
        let decoded = try PropertyListDecoder().decode(MessageDetailDTO.self, from: PropertyListEncoder().encode(dto))
        #expect(decoded == dto && decoded.maskCodes == ["619274"] && decoded.maskLinks == links)
        #expect(decoded.otpCode == nil && decoded.signInLink == nil)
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
