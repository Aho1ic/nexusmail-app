import Foundation
import NexusCore
import NexusPersistence

public struct SyncSummary: Sendable, Hashable {
    public let folder: String
    public let messagesAdded: Int
    public let uidvalidityReset: Bool
    public let uidValidity: UInt32
    public let headers: [MessageHeaderDTO]
    /// Cached messages taken out because the server no longer has them (deleted or moved by another client).
    public var messagesRemoved: Int = 0

    public init(folder: String, messagesAdded: Int, uidvalidityReset: Bool, uidValidity: UInt32 = 0, headers: [MessageHeaderDTO] = []) {
        self.folder = folder
        self.messagesAdded = messagesAdded
        self.uidvalidityReset = uidvalidityReset
        self.uidValidity = uidValidity
        self.headers = headers
    }
}

public actor SyncCoordinator {
    /// How many recent headers one sync pulls. §5.2 asks for "the last 30 days
    /// first, the first screen first"; the newest 50 is the metadata page that
    /// satisfies it without downloading a mailbox.
    public static let firstScreenLimit = 50

    private let db: SQLiteDatabase
    public let profileId: ProfileID
    public let accountId: AccountID
    private let session: any MailEngineSession

    public init(
        db: SQLiteDatabase,
        profileId: ProfileID,
        accountId: AccountID,
        session: any MailEngineSession
    ) {
        self.db = db
        self.profileId = profileId
        self.accountId = accountId
        self.session = session
    }

    /// Executes incremental sync for a folder, strictly handling UIDVALIDITY changes.
    public func syncFolder(folderName: String) async throws -> SyncSummary {
        // 1. Select folder on remote server to obtain authoritative UIDVALIDITY and UIDNEXT
        let (serverUIDValidity, _) = try await session.selectFolder(name: folderName)

        // 2. Query local folder record
        let folderQuery = """
            SELECT id, uidvalidity FROM folders
            WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
        """
        let rows = try db.query(sql: folderQuery, bindings: [profileId.rawValue, accountId.rawValue, folderName])

        var folderId: String
        var uidvalidityReset = false

        if let existing = rows.first, let localId = existing["id"] as? String {
            folderId = localId
            let localUIDValidity = UInt32((existing["uidvalidity"] as? Int64) ?? 0)

            if localUIDValidity == 0 {
                try db.executeStatement(
                    sql: "UPDATE folders SET uidvalidity = ? WHERE id = ?;",
                    bindings: [Int64(serverUIDValidity), folderId]
                )
            }

            // UIDVALIDITY Change Detection (§5.2, §13.1)
            if localUIDValidity != 0 && localUIDValidity != serverUIDValidity {
                uidvalidityReset = true
                try db.transaction {
                    // Purge remote message cache for this folder
                    let purgeFTS = """
                        DELETE FROM messages_fts
                        WHERE profile_id = ? AND message_id IN (
                            SELECT id FROM messages WHERE folder_id = ?
                        );
                    """
                    try db.executeStatement(sql: purgeFTS, bindings: [profileId.rawValue, folderId])

                    let purgeMsgs = "DELETE FROM messages WHERE folder_id = ?;"
                    try db.executeStatement(sql: purgeMsgs, bindings: [folderId])

                    // Invariant: Drafts and Outbox are NEVER touched!
                    let updateFolder = "UPDATE folders SET uidvalidity = ? WHERE id = ?;"
                    try db.executeStatement(sql: updateFolder, bindings: [Int64(serverUIDValidity), folderId])
                }
            }
        } else {
            // First time folder creation
            folderId = UUID().uuidString.lowercased()
            let insertFolder = """
                INSERT INTO folders (id, profile_id, account_id, remote_folder, uidvalidity)
                VALUES (?, ?, ?, ?, ?);
            """
            try db.executeStatement(
                sql: insertFolder,
                bindings: [folderId, profileId.rawValue, accountId.rawValue, folderName, Int64(serverUIDValidity)]
            )
        }

        // 3. Fetch the newest headers for the first screen. A hardcoded UID list
        // here would silently sync whatever those UIDs happen to be on this
        // server — which is how the placeholder [1, 2, 3] reached a real mailbox
        // and inserted three unrelated messages.
        let remoteHeaders = try await session.latestHeaders(folder: folderName, limit: Self.firstScreenLimit)
        try Task.checkCancellation()
        let addedCount = try store(remoteHeaders, folderId: folderId)
        let removedCount = try removeExpunged(remoteHeaders, limit: Self.firstScreenLimit, folderId: folderId)
        var summary = SyncSummary(folder: folderName, messagesAdded: addedCount, uidvalidityReset: uidvalidityReset, uidValidity: serverUIDValidity, headers: remoteHeaders)
        summary.messagesRemoved = removedCount
        return summary
    }

    /// The UIDs the newest window says the server no longer has, of `cached`. The window is the server's newest
    /// `limit` messages by sequence number, so a UID from its lowest up that it doesn't list was expunged since it
    /// was cached: deleted or moved in another client. When the window holds fewer than `limit`, it is the whole
    /// folder and any UID it doesn't list is gone. UIDs below a full window are older pages it says nothing about.
    /// An empty window removes nothing: a server answering with no messages by mistake must not empty the cache, and
    /// a folder emptied elsewhere is rare enough to wait for the user to refresh it.
    public static func expunged(cached: [UInt32], window: [UInt32], limit: Int) -> Set<UInt32> {
        guard !window.isEmpty else { return [] }
        let present = Set(window)
        let floor = window.count < limit ? 0 : (window.min() ?? 0)
        return Set(cached.filter { $0 >= floor && !present.contains($0) })
    }

    /// Takes the messages the server no longer has out of the cache (see `expunged`), with their search rows; their
    /// attachments and places in the user's own folders go with them (foreign keys). Returns how many.
    private func removeExpunged(_ remoteHeaders: [MessageHeaderDTO], limit: Int, folderId: String) throws -> Int {
        let rows = try db.query(sql: "SELECT id, uid FROM messages WHERE folder_id = ?;", bindings: [folderId])
        var ids: [UInt32: String] = [:]
        for row in rows {
            if let id = row["id"] as? String, let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) { ids[uid] = id }
        }
        let gone = Self.expunged(cached: Array(ids.keys), window: remoteHeaders.map(\.uid), limit: limit)
        guard !gone.isEmpty else { return 0 }
        try db.transaction {
            for uid in gone {
                guard let id = ids[uid] else { continue }
                try db.executeStatement(sql: "DELETE FROM messages_fts WHERE message_id = ?;", bindings: [id])
                try db.executeStatement(sql: "DELETE FROM messages WHERE id = ?;", bindings: [id])
            }
        }
        return gone.count
    }

    /// Fetches the page of headers just older than the oldest one cached for this folder and returns how many the
    /// server sent: zero means the start of the mailbox. A folder never synchronized gets its first page instead.
    public func syncOlder(folderName: String, limit: Int = firstScreenLimit) async throws -> Int {
        let rows = try db.query(sql: """
            SELECT f.id, f.uidvalidity, (SELECT MIN(uid) FROM messages WHERE folder_id = f.id) AS oldest
            FROM folders f WHERE f.profile_id = ? AND f.account_id = ? AND f.remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName])
        guard let folder = rows.first, let folderId = folder["id"] as? String,
              let validity = UInt32(exactly: folder["uidvalidity"] as? Int64 ?? 0), validity > 0,
              let oldest = UInt32(exactly: folder["oldest"] as? Int64 ?? 0), oldest > 0 else {
            return try await syncFolder(folderName: folderName).headers.count
        }
        let headers = try await session.headers(folder: folderName, uidvalidity: validity, before: oldest, limit: limit)
        try Task.checkCancellation()
        _ = try store(headers, folderId: folderId)
        return headers.count
    }

    /// Asks the server to search one folder, caches what it finds like any other page, and returns the cached
    /// message ids, newest first. A folder never synchronized gets its first page first, for its UIDVALIDITY.
    public func searchServer(folderName: String, query: String, limit: Int) async throws -> [String] {
        func folder() throws -> (id: String, validity: UInt32)? {
            guard let row = try db.query(sql: """
                SELECT id, uidvalidity FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
                """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first,
                  let id = row["id"] as? String,
                  let validity = UInt32(exactly: row["uidvalidity"] as? Int64 ?? 0), validity > 0 else { return nil }
            return (id, validity)
        }
        var target = try folder()
        if target == nil {
            _ = try await syncFolder(folderName: folderName)
            target = try folder()
        }
        guard let target else { return [] }
        let headers = try await session.search(folder: folderName, uidvalidity: target.validity, query: query, limit: limit)
        try Task.checkCancellation()
        _ = try store(headers, folderId: target.id)
        guard !headers.isEmpty else { return [] }
        let marks = Array(repeating: "?", count: headers.count).joined(separator: ",")
        return try db.query(
            sql: "SELECT id FROM messages WHERE folder_id = ? AND uid IN (\(marks)) ORDER BY received_at_ms DESC;",
            bindings: [target.id as Any] + headers.map { Int64($0.uid) as Any }
        ).compactMap { $0["id"] as? String }
    }

    /// Inserts headers not yet cached and refreshes the flags of those that are. A cached row keeps its preview and
    /// attachment flag, which the parsed body may already have corrected.
    private func store(_ remoteHeaders: [MessageHeaderDTO], folderId: String) throws -> Int {
        var addedCount = 0
        try db.transaction {
            for hdr in remoteHeaders {
                let existing = try db.query(
                    sql: "SELECT id FROM messages WHERE folder_id = ? AND uid = ?;",
                    bindings: [folderId, Int64(hdr.uid)]
                )
                // Repeated first-screen reads must retain the message's stable ID
                // and its FTS row rather than insert an orphan under a fresh UUID.
                if !existing.isEmpty {
                    try db.executeStatement(sql: """
                        UPDATE messages SET is_read = ?, is_starred = ?, revision = revision + 1
                        WHERE folder_id = ? AND uid = ?;
                        """, bindings: [hdr.flags.contains(where: { $0.lowercased() == "\\seen" }),
                                         hdr.flags.contains(where: { $0.lowercased() == "\\flagged" }), folderId, Int64(hdr.uid)])
                    continue
                }
                let msgId = UUID().uuidString.lowercased()
                let insertMsg = """
                    INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, snippet, received_at_ms, is_read, is_starred, has_attachments)
                    VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)
                    ON CONFLICT(folder_id, uid) DO NOTHING;
                """
                try db.executeStatement(
                    sql: insertMsg,
                    bindings: [
                        msgId,
                        profileId.rawValue,
                        accountId.rawValue,
                        folderId,
                        Int64(hdr.uid),
                        hdr.from,
                        hdr.subject,
                        hdr.dateMs,
                        hdr.flags.contains(where: { $0.lowercased() == "\\seen" }),
                        hdr.flags.contains(where: { $0.lowercased() == "\\flagged" }),
                        hdr.hasAttachments
                    ]
                )

                // Sync to FTS
                let insertFTS = """
                    INSERT INTO messages_fts (message_id, profile_id, subject, snippet)
                    VALUES (?, ?, ?, ?);
                """
                try db.executeStatement(
                    sql: insertFTS,
                    bindings: [msgId, profileId.rawValue, hdr.subject, hdr.subject]
                )
                addedCount += 1
            }
        }
        return addedCount
    }
}
