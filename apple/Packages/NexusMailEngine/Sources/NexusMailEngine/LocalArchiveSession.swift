import Foundation
import MailCore
import NexusCore
import NexusPersistence

/// The local archive ("本地归档"): mail imported from .eml files, with no server behind it. Each message is its
/// original, kept in `directory` under its SHA-256 and listed in `archive_messages` by folder and UID. Opening one
/// parses that file; nothing connects anywhere. Read and star changes live in the message cache alone; deleting one
/// removes its original, since no server keeps another copy.
public actor LocalArchiveSession: MailEngineSession {
    /// The `receiving` value of the archive's account row.
    public static let receiving = "archive"
    /// The archive's folders' UIDVALIDITY: it never changes, nothing renumbers them.
    public static let uidValidity: UInt32 = 1

    private let db: SQLiteDatabase
    private let accountID: String
    private let directory: URL

    public init(db: SQLiteDatabase, accountID: String, directory: URL) {
        self.db = db
        self.accountID = accountID
        self.directory = directory
    }

    public nonisolated var pollSeconds: Int? { nil }

    /// Where the original with this digest is kept.
    public nonisolated static func file(sha256: String, in directory: URL) -> URL {
        directory.appendingPathComponent("\(sha256).eml", isDirectory: false)
    }

    /// The list fields of a message from its original (`HeaderFromMIMEJSON`, as POP3 files its own sent copies).
    public nonisolated static func header(fromMIME raw: Data, uid: UInt32) throws -> MessageHeaderDTO {
        var error: NSError?
        let json = MobilebridgeHeaderFromMIMEJSON(raw, &error)
        if let error { throw GoMailEngine.map(error) }
        guard let parsed = try? JSONDecoder().decode(BridgeMessage.self, from: Data(json.utf8)).dto else {
            throw PlatformError(code: .unknown, message: "The mail bridge returned an unexpected payload")
        }
        return MessageHeaderDTO(
            uid: uid, messageId: parsed.messageId, from: parsed.from, subject: parsed.subject, dateMs: parsed.dateMs,
            flags: [], sizeBytes: Int64(raw.count), hasAttachments: parsed.hasAttachments, inReplyTo: parsed.inReplyTo,
            to: parsed.to, cc: parsed.cc, isBulk: parsed.isBulk, asksReceipt: parsed.asksReceipt, report: parsed.report, replyTo: parsed.replyTo
        )
    }

    // MARK: Folders

    public func listFolders() async throws -> [FolderDTO] {
        try db.query(sql: "SELECT DISTINCT folder FROM archive_messages WHERE account_id = ? ORDER BY folder;", bindings: [accountID])
            .compactMap { ($0["folder"] as? String).map { FolderDTO(name: $0) } }
    }

    public func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) {
        (Self.uidValidity, UInt32(clamping: (try topUID(folder: name)) + 1))
    }

    public func folderState(name: String) async throws -> FolderStateDTO {
        let count = try db.query(sql: "SELECT COUNT(*) AS n FROM archive_messages WHERE account_id = ? AND folder = ?;",
                                 bindings: [accountID, name]).first?["n"] as? Int64 ?? 0
        return FolderStateDTO(uidvalidity: Self.uidValidity, uidnext: UInt32(clamping: (try topUID(folder: name)) + 1), messages: UInt32(clamping: count))
    }

    private func topUID(folder: String) throws -> Int64 {
        try db.query(sql: "SELECT COALESCE(MAX(uid), 0) AS top FROM archive_messages WHERE account_id = ? AND folder = ?;",
                     bindings: [accountID, folder]).first?["top"] as? Int64 ?? 0
    }

    // Nothing to list from a server: the archive's rows are written when it is imported.
    public func fetchBatch(folder: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] { [] }
    public func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] { [] }
    public func headers(folder: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] { [] }

    // MARK: Messages

    private func raw(folder: String, uid: UInt32, uidvalidity: UInt32? = nil) throws -> Data {
        if let uidvalidity, uidvalidity != Self.uidValidity {
            throw PlatformError(code: .revisionConflict, message: "archive: the folder changed")
        }
        guard let sha = try db.query(sql: "SELECT sha256 FROM archive_messages WHERE account_id = ? AND folder = ? AND uid = ?;",
                                     bindings: [accountID, folder, Int64(uid)]).first?["sha256"] as? String,
              let data = try? Data(contentsOf: Self.file(sha256: sha, in: directory)) else {
            throw PlatformError(code: .resourceNotFound, message: String(localized: "本地归档里找不到这封邮件的原件。"))
        }
        return data
    }

    public func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO {
        try await POP3MailSession.parseDetail(try raw(folder: folder, uid: uid), uid: uid)
    }

    public func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO {
        try await POP3MailSession.parseDetail(try raw(folder: folder, uid: uid, uidvalidity: uidvalidity), uid: uid)
    }

    public func saveAttachment(folder: String, uid: UInt32, uidvalidity: UInt32, index: Int, to destination: URL) async throws -> AttachmentInfoDTO {
        guard index >= 0, destination.isFileURL else { throw PlatformError(code: .invalidRequest, message: "Invalid attachment request") }
        let box = POP3RawBox(data: try raw(folder: folder, uid: uid, uidvalidity: uidvalidity))
        let path = destination.standardizedFileURL.path
        let json: String = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeSaveAttachmentFromMIME(box.data, Int64(index), path, &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        do {
            return try JSONDecoder().decode(AttachmentInfoDTO.self, from: Data(json.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "The mail bridge returned an unexpected payload")
        }
    }

    public func saveRawMessage(folder: String, uid: UInt32, uidvalidity: UInt32, to destination: URL) async throws -> Int64 {
        guard destination.isFileURL else { throw PlatformError(code: .invalidRequest, message: "Invalid message request") }
        let data = try raw(folder: folder, uid: uid, uidvalidity: uidvalidity)
        try MailRawFile.write(data, to: destination)
        return Int64(data.count)
    }

    // MARK: Changes

    // Read and star marks are the cache's own: no server to tell.
    public func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {}
    public func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {}
    public func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws {}

    public func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await deleteMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid])
    }

    /// Deletes the originals for good: the person confirmed it, and nothing else keeps them.
    public func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        guard uidvalidity == Self.uidValidity else { throw PlatformError(code: .revisionConflict, message: "archive: the folder changed") }
        for uid in uids {
            let rows = try db.query(sql: "SELECT sha256 FROM archive_messages WHERE account_id = ? AND folder = ? AND uid = ?;",
                                    bindings: [accountID, folder, Int64(uid)])
            try db.executeStatement(sql: "DELETE FROM archive_messages WHERE account_id = ? AND folder = ? AND uid = ?;",
                                    bindings: [accountID, folder, Int64(uid)])
            if let sha = rows.first?["sha256"] as? String {
                try? FileManager.default.removeItem(at: Self.file(sha256: sha, in: directory))
            }
        }
    }

    public func startIdle(folder: String) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: "archive: nothing to watch")
    }
    public func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool { false }
    public func stopIdle() async throws {}
    public func disconnect() async throws {}
}
