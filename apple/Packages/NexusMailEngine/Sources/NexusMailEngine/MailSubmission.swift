import Foundation
import MailCore
import NexusCore

/// A locally authored message. Secrets are carried only in account configuration.
public struct OutgoingMailDTO: Codable, Sendable, Hashable {
    public let messageId: String
    public let to: String
    public let cc: String
    public let bcc: String
    public let subject: String
    public let text: String
    /// The formatted rendition of `text`; empty sends plain text only.
    public let html: String
    public let inReplyTo: String
    public let references: [String]
    public let attachments: [OutgoingAttachmentDTO]
    /// The sender's display name beside the account address; empty sends the bare address.
    public let fromName: String
    /// The account's address, for a mailbox whose SMTP login is not the address; empty sends from the login.
    public let fromAddress: String
    /// The SMTP MAIL FROM when it is not `fromAddress`: the mailbox's own address while From is one of its aliases.
    public let envelopeFrom: String
    /// A reply to a meeting invitation: the iCalendar REPLY sent as text/calendar beside the text. Nil (left out of
    /// the JSON) for any other mail.
    public let calendarReply: String?
    /// Makes the mail a read receipt, `text` its words. Nil (left out of the JSON) for any other mail.
    public let receipt: OutgoingReceiptDTO?
    /// Where answers go when that is not the sender's address: one bare address. Nil (left out of the JSON) for the usual case.
    public let replyTo: String?
    /// Marks the mail as one that should not wait. Nil (left out of the JSON) for the usual case.
    public let important: Bool?

    public init(
        messageId: String, to: String, cc: String = "", bcc: String = "",
        subject: String = "", text: String = "", html: String = "", inReplyTo: String = "", references: [String] = [],
        attachments: [OutgoingAttachmentDTO] = [], fromName: String = "", fromAddress: String = "",
        envelopeFrom: String = "", calendarReply: String? = nil, receipt: OutgoingReceiptDTO? = nil,
        replyTo: String? = nil, important: Bool = false
    ) {
        self.replyTo = replyTo.flatMap { $0.isEmpty ? nil : $0 }
        self.important = important ? true : nil
        self.receipt = receipt
        self.calendarReply = calendarReply
        self.fromName = fromName
        self.fromAddress = fromAddress
        self.envelopeFrom = envelopeFrom
        self.messageId = messageId
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.text = text
        self.html = html
        self.inReplyTo = inReplyTo
        self.references = references
        self.attachments = attachments
    }
}

/// What a read receipt says of the mail that was read, for the program that gets it. With it the bridge takes no HTML, files, references or
/// In-Reply-To: a receipt is no answer.
public struct OutgoingReceiptDTO: Codable, Sendable, Hashable {
    /// The person's address the mail was sent to.
    public let finalRecipient: String
    /// The mail's Message-ID, brackets included, or empty.
    public let originalMessageId: String

    public init(finalRecipient: String, originalMessageId: String) {
        self.finalRecipient = finalRecipient; self.originalMessageId = originalMessageId
    }
}

/// A file attached to an outgoing message. Only its path crosses the bridge; Go reads the file while composing.
public struct OutgoingAttachmentDTO: Codable, Sendable, Hashable {
    public let path: String
    public let filename: String
    public let contentType: String
    /// Set only for an image the HTML shows inline through "cid:".
    public let contentId: String

    public init(path: String, filename: String, contentType: String, contentId: String = "") {
        self.path = path
        self.filename = filename
        self.contentType = contentType
        self.contentId = contentId
    }
}

public struct MailSubmissionConfig: Sendable, Hashable {
    public let smtp: MailAccountConfig
    public let imap: MailAccountConfig
    public let serverSavesSent: Bool
    /// For a mailbox whose server has no Sent mailbox (one read over POP3): where the accepted document is written,
    /// for this device's own Sent folder, in place of an IMAP APPEND. `imap` is then not used.
    public let sentCopy: URL?
    /// With `sentCopy`: the account's own address, sent a copy no header names ("Bcc yourself"), or empty.
    public let bccSelf: String
    /// A Gmail account signed in with Google: when its SMTP connection cannot open at all (465/587 blocked), the
    /// bridge sends the same message through the Gmail API over HTTPS, straight to Google. The bridge also checks the
    /// OAuth login and Google's SMTP host, so another provider's token never goes to Google.
    public let gmailAPIFallback: Bool

    public init(
        smtp: MailAccountConfig, imap: MailAccountConfig, serverSavesSent: Bool, sentCopy: URL? = nil, bccSelf: String = "",
        gmailAPIFallback: Bool = false
    ) {
        self.smtp = smtp
        self.imap = imap
        self.serverSavesSent = serverSavesSent
        self.sentCopy = sentCopy
        self.bccSelf = bccSelf
        self.gmailAPIFallback = gmailAPIFallback
    }
}

public enum MailSubmissionOutcome: String, Codable, Sendable, Hashable {
    case sent, retryable, permanent, unknown
}

public struct MailSubmissionResult: Sendable, Hashable, Codable {
    public let outcome: MailSubmissionOutcome
    public let messageId: String
    public let sentArchiveFailed: Bool
    public let stage: String
    /// The SMTP reply code; for the `gmail-api` stages, the HTTP status.
    public let smtpCode: Int
    /// How long the server asked to be left alone before a retry (Graph's Retry-After on 429 and 503), in seconds.
    public let retryAfterSeconds: Int?
    /// `gmail-api` when the message went, or was tried, through the Gmail API instead of SMTP; empty for SMTP.
    public let via: String
    /// The place, from 1, of the recipient the server refused, counted over `to`, `cc` and `bcc`; 0 when it is not about one.
    public let recipient: Int

    /// How the person's own copy came to the Sent mailbox, or did not, when that took more than one plain try: the ends of the tries, such
    /// as `refused-no,ok`. Tokens of the bridge's own, for the diagnostics.
    public let filing: String

    public static let viaGmailAPI = "gmail-api"

    public init(
        outcome: MailSubmissionOutcome, messageId: String, sentArchiveFailed: Bool = false,
        stage: String = "", smtpCode: Int = 0, retryAfterSeconds: Int? = nil, via: String = "", recipient: Int = 0, filing: String = ""
    ) {
        self.filing = filing
        self.recipient = recipient
        self.retryAfterSeconds = retryAfterSeconds
        self.outcome = outcome
        self.messageId = messageId
        self.sentArchiveFailed = sentArchiveFailed
        self.stage = stage
        self.smtpCode = smtpCode
        self.via = via
    }

    private enum CodingKeys: String, CodingKey {
        case outcome, messageId, sentArchiveFailed, stage, smtpCode, retryAfterSeconds, via, recipient, filing
    }

    public init(from decoder: any Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        outcome = try container.decode(MailSubmissionOutcome.self, forKey: .outcome)
        messageId = try container.decode(String.self, forKey: .messageId)
        sentArchiveFailed = try container.decode(Bool.self, forKey: .sentArchiveFailed)
        stage = try container.decode(String.self, forKey: .stage)
        smtpCode = try container.decode(Int.self, forKey: .smtpCode)
        retryAfterSeconds = try container.decodeIfPresent(Int.self, forKey: .retryAfterSeconds)
        via = try container.decodeIfPresent(String.self, forKey: .via) ?? ""
        recipient = try container.decodeIfPresent(Int.self, forKey: .recipient) ?? 0
        filing = try container.decodeIfPresent(String.self, forKey: .filing) ?? ""
    }
}

public protocol MailSubmissionTransport: Sendable {
    func submit(config: MailSubmissionConfig, message: OutgoingMailDTO) async throws -> MailSubmissionResult
    /// Puts the person's own copy of a message that was sent, and could not be filed then, in the Sent mailbox, unless it is there. It
    /// sends nothing.
    func file(imap: MailAccountConfig, message: OutgoingMailDTO, sentAtMs: Int64) async throws -> MailFilingResult
}

/// Whether the copy is in the Sent mailbox now, and how it came there or did not (`MailSubmissionResult.filing`).
public struct MailFilingResult: Sendable, Hashable, Codable {
    public let filed: Bool
    public let filing: String

    public init(filed: Bool, filing: String = "") { self.filed = filed; self.filing = filing }
}

public extension MailSubmissionTransport {
    func file(imap: MailAccountConfig, message: OutgoingMailDTO, sentAtMs: Int64) async throws -> MailFilingResult { MailFilingResult(filed: false) }
}

/// Runs SMTP and optional Sent APPEND entirely inside the local Go bridge.
public struct GoMailSubmissionTransport: MailSubmissionTransport {
    public init() {}

    public func submit(config: MailSubmissionConfig, message: OutgoingMailDTO) async throws -> MailSubmissionResult {
        // Cancellation before work starts has no delivery ambiguity. Once the
        // bridge begins, only its delivery verdict can say whether retry is safe.
        try Task.checkCancellation()
        let encoded = try JSONEncoder().encode(message)
        guard let json = String(data: encoded, encoding: .utf8),
              let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not prepare mail submission")
        }
        let arguments = SubmissionArguments(
            smtp: try Self.bridgeConfig(config.smtp),
            imap: config.sentCopy == nil ? try Self.bridgeConfig(config.imap) : MobilebridgeConnectConfig(),
            handle: handle
        )
        let reply = await withTaskCancellationHandler {
            await Task.detached(priority: .userInitiated) {
                var error: NSError?
                let value: String
                if let copy = config.sentCopy {
                    value = MobilebridgeSubmitSavingCopy(
                        arguments.smtp, config.smtp.secret, json, config.bccSelf, copy.standardizedFileURL.path, arguments.handle, &error
                    )
                } else {
                    value = MobilebridgeSubmit(
                        arguments.smtp, config.smtp.secret, arguments.imap, config.imap.secret,
                        config.serverSavesSent, config.gmailAPIFallback, json, arguments.handle, &error
                    )
                }
                return SubmissionBridgeReply(value: value, error: error)
            }.value
        } onCancel: {
            arguments.handle.cancel()
        }
        // Do not check cancellation here: SMTP may already have accepted the
        // message, or the connection may have died after DATA was transmitted.
        return try Self.decodeResult(reply.value, error: reply.error, messageId: message.messageId)
    }

    public func file(imap: MailAccountConfig, message: OutgoingMailDTO, sentAtMs: Int64) async throws -> MailFilingResult {
        try Task.checkCancellation()
        guard let json = String(data: try JSONEncoder().encode(message), encoding: .utf8), let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not prepare the copy")
        }
        let arguments = SubmissionArguments(smtp: MobilebridgeConnectConfig(), imap: try Self.bridgeConfig(imap), handle: handle)
        let reply = await withTaskCancellationHandler {
            await Task.detached(priority: .utility) {
                var error: NSError?
                let value = MobilebridgeFileSent(arguments.imap, imap.secret, json, sentAtMs, arguments.handle, &error)
                return SubmissionBridgeReply(value: value, error: error)
            }.value
        } onCancel: {
            arguments.handle.cancel()
        }
        guard reply.error == nil, let value = reply.value else {
            throw PlatformError(code: .invalidRequest, message: "Invalid outgoing message or mail account")
        }
        return try JSONDecoder().decode(MailFilingResult.self, from: Data(value.utf8))
    }

    /// Once the bridge was invoked, a missing or unreadable response cannot
    /// establish that SMTP did not accept the message. Preserve that ambiguity.
    static func decodeResult(_ value: String?, error: NSError?, messageId: String) throws -> MailSubmissionResult {
        if let value,
           let result = try? JSONDecoder().decode(MailSubmissionResult.self, from: Data(value.utf8)),
           result.messageId == messageId {
            return result
        }
        if let error {
            let code = error.localizedDescription.split(separator: ":", maxSplits: 1).first.map {
                String($0).trimmingCharacters(in: .whitespaces)
            }
            // These are the only errors Submit returns, all during validation
            // before dialing. An unrecognized error (including an ambiguous
            // cancellation from a future bridge) must retain the message.
            if code == "invalid_argument" || code == "too_large" {
                throw PlatformError(code: .invalidRequest, message: "Invalid outgoing message or mail account")
            }
        }
        return MailSubmissionResult(outcome: .unknown, messageId: messageId, stage: "bridge-result")
    }

    static func bridgeConfig(_ config: MailAccountConfig) throws -> MobilebridgeConnectConfig {
        let tlsMode: String
        switch config.tlsMode {
        case "tls", "implicit": tlsMode = "implicit"
        case "starttls": tlsMode = "starttls"
        default: throw PlatformError(code: .invalidRequest, message: "Mail submission requires TLS")
        }
        let value = MobilebridgeConnectConfig()
        value.host = config.host
        value.port = config.port
        value.username = config.username
        value.tlsMode = tlsMode
        value.rootCAPEM = config.rootCAPEM
        value.authType = config.authType == "oauth2" ? "oauth2" : ""
        value.twoStepXOAUTH2 = config.twoStepXOAUTH2
        return value
    }
}

// The configs are constructed once and read only by the detached call. The Go
// cancellation handle itself supports concurrent cancellation.
private struct SubmissionArguments: @unchecked Sendable {
    let smtp: MobilebridgeConnectConfig
    let imap: MobilebridgeConnectConfig
    let handle: MobilebridgeCancelHandle
}

private struct SubmissionBridgeReply: @unchecked Sendable {
    let value: String?
    let error: NSError?
}
