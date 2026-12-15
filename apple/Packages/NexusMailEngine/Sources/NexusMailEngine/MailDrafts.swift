import Foundation
import MailCore
import NexusCore

/// A draft as the Drafts mailbox keeps it: the message the composer would send, plus its formatting record.
public struct OutgoingDraftDTO: Encodable, Sendable, Hashable {
    public let message: OutgoingMailDTO
    /// The composer's formatting record with images referring to their parts by Content-ID; empty for plain text.
    public let rich: String

    public init(message: OutgoingMailDTO, rich: String = "") {
        self.message = message
        self.rich = rich
    }

    private enum Keys: String, CodingKey { case rich }

    // One flat object: the bridge reads the message's fields and "rich" side by side, and rejects unknown keys.
    public func encode(to encoder: any Encoder) throws {
        try message.encode(to: encoder)
        if !rich.isEmpty {
            var container = encoder.container(keyedBy: Keys.self)
            try container.encode(rich, forKey: .rich)
        }
    }
}

/// Where the Drafts mailbox now keeps a draft.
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

        public init(uid: Int64, messageId: String, dateMs: Int64) {
            self.uid = uid
            self.messageId = messageId
            self.dateMs = dateMs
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

    public init(
        messageId: String, from: String = "", to: String = "", cc: String = "", bcc: String = "", subject: String = "",
        text: String = "", html: String = "", inReplyTo: String = "", references: [String] = [], rich: String = "",
        attachments: [Attachment] = []
    ) {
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
    func save(imap: MailAccountConfig, draft: OutgoingDraftDTO) async throws -> RemoteDraftLocation
    func list(imap: MailAccountConfig) async throws -> RemoteDraftListing
    func fetch(imap: MailAccountConfig, at location: RemoteDraftLocation, attachmentsInto directory: URL) async throws -> RemoteDraftContent
    func delete(imap: MailAccountConfig, messageId: String) async throws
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

    public func delete(imap: MailAccountConfig, messageId: String) async throws {
        _ = try await Self.call(imap) { config, handle, error -> String? in
            MobilebridgeDeleteDraft(config, imap.secret, messageId, handle, &error) ? "" : nil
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
