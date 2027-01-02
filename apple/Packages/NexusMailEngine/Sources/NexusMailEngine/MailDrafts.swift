import Foundation
import MailCore
import NexusCore

/// A draft as the Drafts mailbox keeps it: the message the composer would send, plus its formatting record.
public struct OutgoingDraftDTO: Encodable, Sendable, Hashable {
    public let message: OutgoingMailDTO
    /// The composer's formatting record with images referring to their parts by Content-ID; empty for plain text.
    public let rich: String
    /// Where the original under an answer stands in the text; nil when there is none.
    public let quote: DraftQuotePlaceDTO?

    public init(message: OutgoingMailDTO, rich: String = "", quote: DraftQuotePlaceDTO? = nil) {
        self.message = message
        self.rich = rich
        self.quote = quote
    }

    private enum Keys: String, CodingKey { case rich, quote }

    // One flat object: the bridge reads the message's fields and "rich" side by side, and rejects unknown keys.
    public func encode(to encoder: any Encoder) throws {
        try message.encode(to: encoder)
        var container = encoder.container(keyedBy: Keys.self)
        if !rich.isEmpty { try container.encode(rich, forKey: .rich) }
        try container.encodeIfPresent(quote, forKey: .quote)
    }
}

/// How a draft's text is divided, in UTF-16 units: the person's own words end at `own`, the original begins at `at`.
public struct DraftQuotePlaceDTO: Codable, Sendable, Hashable {
    public let own: Int
    public let at: Int
    /// The original as it was laid out; only read back from the mailbox.
    public let html: String?

    public init(own: Int, at: Int, html: String? = nil) { (self.own, self.at, self.html) = (own, at, html) }
}

/// Where the Drafts mailbox now keeps a draft. An empty `mailbox` means that nobody knows: the draft had gone out when the
/// connection ended, and may be there.
public struct RemoteDraftLocation: Codable, Sendable, Hashable {
    public let mailbox: String
    public let uidValidity: Int64
    public let uid: Int64

    public init(mailbox: String, uidValidity: Int64, uid: Int64) {
        self.mailbox = mailbox
        self.uidValidity = uidValidity
        self.uid = uid
    }
}

/// The app's drafts in one account's Drafts mailbox. An empty `mailbox` means the account has none.
public struct RemoteDraftListing: Codable, Sendable, Hashable {
    public struct Item: Codable, Sendable, Hashable {
        public let uid: Int64
        public let messageId: String
        public let dateMs: Int64
        /// `fetch` would download the copy and refuse it.
        public let tooLarge: Bool

        public init(uid: Int64, messageId: String, dateMs: Int64, tooLarge: Bool = false) {
            self.uid = uid
            self.messageId = messageId
            self.dateMs = dateMs
            self.tooLarge = tooLarge
        }
    }

    public let mailbox: String
    public let uidValidity: Int64
    public let drafts: [Item]
    /// False when the mailbox held more messages than one listing reads; `oldestUid` is then the oldest UID read.
    public let complete: Bool
    public let oldestUid: Int64

    public init(mailbox: String, uidValidity: Int64, drafts: [Item], complete: Bool = true, oldestUid: Int64 = 0) {
        self.mailbox = mailbox
        self.uidValidity = uidValidity
        self.drafts = drafts
        self.complete = complete
        self.oldestUid = oldestUid
    }
}

/// One draft read back from the Drafts mailbox. Attachment files were written into the directory the caller chose.
public struct RemoteDraftContent: Codable, Sendable, Hashable {
    public struct Attachment: Codable, Sendable, Hashable {
        public let path: String
        public let filename: String
        public let contentType: String
        public let contentId: String
        public let sizeBytes: Int64

        public init(path: String, filename: String, contentType: String, contentId: String = "", sizeBytes: Int64) {
            self.path = path
            self.filename = filename
            self.contentType = contentType
            self.contentId = contentId
            self.sizeBytes = sizeBytes
        }
    }

    public let messageId: String
    public let to: String
    public let cc: String
    public let bcc: String
    public let subject: String
    public let text: String
    public let html: String
    public let inReplyTo: String
    public let references: [String]
    public let rich: String
    public let attachments: [Attachment]
    /// The bare address the draft is from; empty when it had none (or an older engine did not say).
    public let from: String
    /// Where the original under an answer stands; nil when there is none, or another program wrote in the text since.
    public let quote: DraftQuotePlaceDTO?
    public let important: Bool?

    public init(
        messageId: String, from: String = "", to: String = "", cc: String = "", bcc: String = "", subject: String = "",
        text: String = "", html: String = "", inReplyTo: String = "", references: [String] = [], rich: String = "",
        attachments: [Attachment] = [], quote: DraftQuotePlaceDTO? = nil, important: Bool? = nil
    ) {
        self.quote = quote
        self.important = important
        self.messageId = messageId
        self.from = from
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.text = text
        self.html = html
        self.inReplyTo = inReplyTo
        self.references = references
        self.rich = rich
        self.attachments = attachments
    }
}

/// Keeps the app's drafts in the account's own Drafts mailbox over IMAP, so the person's other devices can open them.
/// Nothing goes anywhere but the person's mail server.
public protocol MailDraftTransport: Sendable {
    /// Throws only when the mailbox has no whole copy of `draft` from it.
    func save(imap: MailAccountConfig, draft: OutgoingDraftDTO) async throws -> RemoteDraftLocation
    func list(imap: MailAccountConfig) async throws -> RemoteDraftListing
    func fetch(imap: MailAccountConfig, at location: RemoteDraftLocation, attachmentsInto directory: URL) async throws -> RemoteDraftContent
    /// Removes a draft's copies: every one, or with `upTo` that one and those before it. A later one was written on another
    /// device.
    func delete(imap: MailAccountConfig, messageId: String, upTo uid: Int64?) async throws
    /// Moves the copies of a sent message (by Message-ID) from the account's Sent mailbox to its Trash and returns how
    /// many it moved. Never erases: an account without a Trash mailbox fails, one without a Sent mailbox moves nothing.
    func trashSentCopy(imap: MailAccountConfig, messageId: String) async throws -> Int
}

extension MailDraftTransport {
    public func trashSentCopy(imap: MailAccountConfig, messageId: String) async throws -> Int {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持删除已发送的邮件。"))
    }
}

public struct GoMailDraftTransport: MailDraftTransport {
    public init() {}

    public func save(imap: MailAccountConfig, draft: OutgoingDraftDTO) async throws -> RemoteDraftLocation {
        let json = String(decoding: try JSONEncoder().encode(draft), as: UTF8.self)
        let value = try await Self.call(imap) { config, handle, error in
            MobilebridgeSaveDraft(config, imap.secret, json, handle, &error)
        }
        return try Self.decode(RemoteDraftLocation.self, value)
    }

    public func list(imap: MailAccountConfig) async throws -> RemoteDraftListing {
        let value = try await Self.call(imap) { config, handle, error in
            MobilebridgeListDraftsJSON(config, imap.secret, handle, &error)
        }
        return try Self.decode(RemoteDraftListing.self, value)
    }

    public func fetch(imap: MailAccountConfig, at location: RemoteDraftLocation, attachmentsInto directory: URL) async throws -> RemoteDraftContent {
        let path = directory.standardizedFileURL.path
        let value = try await Self.call(imap) { config, handle, error in
            MobilebridgeFetchDraftJSON(config, imap.secret, location.mailbox, location.uidValidity, location.uid, path, handle, &error)
        }
        return try Self.decode(RemoteDraftContent.self, value)
    }

    public func delete(imap: MailAccountConfig, messageId: String, upTo uid: Int64?) async throws {
        _ = try await Self.call(imap) { config, handle, error -> String? in
            MobilebridgeDeleteDraft(config, imap.secret, messageId, uid ?? 0, handle, &error) ? "" : nil
        }
    }

    public func trashSentCopy(imap: MailAccountConfig, messageId: String) async throws -> Int {
        let value = try await Self.call(imap) { config, handle, error -> String? in
            var moved: Int64 = 0
            return MobilebridgeTrashSentCopy(config, imap.secret, messageId, handle, &moved, &error) ? String(moved) : nil
        }
        return Int(value) ?? 0
    }

    /// Runs one blocking bridge call off the caller's executor; cancelling the task cancels the call.
    private static func call(
        _ imap: MailAccountConfig,
        _ body: @escaping @Sendable (MobilebridgeConnectConfig, MobilebridgeCancelHandle, inout NSError?) -> String?
    ) async throws -> String {
        try Task.checkCancellation()
        guard let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not create a cancellation handle")
        }
        let arguments = DraftArguments(config: try GoMailSubmissionTransport.bridgeConfig(imap), handle: handle)
        let reply = await withTaskCancellationHandler {
            await Task.detached(priority: .utility) {
                var error: NSError?
                let value = body(arguments.config, arguments.handle, &error)
                return DraftBridgeReply(value: value, error: error)
            }.value
        } onCancel: {
            arguments.handle.cancel()
        }
        guard let value = reply.value, reply.error == nil else { throw GoMailEngine.map(reply.error) }
        return value
    }

    private static func decode<T: Decodable>(_ type: T.Type, _ value: String) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: Data(value.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "The drafts mailbox answered with something unreadable")
        }
    }
}

private struct DraftArguments: @unchecked Sendable {
    let config: MobilebridgeConnectConfig
    let handle: MobilebridgeCancelHandle
}

private struct DraftBridgeReply: @unchecked Sendable {
    let value: String?
    let error: NSError?
}
