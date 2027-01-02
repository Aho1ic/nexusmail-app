import Darwin
import Foundation
import Testing
import MailCore
import NexusCore
@testable import NexusMailEngine

@Suite("Local mail submission")
struct MailSubmissionTests {
    @Test func messageAndVerdictsRoundTripWithoutAccountSecrets() throws {
        let message = OutgoingMailDTO(
            messageId: "<stable@example.test>", to: "to@example.test", bcc: "bcc@example.test",
            subject: "Reply", text: "Body", inReplyTo: "<parent@example.test>", references: ["<parent@example.test>"]
        )
        let data = try JSONEncoder().encode(message)
        #expect(try JSONDecoder().decode(OutgoingMailDTO.self, from: data) == message)
        #expect(!String(decoding: data, as: UTF8.self).contains("secret"))
        for outcome in [MailSubmissionOutcome.sent, .retryable, .permanent, .unknown] {
            let result = MailSubmissionResult(outcome: outcome, messageId: message.messageId)
            #expect(try JSONDecoder().decode(MailSubmissionResult.self, from: JSONEncoder().encode(result)) == result)
        }
    }

    /// The two sides name the fields alike, and what is composed is read back as the receipt it is.
    @Test func aReceiptIsComposedAndReadBack() async throws {
        let receipt = OutgoingMailDTO(
            messageId: "<receipt@example.test>", to: "ann@example.test", subject: "已读回执：报价", text: "您的邮件已显示。", fromAddress: "me@example.test",
            receipt: OutgoingReceiptDTO(finalRecipient: "me@example.test", originalMessageId: "<1154.JavaMail.\"ann@example.test\"@host-07>")
        )
        var error: NSError?
        let composed = MobilebridgeComposeGraphMIME("me@example.test", String(decoding: try JSONEncoder().encode(receipt), as: UTF8.self), &error)
        let raw = try #require(composed, "\(String(describing: error))")
        let detail = try await POP3MailSession.parseDetail(raw, uid: 1)
        #expect(detail.report == MailReportDTO(
            kind: .receipt, outcome: MailReportDTO.displayed, originalIDs: ["<1154.JavaMail.\"ann@example.test\"@host-07>"], recipient: "me@example.test"
        ))
        #expect(detail.subject == "已读回执：报价" && detail.textBody == "您的邮件已显示。" && detail.inReplyTo.isEmpty && detail.attachments.isEmpty)
        // Any other mail says nothing of it.
        #expect(try !String(decoding: JSONEncoder().encode(OutgoingMailDTO(messageId: "<a@b>", to: "c@d")), as: UTF8.self).contains("receipt"))
    }

    @Test func acceptedMailWithArchiveFailureStaysSent() throws {
        let data = Data("""
        {"outcome":"sent","messageId":"<stable@example.test>","sentArchiveFailed":true,"stage":"sent-archive","smtpCode":0}
        """.utf8)
        let result = try JSONDecoder().decode(MailSubmissionResult.self, from: data)
        #expect(result.outcome == .sent)
        #expect(result.sentArchiveFailed)
    }

    @Test func aGmailAPISendSaysSoAndAnOlderBridgeResultStillDecodes() throws {
        let viaAPI = try JSONDecoder().decode(MailSubmissionResult.self, from: Data("""
        {"outcome":"sent","messageId":"<stable@example.test>","sentArchiveFailed":false,"stage":"","smtpCode":0,"via":"gmail-api"}
        """.utf8))
        #expect(viaAPI.outcome == .sent)
        #expect(viaAPI.via == MailSubmissionResult.viaGmailAPI)
        let refused = try JSONDecoder().decode(MailSubmissionResult.self, from: Data("""
        {"outcome":"permanent","messageId":"<stable@example.test>","sentArchiveFailed":false,"stage":"gmail-api","smtpCode":401,"via":"gmail-api"}
        """.utf8))
        #expect(refused.stage == "gmail-api" && refused.smtpCode == 401)
        let older = try JSONDecoder().decode(MailSubmissionResult.self, from: Data("""
        {"outcome":"sent","messageId":"<stable@example.test>","sentArchiveFailed":false,"stage":"","smtpCode":0}
        """.utf8))
        #expect(older.via.isEmpty && older.recipient == 0)
        let recipient = try JSONDecoder().decode(MailSubmissionResult.self, from: Data("""
        {"outcome":"permanent","messageId":"<stable@example.test>","sentArchiveFailed":false,"stage":"rcpt-to","smtpCode":550,"recipient":2,"via":""}
        """.utf8))
        #expect(recipient.recipient == 2)
        #expect(try JSONDecoder().decode(MailSubmissionResult.self, from: JSONEncoder().encode(viaAPI)) == viaAPI)
    }

    @Test func unreadableBridgeResultsPreserveDeliveryAmbiguity() throws {
        let id = "<stable@example.test>"
        for value in [nil, "", "invalid JSON", "{\"outcome\":\"sent\",\"messageId\":\"other\"}"] as [String?] {
            let result = try GoMailSubmissionTransport.decodeResult(value, error: nil, messageId: id)
            #expect(result.outcome == .unknown)
            #expect(result.messageId == id)
            #expect(result.stage == "bridge-result")
        }
        for code in ["network", "protocol", "canceled"] {
            let error = NSError(domain: "go", code: 1, userInfo: [NSLocalizedDescriptionKey: "\(code): server supplied content"])
            #expect(try GoMailSubmissionTransport.decodeResult(nil, error: error, messageId: id).outcome == .unknown)
        }
    }

    @Test func onlyKnownPreflightErrorsThrowAndAcceptedVerdictsWin() throws {
        let id = "<stable@example.test>"
        let error = NSError(domain: "go", code: 1, userInfo: [NSLocalizedDescriptionKey: "invalid_argument: invalid message"])
        #expect(throws: PlatformError.self) {
            try GoMailSubmissionTransport.decodeResult(nil, error: error, messageId: id)
        }
        let accepted = MailSubmissionResult(outcome: .sent, messageId: id)
        let value = String(decoding: try JSONEncoder().encode(accepted), as: UTF8.self)
        #expect(try GoMailSubmissionTransport.decodeResult(value, error: error, messageId: id) == accepted)
    }

    @Test func cancellingTheSwiftTaskInterruptsTheSMTPHandshake() async throws {
        let listener = try SubmissionSilentListener()
        defer { listener.close() }
        let account = MailAccountConfig(host: "127.0.0.1", port: listener.port, username: "sender@example.test", secret: "secret")
        let config = MailSubmissionConfig(smtp: account, imap: account, serverSavesSent: true)
        let message = OutgoingMailDTO(messageId: "<cancel@example.test>", to: "to@example.test", text: "Body")
        let task = Task { try await GoMailSubmissionTransport().submit(config: config, message: message) }
        try await Task.sleep(for: .milliseconds(300))
        let started = ContinuousClock.now
        task.cancel()
        let result = try await task.value
        #expect(ContinuousClock.now - started < .seconds(5))
        // The call began before cancellation; return Go's structured verdict,
        // rather than replacing any post-DATA verdict with CancellationError.
        #expect(result.outcome == .retryable)
        #expect(result.stage == "connect")
    }

    @Test func unencryptedSubmissionIsRejectedBeforeDial() async {
        let account = MailAccountConfig(host: "127.0.0.1", port: 1, tlsMode: "none", username: "sender@example.test", secret: "secret")
        do {
            _ = try await GoMailSubmissionTransport().submit(
                config: MailSubmissionConfig(smtp: account, imap: account, serverSavesSent: true),
                message: OutgoingMailDTO(messageId: "<invalid@example.test>", to: "to@example.test")
            )
            Issue.record("Unencrypted SMTP was accepted")
        } catch let error as PlatformError {
            #expect(error.code == .invalidRequest)
        } catch {
            Issue.record("Unexpected argument error")
        }
    }
}

private final class SubmissionSilentListener {
    let port: Int
    private let descriptor: Int32

    init() throws {
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.EIO) }
        var address = sockaddr_in()
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        address.sin_family = sa_family_t(AF_INET)
        address.sin_addr.s_addr = inet_addr("127.0.0.1")
        let result = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
        }
        guard result == 0, listen(fd, 8) == 0 else {
            Darwin.close(fd)
            throw POSIXError(.EADDRINUSE)
        }
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        let named = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &length) }
        }
        guard named == 0 else {
            Darwin.close(fd)
            throw POSIXError(.EIO)
        }
        descriptor = fd
        port = Int(UInt16(bigEndian: address.sin_port))
    }

    func close() { Darwin.close(descriptor) }
}
