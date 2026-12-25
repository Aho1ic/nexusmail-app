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

    public init(
        messageId: String, to: String, cc: String = "", bcc: String = "",
        subject: String = "", text: String = "", html: String = "", inReplyTo: String = "", references: [String] = [],
        attachments: [OutgoingAttachmentDTO] = [], fromName: String = "", fromAddress: String = "",
        envelopeFrom: String = "", calendarReply: String? = nil
    ) {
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

    public init(smtp: MailAccountConfig, imap: MailAccountConfig, serverSavesSent: Bool, sentCopy: URL? = nil, bccSelf: String = "") {
        self.smtp = smtp
        self.imap = imap
        self.serverSavesSent = serverSavesSent
        self.sentCopy = sentCopy
        self.bccSelf = bccSelf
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
    public let smtpCode: Int
    /// How long the server asked to be left alone before a retry (Graph's Retry-After on 429 and 503), in seconds.
    public let retryAfterSeconds: Int?

    public init(
        outcome: MailSubmissionOutcome, messageId: String, sentArchiveFailed: Bool = false,
        stage: String = "", smtpCode: Int = 0, retryAfterSeconds: Int? = nil
    ) {
        self.retryAfterSeconds = retryAfterSeconds
        self.outcome = outcome
        self.messageId = messageId
        self.sentArchiveFailed = sentArchiveFailed
        self.stage = stage
        self.smtpCode = smtpCode
    }
}

public protocol MailSubmissionTransport: Sendable {
    func submit(config: MailSubmissionConfig, message: OutgoingMailDTO) async throws -> MailSubmissionResult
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
                        config.serverSavesSent, json, arguments.handle, &error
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
