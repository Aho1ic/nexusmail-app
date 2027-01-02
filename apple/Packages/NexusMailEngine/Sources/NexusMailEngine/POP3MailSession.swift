import Foundation
import MailCore
import NexusCore
import NexusPersistence

/// A mailbox read over POP3, presented as the app's IMAP-shaped session: folders by name, messages by UID.
///
/// A POP3 server keeps one maildrop and nothing else: no folders, no flags. So what the device keeps is the mailbox
/// itself, not a cache of the server's: a message stays here after it leaves the server (it may have expired, or been
/// taken by another client), and only the user's own delete removes it. The session serves every folder from its own
/// tables, and talks to the server only to bring new mail in, to read a body it does not have yet, and to delete.
///
/// - `pop3_messages` gives each UIDL a UID for good. New mail gets UIDs above the highest given (oldest first), older
///   mail coming into view a page further back below the lowest, as `GraphMailSession` does, so "newest first", "the
///   page before UID n" and "a UID above the last one seen is new mail" mean what they mean over IMAP. A row is never
///   removed while the account exists, so no UID names a second message and no message is downloaded twice.
/// - Folders: the server's maildrop is INBOX. Archive, Junk, Trash and Sent exist on this device only; moving between
///   them keeps the UID. All folders share the account's one UIDVALIDITY.
/// - Read, starred and answered live in the rows; changing them touches no server.
/// - Delete moves a message to Trash and, unless the account keeps mail on the server, queues a DELE
///   (`pop3_pending_deletes`) that the next check sends and a successful QUIT commits. A small message whose body is
///   not here yet is downloaded first, so Trash can still open it. Trash keeps a message 30 days; Junk's are deleted
///   (on the server too) after 30 days.
/// - New mail found after the first check is downloaded whole at once, into `rawDirectory`: the server may drop it.
///
/// Every check logs in afresh and logs out at once: the server locks the maildrop for the session, and another device
/// or the official watcher would otherwise find it locked.
///
/// See .agents/notes/implemented/feature/2026-12-18-pop3-receiving-on-apple.md.
public actor POP3MailSession: MailEngineSession {
    public static let receiving = "pop3"
    /// The UID the first message gets: room for a billion older below and three billion newer above.
    static let firstUID: Int64 = 1_000_000_000
    /// How many of the newest messages the first check brings in (headers only).
    static let firstCheckCount = 50
    /// How much new mail one check downloads whole; the rest of what came gets its header, and its body when opened.
    /// It is also how much a check takes when it knows nothing on the server any more.
    static let catchUpLimit = 500
    /// How long Trash and Junk keep a message on this device.
    static let keepSeconds: TimeInterval = 30 * 24 * 3600
    /// A message whose body is not here yet is downloaded before its DELE when it is no larger than this.
    static let keepBeforeDeleteBytes: Int64 = 5 << 20
    /// The largest message downloaded, as the bridge allows. A larger one is never asked for: the server would send
    /// it whole and the bridge would end the login, losing the check's deletions.
    static let largestDownload: Int64 = 48 << 20
    /// A session's checks closer together than this reuse the last one: one sync asks for the folder state, then the
    /// headers. One that failed is reused too. The foreground monitor asks for the state when it could not learn whether
    /// anything changed, and a server that just refused a login would be sent the next one at once.
    static let checkReuseSeconds: TimeInterval = 10

    /// The folders, by the names the app finds them under, with the role attribute IMAP would give them.
    public static let folders: [(name: String, role: String)] = [
        ("INBOX", ""), ("Archive", "\\Archive"), ("Junk", "\\Junk"), ("Trash", "\\Trash"), ("Sent", "\\Sent"),
    ]
    static let inbox = "INBOX"
    static let trash = "Trash"
    static let junk = "Junk"

    public nonisolated let pollSeconds: Int?
    public nonisolated let loginSummary = "pop3"

    private let db: SQLiteDatabase
    private let accountID: String
    private let connector: any POP3Connector
    private let rawDirectory: URL
    private let keepOnServer: Bool
    private let expires: Bool
    private let now: @Sendable () -> Date
    /// When this session last checked the server. Each session checks afresh: a new sync is a new session.
    private var lastCheck: Date?
    private var lastFailure: (at: Date, error: any Error)?
    private var closed = false

    /// - Parameters:
    ///   - rawDirectory: where this account's messages are kept, one file per UID. It is not excluded from the
    ///     device backup: the copy here may be the only one.
    ///   - keepOnServer: the account's "keep mail on the server when deleting" setting.
    ///   - expires: whether what has been in Trash or Junk for 30 days may go now. Not before the account's other devices were
    ///     heard: one of them may have put it back since.
    ///   - loginDelay: the server's LOGIN-DELAY, in seconds, from its last capabilities.
    public init(
        db: SQLiteDatabase, accountID: String, connector: any POP3Connector, rawDirectory: URL,
        keepOnServer: Bool = false, expires: Bool = true, loginDelay: Int = 0, now: @escaping @Sendable () -> Date = Date.init
    ) {
        self.db = db
        self.accountID = accountID
        self.connector = connector
        self.rawDirectory = rawDirectory
        self.keepOnServer = keepOnServer
        self.expires = expires
        self.pollSeconds = max(120, loginDelay)
        self.now = now
    }

    /// The account's one UIDVALIDITY: FNV-1a of its id, never 0.
    public nonisolated static func uidValidity(accountID: String) -> UInt32 {
        var hash: UInt32 = 2_166_136_261
        for byte in accountID.utf8 {
            hash ^= UInt32(byte)
            hash = hash &* 16_777_619
        }
        return hash == 0 ? 1 : hash
    }

    private var uidvalidity: UInt32 { Self.uidValidity(accountID: accountID) }

    // MARK: Folders

    public func listFolders() async throws -> [FolderDTO] {
        try ensureOpen()
        return Self.folders.map { FolderDTO(name: $0.name, delimiter: "/", attributes: $0.role.isEmpty ? [] : [$0.role]) }
    }

    private func folderName(_ name: String) throws -> String {
        if name.caseInsensitiveCompare(Self.inbox) == .orderedSame { return Self.inbox }
        guard let found = Self.folders.first(where: { $0.name == name }) else {
            throw PlatformError(code: .resourceNotFound, message: "pop3: no such folder")
        }
        return found.name
    }

    private func checked(_ name: String, _ uidvalidity: UInt32) throws -> String {
        let folder = try folderName(name)
        guard uidvalidity == self.uidvalidity else {
            throw PlatformError(code: .revisionConflict, message: "pop3: the folder changed")
        }
        return folder
    }

    public func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) {
        let state = try await folderState(name: name)
        return (state.uidvalidity, state.uidnext)
    }

    /// The inbox is checked on the server first (new mail gets its UIDs then); every folder's count is this device's.
    public func folderState(name: String) async throws -> FolderStateDTO {
        try ensureOpen()
        let folder = try folderName(name)
        if folder == Self.inbox { try await check() }
        let count = try db.query(sql: """
            SELECT COUNT(*) AS n FROM pop3_messages WHERE account_id = ? AND folder = ? AND purged = 0 AND header_json != '';
            """, bindings: [accountID, folder]).first?["n"] as? Int64 ?? 0
        let top = try state().top
        return FolderStateDTO(uidvalidity: uidvalidity, uidnext: UInt32(clamping: top + 1), messages: UInt32(clamping: count))
    }

    public func ownNumbers(folder name: String) async throws -> [UInt32]? {
        try ensureOpen()
        return try db.query(
            sql: "SELECT uid FROM pop3_messages WHERE account_id = ? AND folder = ? AND purged = 0 AND header_json != '';", bindings: [accountID, try folderName(name)]
        ).compactMap { UInt32(exactly: $0["uid"] as? Int64 ?? -1) }
    }

    // MARK: Headers

    public func latestHeaders(folder name: String, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard limit > 0 else { return [] }
        let folder = try folderName(name)
        if folder == Self.inbox { try await check() }
        return try rows(where: "folder = ?", [folder], limit: limit)
    }

    /// The page before `uid`: this device's messages first, then, in the inbox, older mail still on the server that
    /// was never brought in (it gets UIDs below the lowest).
    public func headers(folder name: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard limit > 0 else { return [] }
        let folder = try checked(name, uidvalidity)
        var page = try rows(where: "folder = ? AND uid < ?", [folder, Int64(uid)], limit: limit)
        guard folder == Self.inbox, page.count < limit else { return page }
        page += try await bringInOlder(limit: limit - page.count).filter { $0.uid < uid }
        return page
    }

    public func fetchBatch(folder name: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        let folder = try folderName(name)
        guard !uids.isEmpty else { return [] }
        var found: [MessageHeaderDTO] = []
        for chunk in stride(from: 0, to: uids.count, by: 500).map({ Array(uids[$0..<min($0 + 500, uids.count)]) }) {
            let marks = Array(repeating: "?", count: chunk.count).joined(separator: ",")
            found += try rows(where: "folder = ? AND uid IN (\(marks))", [folder as Any] + chunk.map { Int64($0) as Any }, limit: chunk.count)
        }
        return found
    }

    /// POP3 has no server search; the app searches what this device holds.
    public func search(folder: String, uidvalidity: UInt32, for search: MailServerSearch, limit: Int) async throws -> [MessageHeaderDTO] {
        throw PlatformError(code: .capabilityNotAllowed, message: "pop3: no server search")
    }

    public func find(folder name: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard !messageID.isEmpty else { return [] }
        return try rows(where: "folder = ? AND message_id = ?", [try checked(name, uidvalidity), messageID], limit: 10)
    }

    public func flaggedHeaders(folder name: String, uidvalidity: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        let folder = try checked(name, uidvalidity)
        return try rows(where: "folder = ? AND is_starred = 1", [folder], limit: max(0, limit))
    }

    private func rows(where clause: String, _ bindings: [Any], limit: Int) throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        return try db.query(sql: """
            SELECT uid, header_json, is_read, is_starred, is_answered, size, first_seen_ms FROM pop3_messages
            WHERE account_id = ? AND purged = 0 AND header_json != '' AND \(clause) ORDER BY uid DESC LIMIT ?;
            """, bindings: [accountID as Any] + bindings + [limit as Any]).compactMap(Self.header)
    }

    private static func header(_ row: [String: Any]) -> MessageHeaderDTO? {
        guard let uid = row["uid"] as? Int64, let json = row["header_json"] as? String,
              let stored = try? JSONDecoder().decode(MessageHeaderDTO.self, from: Data(json.utf8)) else { return nil }
        let flags = ((row["is_read"] as? Int64 ?? 0) != 0 ? ["\\Seen"] : [])
            + ((row["is_starred"] as? Int64 ?? 0) != 0 ? ["\\Flagged"] : [])
            + ((row["is_answered"] as? Int64 ?? 0) != 0 ? ["\\Answered"] : [])
        // Neither a usable Date nor a Received line: the time this device first saw it.
        let dateMs = stored.dateMs > 0 ? stored.dateMs : row["first_seen_ms"] as? Int64 ?? 0
        return MessageHeaderDTO(
            uid: UInt32(clamping: uid), messageId: stored.messageId, from: stored.from, subject: stored.subject,
            dateMs: dateMs, arrivedMs: stored.arrivedMs, flags: flags, sizeBytes: row["size"] as? Int64 ?? stored.sizeBytes,
            hasAttachments: stored.hasAttachments, inReplyTo: stored.inReplyTo, to: stored.to, cc: stored.cc,
            isBulk: stored.isBulk, category: stored.category, isAutoReply: stored.isAutoReply, asksReceipt: stored.asksReceipt, report: stored.report,
            replyTo: stored.replyTo
        )
    }

    // MARK: Bodies

    public func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO {
        try ensureOpen()
        return try await body(folder: try folderName(folder), uid: uid)
    }

    public func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO {
        try ensureOpen()
        return try await body(folder: try checked(folder, uidvalidity), uid: uid)
    }

    private func body(folder: String, uid: UInt32) async throws -> MessageDetailDTO {
        try await Self.parseDetail(try await raw(folder: folder, uid: uid), uid: uid)
    }

    /// A downloaded message, parsed as the reader shows it. The notification extension parses the one it read too.
    public nonisolated static func parseDetail(_ raw: Data, uid: UInt32) async throws -> MessageDetailDTO {
        let box = POP3RawBox(data: raw)
        let json: String = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeParseReaderMIMEJSON(box.data, Int64(uid), &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        return try MailCoreSession.parsedDetail(json)
    }

    /// The downloaded original, as it is on this device; downloaded first when it is still only on the server.
    public func saveRawMessage(folder: String, uid: UInt32, uidvalidity: UInt32, to destination: URL) async throws -> Int64 {
        try ensureOpen()
        guard destination.isFileURL else { throw PlatformError(code: .invalidRequest, message: "Invalid message request") }
        let raw = try await raw(folder: try checked(folder, uidvalidity), uid: uid)
        try MailRawFile.write(raw, to: destination)
        return Int64(raw.count)
    }

    public func saveAttachment(folder: String, uid: UInt32, uidvalidity: UInt32, index: Int, to destination: URL) async throws -> AttachmentInfoDTO {
        try ensureOpen()
        guard index >= 0, destination.isFileURL else { throw PlatformError(code: .invalidRequest, message: "Invalid attachment request") }
        let raw = try await raw(folder: try checked(folder, uidvalidity), uid: uid)
        let box = POP3RawBox(data: raw)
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

    /// The message's MIME document from this device, downloaded first (and kept) when it is not here yet.
    private func raw(folder: String, uid: UInt32) async throws -> Data {
        guard let row = try db.query(sql: """
            SELECT uidl, raw_stored, server_gone_ms FROM pop3_messages
            WHERE account_id = ? AND folder = ? AND uid = ? AND purged = 0;
            """, bindings: [accountID, folder, Int64(uid)]).first, let uidl = row["uidl"] as? String else {
            throw PlatformError(code: .invalidRequest, message: "pop3: no such message in the folder")
        }
        let file = rawURL(uid: Int64(uid))
        if (row["raw_stored"] as? Int64 ?? 0) != 0, let data = try? Data(contentsOf: file) { return data }
        guard (row["server_gone_ms"] as? Int64 ?? 0) == 0 else {
            throw PlatformError(code: .resourceNotFound, message: String(localized: "这封邮件已不在服务器上。"))
        }
        let present: Bool = try await visit { connection in
            guard let listing = try await connection.list().first(where: { $0.uidl == uidl }) else { return false }
            guard listing.size <= Self.largestDownload else {
                throw PlatformError(code: .messageTooLarge, message: String(localized: "这封邮件太大，无法下载。"))
            }
            try await store(listing, uid: Int64(uid), from: connection)
            return true
        }
        guard present else {
            try db.executeStatement(sql: "UPDATE pop3_messages SET server_gone_ms = ? WHERE account_id = ? AND uidl = ?;",
                                    bindings: [millis(), accountID, uidl])
            throw PlatformError(code: .resourceNotFound, message: String(localized: "这封邮件已不在服务器上。"))
        }
        guard let data = try? Data(contentsOf: file) else {
            throw PlatformError(code: .unknown, message: "pop3: the downloaded message could not be read")
        }
        return data
    }

    private func rawURL(uid: Int64) -> URL {
        rawDirectory.appendingPathComponent("\(uid).eml", isDirectory: false)
    }

    /// Downloads one message into its file and records that it is here.
    private func store(_ listing: POP3Listing, uid: Int64, from connection: any POP3Connection) async throws {
        try FileManager.default.createDirectory(at: rawDirectory, withIntermediateDirectories: true)
        _ = try await connection.retrieve(n: listing.n, uidl: listing.uidl, to: rawURL(uid: uid))
        try db.executeStatement(sql: "UPDATE pop3_messages SET raw_stored = 1 WHERE account_id = ? AND uidl = ?;",
                                bindings: [accountID, listing.uidl])
    }

    // MARK: Changes on this device

    public func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try update("is_read = 1, read_ms = ?", folder, uidvalidity, uids)
    }

    public func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try update("is_read = 0, read_ms = ?", folder, uidvalidity, uids)
    }

    public func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws {
        try update(flagged ? "is_starred = 1, starred_ms = ?" : "is_starred = 0, starred_ms = ?", folder, uidvalidity, uids)
    }

    public func archiveMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await moveMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid], to: "Archive")
    }

    public func archiveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try await moveMessages(folder: folder, uidvalidity: uidvalidity, uids: uids, to: "Archive")
    }

    /// Junk is this device's: the server is not told (POP3 has no way to).
    public func moveToJunk(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await moveMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid], to: Self.junk)
    }

    /// Moves between this device's folders; the UID stays. Moving out of Trash puts a message back, here only: one
    /// deleted on the server stays deleted there.
    public func moveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32], to destination: String) async throws {
        try ensureOpen()
        let source = try checked(folder, uidvalidity)
        let target = try folderName(destination)
        guard source != target else { throw PlatformError(code: .invalidRequest, message: "pop3: the message is already there") }
        try db.transaction {
            try requireAll(uids, in: source)
            for uid in uids {
                try db.executeStatement(sql: """
                    UPDATE pop3_messages SET folder = ?, moved_ms = ?, folder_ms = ? WHERE account_id = ? AND folder = ? AND uid = ? AND purged = 0;
                    """, bindings: [target, millis(), millis(), accountID, source, Int64(uid)])
                if source == Self.trash {
                    // Put back before its DELE went out: the server keeps it.
                    try db.executeStatement(sql: """
                        DELETE FROM pop3_pending_deletes WHERE account_id = ?
                        AND uidl = (SELECT uidl FROM pop3_messages WHERE account_id = ? AND uid = ?);
                        """, bindings: [accountID, accountID, Int64(uid)])
                }
            }
        }
    }

    public func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await deleteMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid])
    }

    /// Outside Trash: moves the messages to Trash and deletes them on the server (unless the account keeps mail
    /// there), in a check right away; one that cannot reach the server leaves the DELE for the next check. In Trash:
    /// removes them from this device for good.
    public func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try ensureOpen()
        let source = try checked(folder, uidvalidity)
        if source == Self.trash {
            try db.transaction {
                try requireAll(uids, in: source)
                for uid in uids { try purge(uid: Int64(uid)) }
            }
            return
        }
        try db.transaction {
            try requireAll(uids, in: source)
            for uid in uids {
                try db.executeStatement(sql: """
                    UPDATE pop3_messages SET folder = ?, moved_ms = ?, folder_ms = ? WHERE account_id = ? AND folder = ? AND uid = ? AND purged = 0;
                    """, bindings: [Self.trash, millis(), millis(), accountID, source, Int64(uid)])
                if !keepOnServer { try queueDelete(uid: Int64(uid)) }
            }
        }
        if !keepOnServer { _ = try? await check(force: true) }
    }

    private func update(_ assignment: String, _ folder: String, _ uidvalidity: UInt32, _ uids: [UInt32]) throws {
        try ensureOpen()
        let source = try checked(folder, uidvalidity)
        try db.transaction {
            try requireAll(uids, in: source)
            for uid in uids {
                // The assignment ends in the change's time ("…, read_ms = ?"), which the other devices merge by.
                try db.executeStatement(sql: "UPDATE pop3_messages SET \(assignment) WHERE account_id = ? AND folder = ? AND uid = ?;",
                                        bindings: [millis(), accountID, source, Int64(uid)])
            }
        }
    }

    /// Every UID must be in the folder, as over IMAP: a missing one fails the whole change.
    private func requireAll(_ uids: [UInt32], in folder: String) throws {
        for uid in uids {
            let found = try db.query(sql: """
                SELECT 1 FROM pop3_messages WHERE account_id = ? AND folder = ? AND uid = ? AND purged = 0;
                """, bindings: [accountID, folder, Int64(uid)])
            guard !found.isEmpty else { throw PlatformError(code: .invalidRequest, message: "pop3: no such message in the folder") }
        }
    }

    /// Queues the DELE of a message still on the server, or, for one this device sent, of its hidden copy that came back to the
    /// inbox ("Bcc yourself").
    private func queueDelete(uid: Int64) throws {
        try Self.queueDelete(db: db, accountID: accountID, uid: uid, ms: millis())
    }

    static func queueDelete(db: SQLiteDatabase, accountID: String, uid: Int64, ms: Int64) throws {
        try db.executeStatement(sql: """
            INSERT OR IGNORE INTO pop3_pending_deletes (account_id, uidl, requested_ms)
            SELECT account_id, uidl, ? FROM pop3_messages WHERE account_id = ? AND server_gone_ms = 0 AND (uid = ?
                OR (purged = 1 AND message_id != '' AND message_id = (
                    SELECT message_id FROM pop3_messages WHERE account_id = ? AND uid = ? AND uidl = 'sent ' || message_id)));
            """, bindings: [ms, accountID, uid, accountID, uid])
    }

    /// The UIDL a copy this device filed in Sent goes by: no server gives one with a space. One that was not also sent to the
    /// account's own address (`comesBack`) says so: whatever comes in under its Message-ID is mail of its own.
    static func sentUIDL(messageID: String, comesBack: Bool = true) -> String { (comesBack ? "sent " : sentOnly) + messageID }

    /// What the UIDLs of those begin with.
    static let sentOnly = "sent only "

    /// Hides the copy of a message this device sent that came back to the inbox ("Bcc yourself"): Sent already has
    /// it. Its row stays, so it is neither listed nor downloaded again, and deleting the one in Sent deletes it on the
    /// server too. That is one copy, the first to come: a mailing list sends the message out again under its Message-ID, with
    /// what it adds, and that one stays.
    static func hideSentTwin(db: SQLiteDatabase, accountID: String, messageID: String) throws {
        guard !messageID.isEmpty else { return }
        try db.executeStatement(sql: """
            UPDATE pop3_messages SET purged = 1, header_json = '' WHERE account_id = ?1 AND purged = 0 AND uid = (
                    SELECT MIN(uid) FROM pop3_messages WHERE account_id = ?1 AND message_id = ?2 AND folder = 'INBOX' AND purged = 0
                        AND uidl NOT LIKE 'sent %')
                AND EXISTS (SELECT 1 FROM pop3_messages WHERE account_id = ?1 AND uidl = ?3)
                AND NOT EXISTS (SELECT 1 FROM pop3_messages WHERE account_id = ?1 AND message_id = ?2 AND purged = 1 AND uidl NOT LIKE 'sent %');
            """, bindings: [accountID, messageID, sentUIDL(messageID: messageID)])
    }

    /// Files the copy of a message this device just sent in Sent: `copy` (the document the server accepted) moves
    /// into `rawDirectory` under a new UID above the inbox's. A copy of it already back in the inbox is hidden, when one was sent
    /// there (`comesBack`). Nothing is filed twice: a second copy of the same message replaces nothing and is removed.
    public nonisolated static func fileSent(
        db: SQLiteDatabase, accountID: String, copy: URL, rawDirectory: URL, comesBack: Bool, now: Date = Date()
    ) throws {
        defer { try? FileManager.default.removeItem(at: copy) }
        let data = try Data(contentsOf: copy)
        var error: NSError?
        let json = MobilebridgeHeaderFromMIMEJSON(data, &error)
        if let error { throw GoMailEngine.map(error) }
        guard let parsed = try? JSONDecoder().decode(BridgeMessage.self, from: Data(json.utf8)).dto else {
            throw PlatformError(code: .unknown, message: "The mail bridge returned an unexpected payload")
        }
        let messageID = parsed.messageId ?? "<\(UUID().uuidString.lowercased())@nexusmail.invalid>"
        let uidl = sentUIDL(messageID: messageID, comesBack: comesBack)
        let ms = Int64(now.timeIntervalSince1970 * 1000)
        try FileManager.default.createDirectory(at: rawDirectory, withIntermediateDirectories: true)
        try db.transaction {
            guard try db.query(sql: "SELECT 1 FROM pop3_messages WHERE account_id = ? AND uidl IN (?, ?);", bindings: [
                accountID, sentUIDL(messageID: messageID), sentUIDL(messageID: messageID, comesBack: false),
            ]).isEmpty else { return }
            let row = try db.query(sql: "SELECT top_uid, bottom_uid, first_sync_done FROM pop3_state WHERE account_id = ?;", bindings: [accountID]).first
            let top = (row?["top_uid"] as? Int64 ?? firstUID - 1) + 1
            guard top < Int64(UInt32.max) else { throw PlatformError(code: .unknown, message: "pop3: the account ran out of UIDs") }
            let header = MessageHeaderDTO(
                uid: UInt32(top), messageId: messageID, from: parsed.from, subject: parsed.subject,
                dateMs: parsed.dateMs > 0 ? parsed.dateMs : ms, sizeBytes: Int64(data.count), hasAttachments: parsed.hasAttachments,
                inReplyTo: parsed.inReplyTo, to: parsed.to, cc: parsed.cc, asksReceipt: parsed.asksReceipt, report: parsed.report
            )
            try db.executeStatement(sql: """
                INSERT INTO pop3_state (account_id, top_uid, bottom_uid, first_sync_done) VALUES (?, ?, ?, ?)
                ON CONFLICT(account_id) DO UPDATE SET top_uid = excluded.top_uid;
                """, bindings: [accountID, top, row?["bottom_uid"] as? Int64 ?? firstUID, row?["first_sync_done"] as? Int64 ?? 0])
            try db.executeStatement(sql: """
                INSERT INTO pop3_messages (account_id, uidl, uid, folder, size, first_seen_ms, moved_ms, header_json, message_id,
                    is_read, raw_stored, server_gone_ms)
                VALUES (?, ?, ?, 'Sent', ?, ?, ?, ?, ?, 1, 1, ?);
                """, bindings: [accountID, uidl, top, Int64(data.count), ms, ms,
                                String(decoding: try JSONEncoder().encode(header), as: UTF8.self), messageID, ms])
            let file = rawDirectory.appendingPathComponent("\(top).eml", isDirectory: false)
            try? FileManager.default.removeItem(at: file)
            try FileManager.default.moveItem(at: copy, to: file)
            try hideSentTwin(db: db, accountID: accountID, messageID: messageID)
        }
    }

    /// Removes a message from this device for good. The row stays, so the UID and the download never repeat.
    private func purge(uid: Int64) throws {
        try Self.purge(db: db, accountID: accountID, uid: uid, rawDirectory: rawDirectory, ms: millis())
    }

    static func purge(db: SQLiteDatabase, accountID: String, uid: Int64, rawDirectory: URL, ms: Int64) throws {
        try? FileManager.default.removeItem(at: rawDirectory.appendingPathComponent("\(uid).eml", isDirectory: false))
        try db.executeStatement(sql: """
            UPDATE pop3_messages SET purged = 1, purged_ms = ?, raw_stored = 0, header_json = '' WHERE account_id = ? AND uid = ?;
            """, bindings: [ms, accountID, uid])
    }

    // MARK: Checking the server

    /// On the inbox: whether anything changed since the last check (new mail, a deletion committed). nil when the
    /// server could not be reached.
    public func changedSinceLastCheck(folder: String) async -> Bool? {
        guard !closed, (try? folderName(folder)) == Self.inbox else { return nil }
        return try? await check(force: true)
    }

    /// One visit to the server: send the DELEs waiting, bring in new mail (headers, and whole messages after the
    /// first check), note what left the server, then QUIT. Returns whether anything changed.
    @discardableResult
    func check(force: Bool = false) async throws -> Bool {
        try ensureOpen()
        if !force {
            if let lastCheck, now().timeIntervalSince(lastCheck) < Self.checkReuseSeconds { return false }
            if let lastFailure, now().timeIntervalSince(lastFailure.at) < Self.checkReuseSeconds { throw lastFailure.error }
        }
        if expires { try expireLocally() }
        try dateUndated()
        let outcome: (changed: Bool, settled: [String])
        do {
            outcome = try await visit { connection in try await self.checkOnce(connection) }
        } catch {
            lastCheck = nil
            // A caller that gave up says nothing about the server.
            lastFailure = Task.isCancelled || error is CancellationError ? nil : (now(), error)
            throw error
        }
        try settle(outcome.settled)
        lastCheck = now()
        return outcome.changed
    }

    /// The work of one check over an open connection; the caller logs out. What it returns as settled is settled
    /// only once the QUIT succeeded.
    private func checkOnce(_ connection: any POP3Connection) async throws -> (changed: Bool, settled: [String]) {
        var settled: [String] = []
        do {
            guard connection.capabilities.readable else {
                throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "这个服务器不支持增量收信。"))
            }
            let listing = try await connection.list()
            let byUIDL = Dictionary(listing.map { ($0.uidl, $0) }, uniquingKeysWith: { first, _ in first })

            var deletions: [(n: Int, uidl: String)] = []
            // One the server refuses to delete stays queued, and is asked for again.
            for uidl in try pendingDeletes() {
                guard let message = byUIDL[uidl] else { settled.append(uidl); continue }
                if let row = try messageRow(uidl: uidl), !row.rawStored, !row.purged, message.size <= Self.keepBeforeDeleteBytes {
                    // Trash can still open it after the server's copy is gone.
                    try? await store(message, uid: row.uid, from: connection)
                }
                deletions.append((message.n, uidl))
            }
            let deleted = try await connection.delete(deletions)

            let fresh = try assign(listing.filter { !deleted.marked.contains($0.uidl) })
            try await fillHeaders(listing: listing, connection: connection)
            if fresh.download {
                for (message, uid) in fresh.assigned.suffix(Self.catchUpLimit) where message.size <= Self.largestDownload {
                    guard try messageRow(uidl: message.uidl)?.purged == false else { continue } // a hidden copy of one sent here
                    do {
                        try await store(message, uid: uid, from: connection)
                    } catch let error as PlatformError where error.code == .revisionConflict || Self.isRefused(error) {
                        continue // opened later, from the server, while it is there
                    }
                }
            }
            try noteServerState(present: Set(byUIDL.keys).subtracting(deleted.marked))
            settled += deleted.marked + deleted.missing
            return (!fresh.assigned.isEmpty || !deleted.marked.isEmpty, settled)
        }
    }

    /// One login to the maildrop: `body` runs over the connection, then QUIT commits what it marked. A failure closes
    /// the connection without QUIT, so nothing it marked is deleted. Logins to one account wait for each other.
    private func visit<T: Sendable>(_ body: (any POP3Connection) async throws -> T) async throws -> T {
        let gate = POP3Gate.shared
        await gate.acquire(accountID)
        do {
            let connection = try await connector.connect()
            do {
                let value = try await body(connection)
                try await connection.quit()
                lastFailure = nil
                await gate.release(accountID)
                return value
            } catch {
                await connection.close()
                throw error
            }
        } catch {
            await gate.release(accountID)
            throw error
        }
    }

    private struct Row { let uid: Int64; let rawStored: Bool; let purged: Bool }

    private func messageRow(uidl: String) throws -> Row? {
        guard let row = try db.query(sql: "SELECT uid, raw_stored, purged FROM pop3_messages WHERE account_id = ? AND uidl = ?;",
                                     bindings: [accountID, uidl]).first, let uid = row["uid"] as? Int64 else { return nil }
        return Row(uid: uid, rawStored: (row["raw_stored"] as? Int64 ?? 0) != 0, purged: (row["purged"] as? Int64 ?? 0) != 0)
    }

    private func pendingDeletes() throws -> [String] {
        try db.query(sql: "SELECT uidl FROM pop3_pending_deletes WHERE account_id = ? ORDER BY requested_ms;",
                     bindings: [accountID]).compactMap { $0["uidl"] as? String }
    }

    private func settle(_ uidls: [String]) throws {
        guard !uidls.isEmpty else { return }
        try db.transaction {
            for uidl in uidls {
                try db.executeStatement(sql: "DELETE FROM pop3_pending_deletes WHERE account_id = ? AND uidl = ?;", bindings: [accountID, uidl])
                try db.executeStatement(sql: """
                    UPDATE pop3_messages SET server_gone_ms = ? WHERE account_id = ? AND uidl = ? AND server_gone_ms = 0;
                    """, bindings: [millis(), accountID, uidl])
            }
        }
    }

    struct Counters { var top: Int64; var bottom: Int64; var firstCheckDone: Bool }

    private func state() throws -> Counters {
        guard let row = try db.query(sql: "SELECT top_uid, bottom_uid, first_sync_done FROM pop3_state WHERE account_id = ?;",
                                     bindings: [accountID]).first,
              let top = row["top_uid"] as? Int64, let bottom = row["bottom_uid"] as? Int64 else {
            return Counters(top: Self.firstUID - 1, bottom: Self.firstUID, firstCheckDone: false)
        }
        return Counters(top: top, bottom: bottom, firstCheckDone: (row["first_sync_done"] as? Int64 ?? 0) != 0)
    }

    private func saveState(_ counters: Counters) throws {
        try db.executeStatement(sql: """
            INSERT INTO pop3_state (account_id, top_uid, bottom_uid, first_sync_done) VALUES (?, ?, ?, ?)
            ON CONFLICT(account_id) DO UPDATE SET top_uid = excluded.top_uid, bottom_uid = excluded.bottom_uid,
                first_sync_done = excluded.first_sync_done;
            """, bindings: [accountID, counters.top, counters.bottom, counters.firstCheckDone ? 1 : 0])
    }

    private func knownUIDLs() throws -> Set<String> {
        Set(try db.query(sql: "SELECT uidl FROM pop3_messages WHERE account_id = ?;", bindings: [accountID]).compactMap { $0["uidl"] as? String })
    }

    /// Gives new mail its UIDs: the maildrop is in arrival order (message numbers), so what comes after the last
    /// message known here is new. The first check takes the newest `firstCheckCount` and downloads no bodies; later
    /// checks take all that came since.
    func assign(_ listing: [POP3Listing]) throws -> (assigned: [(POP3Listing, Int64)], download: Bool) {
        try db.transaction {
            var counters = try state()
            let known = try knownUIDLs()
            let candidates: ArraySlice<POP3Listing>
            if !counters.firstCheckDone {
                candidates = listing.suffix(Self.firstCheckCount)
            } else if let last = listing.lastIndex(where: { known.contains($0.uidl) }) {
                candidates = listing[(last + 1)...]
            } else {
                // Nothing known is on the server any more (all taken elsewhere, or a first check of an empty box).
                candidates = listing.suffix(Self.catchUpLimit)
            }
            var seen = Set<String>()
            let unknown = candidates.filter { !known.contains($0.uidl) && seen.insert($0.uidl).inserted }
            let download = counters.firstCheckDone
            var assigned: [(POP3Listing, Int64)] = []
            for message in unknown {
                counters.top += 1
                guard counters.top < Int64(UInt32.max) else { throw PlatformError(code: .unknown, message: "pop3: the account ran out of UIDs") }
                try insert(message, uid: counters.top)
                assigned.append((message, counters.top))
            }
            counters.firstCheckDone = true
            try saveState(counters)
            return (assigned, download)
        }
    }

    private func insert(_ message: POP3Listing, uid: Int64) throws {
        try db.executeStatement(sql: """
            INSERT OR IGNORE INTO pop3_messages (account_id, uidl, uid, folder, size, first_seen_ms, moved_ms)
            VALUES (?, ?, ?, 'INBOX', ?, ?, ?);
            """, bindings: [accountID, message.uidl, uid, message.size, millis(), millis()])
    }

    /// Reads the header of every message here that has none yet and is still on the server. Once more too where an earlier version
    /// could not read the subject or lost the sender (`SyncCoordinator.isBetter`): those did not write down `isUnavailable`. What
    /// is kept of such a message stays until the server gives its header, and a refusal may be one of the moment: it is asked for
    /// at the next checks too, `keptTries` times in all.
    private func fillHeaders(listing: [POP3Listing], connection: any POP3Connection) async throws {
        let missing = try db.query(sql: """
            SELECT uidl, uid, header_json != '' AS is_kept FROM pop3_messages WHERE account_id = ? AND purged = 0 AND (header_json = ''
                OR (instr(header_json, char(65533)) > 0 OR instr(header_json, '"from":""') > 0) AND instr(header_json, '"isUnavailable"') = 0);
            """, bindings: [accountID])
        guard !missing.isEmpty else { return }
        let kept = Set(missing.filter { $0["is_kept"] as? Int64 == 1 }.compactMap { $0["uid"] as? Int64 })
        let byUIDL = Dictionary(listing.map { ($0.uidl, $0) }, uniquingKeysWith: { first, _ in first })
        let requests = missing.compactMap { row -> POP3HeaderRequest? in
            guard let uidl = row["uidl"] as? String, let uid = row["uid"] as? Int64, let message = byUIDL[uidl] else { return nil }
            return POP3HeaderRequest(n: message.n, uidl: uidl, uid: UInt32(clamping: uid), size: message.size)
        }
        for chunk in stride(from: 0, to: requests.count, by: 100).map({ Array(requests[$0..<min($0 + 100, requests.count)]) }) {
            var headers: [MessageHeaderDTO] = [], refused: [Int64] = []
            for header in try await connection.headers(chunk) {
                guard header.isBlank, let request = chunk.first(where: { $0.uid == header.uid }) else { headers.append(header); continue }
                guard !kept.contains(Int64(header.uid)) else { refused.append(Int64(header.uid)); continue }
                headers.append(try await refusedHeader(request, connection: connection))
            }
            let encoder = JSONEncoder()
            try db.transaction {
                for header in headers {
                    let json = String(decoding: try encoder.encode(header), as: UTF8.self)
                    try db.executeStatement(sql: """
                        UPDATE pop3_messages SET header_json = ?, message_id = ? WHERE account_id = ? AND uid = ?;
                        """, bindings: [json, header.messageId ?? "", accountID, Int64(header.uid)])
                    try Self.hideSentTwin(db: db, accountID: accountID, messageID: header.messageId ?? "")
                }
                for uid in refused {
                    // Counted in the header itself, where no reader looks. After the last it says what the headers read by now say.
                    try db.executeStatement(sql: """
                        UPDATE pop3_messages SET header_json = CASE WHEN COALESCE(json_extract(header_json, '$.refusals'), 0) + 1 < ?1
                            THEN json_set(header_json, '$.refusals', COALESCE(json_extract(header_json, '$.refusals'), 0) + 1)
                            ELSE json_set(header_json, '$.isUnavailable', json('false')) END
                        WHERE account_id = ?2 AND uid = ?3;
                        """, bindings: [Int64(Self.keptTries), accountID, uid])
                }
            }
        }
    }

    static let keptTries = 6
    /// The title of a message whose header the server does not give.
    static var unreadTitle: String { String(localized: "（读不到这封邮件的标题）") }

    /// The header of a message whose header the server refuses to give: from the message itself, should it give that, else one
    /// that says so. Either way it is written down, or every later check would ask for it again.
    private func refusedHeader(_ request: POP3HeaderRequest, connection: any POP3Connection) async throws -> MessageHeaderDTO {
        if request.size <= Self.largestDownload {
            do {
                try await store(POP3Listing(n: request.n, uidl: request.uidl, size: request.size), uid: Int64(request.uid), from: connection)
                var error: NSError?
                let json = MobilebridgeHeaderFromMIMEJSON(try Data(contentsOf: rawURL(uid: Int64(request.uid))), &error)
                if error == nil, let read = try? JSONDecoder().decode(BridgeMessage.self, from: Data(json.utf8)).dto, !read.isBlank {
                    return MessageHeaderDTO(
                        uid: request.uid, messageId: read.messageId, from: read.from, subject: read.subject, dateMs: read.dateMs,
                        arrivedMs: read.arrivedMs, sizeBytes: request.size, hasAttachments: read.hasAttachments, inReplyTo: read.inReplyTo, to: read.to, cc: read.cc,
                        isBulk: read.isBulk, category: read.category, isAutoReply: read.isAutoReply, asksReceipt: read.asksReceipt,
                        report: read.report, replyTo: read.replyTo
                    )
                }
            } catch let error as PlatformError where error.code == .revisionConflict || Self.isRefused(error) {}
        }
        return MessageHeaderDTO(uid: request.uid, messageId: nil, from: "", subject: Self.unreadTitle, dateMs: 0, sizeBytes: request.size)
    }

    /// The server will not give this one message (`mobilebridge.CodeRefused`); the others are not concerned.
    static func isRefused(_ error: PlatformError) -> Bool { error.message.hasPrefix("refused:") }

    /// Records which messages the server still has. A message that left it stays here; only its body, if it was never
    /// downloaded, can no longer be read.
    private func noteServerState(present: Set<String>) throws {
        let rows = try db.query(sql: "SELECT uidl, server_gone_ms FROM pop3_messages WHERE account_id = ?;", bindings: [accountID])
        try db.transaction {
            for row in rows {
                guard let uidl = row["uidl"] as? String else { continue }
                let gone = (row["server_gone_ms"] as? Int64 ?? 0) != 0
                if present.contains(uidl), gone {
                    try db.executeStatement(sql: "UPDATE pop3_messages SET server_gone_ms = 0 WHERE account_id = ? AND uidl = ?;", bindings: [accountID, uidl])
                } else if !present.contains(uidl), !gone {
                    try db.executeStatement(sql: "UPDATE pop3_messages SET server_gone_ms = ? WHERE account_id = ? AND uidl = ?;",
                                            bindings: [millis(), accountID, uidl])
                }
            }
        }
    }

    /// Brings in up to `limit` older messages still on the server that were never brought in, below the lowest UID.
    private func bringInOlder(limit: Int) async throws -> [MessageHeaderDTO] {
        let uids: [Int64] = try await visit { connection in
            var uids: [Int64] = []
            let listing = try await connection.list()
            let known = try knownUIDLs()
            let first = listing.firstIndex(where: { known.contains($0.uidl) }) ?? listing.endIndex
            let older = listing[..<first].filter { !known.contains($0.uidl) }.suffix(limit)
            try db.transaction {
                var counters = try state()
                for message in older.reversed() {
                    counters.bottom -= 1
                    guard counters.bottom > 0 else { throw PlatformError(code: .unknown, message: "pop3: the account ran out of UIDs") }
                    try insert(message, uid: counters.bottom)
                    uids.append(counters.bottom)
                }
                try saveState(counters)
            }
            try await fillHeaders(listing: listing, connection: connection)
            return uids
        }
        guard !uids.isEmpty else { return [] }
        let marks = Array(repeating: "?", count: uids.count).joined(separator: ",")
        return try rows(where: "folder = 'INBOX' AND uid IN (\(marks))", uids.map { $0 as Any }, limit: uids.count)
    }

    /// Trash keeps a message 30 days; Junk's are deleted after 30 days, on the server too unless the account keeps
    /// mail there. Its removal is dated when the message was put there, not now: it is that decision which has run its
    /// course, and the other devices hold what the person said later against it (`POP3SharedState`).
    private func expireLocally() throws {
        let cutoff = Int64((now().timeIntervalSince1970 - Self.keepSeconds) * 1000)
        let expired = try db.query(sql: """
            SELECT uid, folder, MAX(folder_ms, CASE folder_ms WHEN 0 THEN moved_ms ELSE 0 END) AS put_ms FROM pop3_messages
            WHERE account_id = ? AND purged = 0 AND folder IN (?, ?) AND moved_ms < ?;
            """, bindings: [accountID, Self.trash, Self.junk, cutoff])
        guard !expired.isEmpty else { return }
        try db.transaction {
            for row in expired {
                guard let uid = row["uid"] as? Int64 else { continue }
                if row["folder"] as? String == Self.junk, !keepOnServer { try queueDelete(uid: uid) }
                try Self.purge(db: db, accountID: accountID, uid: uid, rawDirectory: rawDirectory, ms: row["put_ms"] as? Int64 ?? millis())
            }
        }
    }

    /// Mail the list cached without a date sorted as 1970, below everything: it gets the time this device first saw it.
    private func dateUndated() throws {
        try db.executeStatement(sql: """
            UPDATE messages SET received_at_ms = (SELECT p.first_seen_ms FROM pop3_messages p
                WHERE p.account_id = messages.account_id AND p.uid = messages.uid)
            WHERE folder_id IN (SELECT id FROM folders WHERE account_id = ?) AND received_at_ms <= 0 AND EXISTS (SELECT 1 FROM pop3_messages p
                WHERE p.account_id = messages.account_id AND p.uid = messages.uid);
            """, bindings: [accountID])
    }

    /// How many messages would be gone with this device's copy: here in full, and not on the server any more. What is in Trash and
    /// Junk was given up already.
    public nonisolated static func onlyHere(db: SQLiteDatabase, accountID: String) throws -> Int {
        let count = try db.query(sql: """
            SELECT COUNT(*) AS n FROM pop3_messages
            WHERE account_id = ? AND purged = 0 AND raw_stored != 0 AND server_gone_ms != 0 AND folder NOT IN (?, ?);
            """, bindings: [accountID, trash, junk]).first?["n"] as? Int64
        return Int(count ?? 0)
    }

    // MARK: Download all old mail

    /// One batch of "download all old mail": logs in, lists the maildrop, and downloads up to `maxCount` messages
    /// (or `maxBytes`) not here yet, newest first, then logs out, so a check from another device or the watcher waits
    /// seconds, not the whole download. Older mail never brought in gets its row (below the lowest UID) and its
    /// header as it is downloaded. Counted: every message on the server this device keeps, except one deleted here,
    /// one larger than `largestDownload` (counted apart, never downloaded) and new mail the next check brings in.
    /// The counts are saved; a batch that leaves nothing to download ends the request.
    public func downloadOlder(maxCount: Int = 25, maxBytes: Int64 = 16 << 20) async throws -> POP3DownloadProgress {
        try ensureOpen()
        var progress: POP3DownloadProgress = try await visit { connection in
            guard connection.capabilities.readable else {
                throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "这个服务器不支持增量收信。"))
            }
            let listing = try await connection.list()
            let pending = Set(try pendingDeletes())
            var rows: [String: Row] = [:]
            for row in try db.query(sql: "SELECT uidl, uid, raw_stored, purged FROM pop3_messages WHERE account_id = ?;", bindings: [accountID]) {
                guard let uidl = row["uidl"] as? String, let uid = row["uid"] as? Int64 else { continue }
                rows[uidl] = Row(uid: uid, rawStored: (row["raw_stored"] as? Int64 ?? 0) != 0, purged: (row["purged"] as? Int64 ?? 0) != 0)
            }
            let firstKnown = listing.firstIndex { rows[$0.uidl] != nil } ?? listing.endIndex
            var progress = POP3DownloadProgress(wanted: true, stored: 0, total: 0, tooLarge: 0)
            var missing: [(message: POP3Listing, uid: Int64?)] = []
            for (index, message) in listing.enumerated().reversed() {
                let row = rows[message.uidl]
                guard !pending.contains(message.uidl), row?.purged != true else { continue }
                guard row != nil || index < firstKnown else { continue } // new mail: the next check's
                guard message.size <= Self.largestDownload else { progress.tooLarge += 1; continue }
                progress.total += 1
                if row?.rawStored == true { progress.stored += 1 } else { missing.append((message, row?.uid)) }
            }
            var count = 0, bytes: Int64 = 0, inserted = false
            for (message, known) in missing {
                guard count < maxCount, bytes < maxBytes else { break }
                try Task.checkCancellation()
                let uid: Int64
                if let known {
                    uid = known
                } else {
                    uid = try db.transaction {
                        var counters = try state()
                        counters.bottom -= 1
                        guard counters.bottom > 0 else { throw PlatformError(code: .unknown, message: "pop3: the account ran out of UIDs") }
                        try insert(message, uid: counters.bottom)
                        try saveState(counters)
                        return counters.bottom
                    }
                    inserted = true
                }
                do {
                    try await store(message, uid: uid, from: connection)
                } catch let error as PlatformError where error.code == .revisionConflict {
                    continue // the maildrop changed under the listing; the next batch lists it again
                } catch let error as PlatformError where Self.isRefused(error) {
                    // Not to be had: it does not keep the download from its end.
                    progress.total -= 1
                    progress.tooLarge += 1
                    continue
                }
                count += 1
                bytes += message.size
                progress.stored += 1
            }
            if inserted { try await fillHeaders(listing: listing, connection: connection) }
            return progress
        }
        progress.wanted = progress.stored < progress.total
        try Self.saveDownload(db: db, accountID: accountID, progress)
        return progress
    }

    /// Where "download all old mail" stands for the account, from the last batch; nil when it was never asked for.
    public nonisolated static func downloadProgress(db: SQLiteDatabase, accountID: String) throws -> POP3DownloadProgress? {
        guard let row = try db.query(sql: """
            SELECT download_wanted, download_total, download_done, download_large FROM pop3_state WHERE account_id = ?;
            """, bindings: [accountID]).first else { return nil }
        let progress = POP3DownloadProgress(
            wanted: (row["download_wanted"] as? Int64 ?? 0) != 0, stored: Int(row["download_done"] as? Int64 ?? 0),
            total: Int(row["download_total"] as? Int64 ?? 0), tooLarge: Int(row["download_large"] as? Int64 ?? 0)
        )
        return progress.wanted || progress.total > 0 || progress.tooLarge > 0 ? progress : nil
    }

    /// Asks for, or stops, "download all old mail". What was downloaded stays.
    public nonisolated static func setDownloadWanted(db: SQLiteDatabase, accountID: String, _ wanted: Bool) throws {
        try db.executeStatement(sql: """
            INSERT INTO pop3_state (account_id, top_uid, bottom_uid, first_sync_done, download_wanted) VALUES (?, ?, ?, 0, ?)
            ON CONFLICT(account_id) DO UPDATE SET download_wanted = excluded.download_wanted;
            """, bindings: [accountID, firstUID - 1, firstUID, wanted ? 1 : 0])
    }

    private static func saveDownload(db: SQLiteDatabase, accountID: String, _ progress: POP3DownloadProgress) throws {
        // A stop asked for during the batch stands: the batch only ever turns the request off.
        try db.executeStatement(sql: """
            UPDATE pop3_state SET download_total = ?, download_done = ?, download_large = ?,
                download_wanted = CASE WHEN ? THEN download_wanted ELSE 0 END
            WHERE account_id = ?;
            """, bindings: [progress.total, progress.stored, progress.tooLarge, progress.wanted ? 1 : 0, accountID])
    }

    // MARK: Session

    public func startIdle(folder: String) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: "pop3: no IDLE; checked every \(pollSeconds ?? 120) seconds")
    }

    public func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool {
        throw PlatformError(code: .capabilityNotAllowed, message: "pop3: no IDLE")
    }

    public func stopIdle() async throws {}

    public func disconnect() async throws {
        closed = true
    }

    private func ensureOpen() throws {
        guard !closed else { throw PlatformError(code: .capacityUnavailable, message: "pop3: the session was closed") }
    }

    private func millis() -> Int64 { Int64(now().timeIntervalSince1970 * 1000) }
}

struct POP3RawBox: @unchecked Sendable { let data: Data }

/// How far "download all old mail" got: of the messages on the server this device keeps, how many are here.
public struct POP3DownloadProgress: Sendable, Equatable {
    /// Whether the person asked for it and it is not done.
    public var wanted: Bool
    public var stored: Int
    public var total: Int
    /// Larger than the app downloads; not in `total`.
    public var tooLarge: Int

    public init(wanted: Bool, stored: Int, total: Int, tooLarge: Int) {
        self.wanted = wanted; self.stored = stored; self.total = total; self.tooLarge = tooLarge
    }

    public var isComplete: Bool { stored >= total }
}

/// One login at a time per account, across every session of this process: the server locks the maildrop for a
/// login and refuses a second ([IN-USE]).
actor POP3Gate {
    static let shared = POP3Gate()

    private var busy: Set<String> = []
    private var waiting: [String: [CheckedContinuation<Void, Never>]] = [:]

    func acquire(_ account: String) async {
        guard busy.contains(account) else {
            busy.insert(account)
            return
        }
        await withCheckedContinuation { waiting[account, default: []].append($0) }
    }

    /// Hands the login to the next waiter, which then holds it.
    func release(_ account: String) {
        if var queue = waiting[account], !queue.isEmpty {
            let next = queue.removeFirst()
            waiting[account] = queue.isEmpty ? nil : queue
            next.resume()
        } else {
            busy.remove(account)
        }
    }
}
