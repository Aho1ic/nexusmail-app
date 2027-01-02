import Foundation
import Testing
@testable import NexusMailEngine

/// Where an answer goes, as the lists say it, and what the parser takes out behind a box.
@Suite("Reply-To in the lists, and pictures behind a box")
struct ReplyToTests {
    @Test func theListSaysWhereAnAnswerGoesOnlyWhereThatIsNotTheSender() throws {
        func read(_ line: String) throws -> [String] {
            let raw = "From: News <news@example.test>\r\n\(line)Subject: x\r\nDate: Fri, 01 Jan 2027 10:00:00 +0800\r\n\r\nx\r\n"
            return try LocalArchiveSession.header(fromMIME: Data(raw.utf8), uid: 1).replyTo
        }
        #expect(try read("Reply-To: Editors <Editors@Press.example>\r\n") == ["editors@press.example"])
        #expect(try read("Reply-To: a@x.example, b@y.example\r\n") == ["a@x.example", "b@y.example"])
        #expect(try read("Reply-To: News@Example.test\r\n").isEmpty && read("").isEmpty)
    }

    @Test func graphSaysTheSenderAgainWhereThereIsNoSuchLine() throws {
        func read(_ addresses: [String]?) throws -> [String] {
            let answers = addresses.map { list in #""replyTo":["# + list.map { #"{"emailAddress":{"address":"\#($0)"}}"# }.joined(separator: ",") + "]," } ?? ""
            let json = #"{"id":"1",\#(answers)"from":{"emailAddress":{"name":"News","address":"news@example.test"}}}"#
            return try JSONDecoder().decode(GraphMessage.self, from: Data(json.utf8)).header(uid: 1).replyTo
        }
        #expect(try read(["Editors@Press.example"]) == ["editors@press.example"])
        #expect(try read(["News@example.test"]).isEmpty && read([]).isEmpty && read(nil).isEmpty)
        #expect(GraphMailSession.select.contains("replyTo"))
    }

    @Test func headersFromBeforeDecodeWithoutIt() throws {
        let old = Data(#"{"uid":1,"from":"a","subject":"s","dateMs":1,"flags":[],"sizeBytes":0}"#.utf8)
        #expect(try JSONDecoder().decode(MessageHeaderDTO.self, from: old).replyTo.isEmpty)
        let header = MessageHeaderDTO(uid: 1, from: "a", subject: "s", dateMs: 1, replyTo: ["b@x.test"])
        #expect(try JSONDecoder().decode(MessageHeaderDTO.self, from: JSONEncoder().encode(header)) == header)
    }

    @Test func aCountingPictureBehindABoxIsGoneWithPicturesShownToo() async throws {
        let raw = "From: News <news@example.test>\r\nSubject: x\r\nContent-Type: text/html; charset=utf-8\r\n\r\n"
            + #"<p>Words</p><div style="width:1px;height:1px;background:url('https://t.example.test/open?id=1')"></div>"#
            + #"<div style="height:200px;background:url('https://t.example.test/banner.png')">Sale</div>"# + "\r\n"
        let detail = try await POP3MailSession.parseDetail(Data(raw.utf8), uid: 1)
        for page in [detail.htmlBody, detail.remoteImagesHTML ?? ""] {
            #expect(!page.contains("open?id") && page.contains("banner.png"), "\(page)")
            #expect(page.components(separatedBy: #"<img data-nexusmail-tracker="""#).count == 2)
        }
    }

    @Test func theSenderAloneGivesAwayWhatTheyPretend() {
        #expect(GoMailEngine.phishing(sender: "service@paypal.com <service@mail.example.net>").map(\.level) == ["danger"])
        #expect(GoMailEngine.phishing(sender: "Ann <ann@example.test>").isEmpty && GoMailEngine.phishing(sender: "").isEmpty)
    }
}
