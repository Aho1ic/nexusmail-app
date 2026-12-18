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
    /// Starred mail is fetched in one go rather than page by page; this is the most one bridge request returns.
    public static let starredLimit = 500

    private let db: SQLiteDatabase
    public let profileId: ProfileID
    public let accountId: AccountID
    private let session: any MailEngineSession
    /// The account's own addresses, lower case: a header whose To holds one of them was addressed to the account
    /// ("待回复"). Empty when the caller does not know them; then a cached row keeps what it had.
    private let ownAddresses: Set<String>

    public init(
        db: SQLiteDatabase,
        profileId: ProfileID,
        accountId: AccountID,
        session: any MailEngineSession,
        ownAddresses: Set<String> = []
    ) {
        self.db = db
        self.profileId = profileId
        self.accountId = accountId
        self.session = session
        self.ownAddresses = Set(ownAddresses.map { $0.lowercased() }.filter { !$0.isEmpty })
    }

    /// Whether the header was addressed to the account (in To, not only copied), when the addresses are known.
    func addressedToAccount(_ header: MessageHeaderDTO) -> Bool? {
        guard !ownAddresses.isEmpty else { return nil }
        return header.to.contains { ownAddresses.contains($0.lowercased()) }
    }

    /// Executes incremental sync for a folder, strictly handling UIDVALIDITY changes.
    ///
    /// Mail removed elsewhere is found in the newest page every time. Past it, the cache is checked again only when
    /// the folder's message count says more left than the page accounts for (`removedElsewhere`), so a mail archived
    /// in another client leaves this list at the next sync however old it is. `catchUpRemovals: false` skips that check, for a caller
    /// about to check the whole cache itself.
    public func syncFolder(folderName: String, catchUpRemovals: Bool = true) async throws -> SyncSummary {
        // 1. Select folder on remote server to obtain authoritative UIDVALIDITY, UIDNEXT and the message count
        let state = try await session.folderState(name: folderName)
        let serverUIDValidity = state.uidvalidity

        // 2. Query local folder record
        let folderQuery = """
            SELECT id, uidvalidity, seen_uidnext, seen_messages FROM folders
            WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
        """
        let rows = try db.query(sql: folderQuery, bindings: [profileId.rawValue, accountId.rawValue, folderName])

        var folderId: String
        var uidvalidityReset = false
        var seen: FolderPosition?

        if let existing = rows.first, let localId = existing["id"] as? String {
            folderId = localId
            seen = FolderPosition(
                uidnext: existing["seen_uidnext"] as? Int64 ?? 0, messages: existing["seen_messages"] as? Int64 ?? 0
            )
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
                    let updateFolder = "UPDATE folders SET uidvalidity = ?, paged_to_uid = 0 WHERE id = ?;"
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
        try extendPaging(to: remoteHeaders, folderId: folderId)
        var removedCount = try await removeExpunged(
            remoteHeaders, limit: Self.firstScreenLimit, folderEmpty: state.messages == 0, folderName: folderName, folderId: folderId
        )
        if let messages = state.messages, state.uidnext > 0 {
            let now = FolderPosition(uidnext: Int64(state.uidnext), messages: Int64(messages))
            var settled = true
            let window = Set(remoteHeaders.map(\.uid))
            let left = Self.removedElsewhere(since: seen, now: now)
            if catchUpRemovals, !uidvalidityReset, left.map({ $0 > removedCount }) ?? true,
               try cachesBeyond(window, folderId: folderId) {
                do {
                    removedCount += try await reconcileCache(folderName: folderName, folderId: folderId, window: window).removed
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    // Not recorded, so the next sync checks again.
                    settled = false
                }
            }
            if settled {
                try db.executeStatement(
                    sql: "UPDATE folders SET seen_uidnext = ?, seen_messages = ? WHERE id = ?;",
                    bindings: [now.uidnext, now.messages, folderId]
                )
            }
        }
        var summary = SyncSummary(folder: folderName, messagesAdded: addedCount, uidvalidityReset: uidvalidityReset, uidValidity: serverUIDValidity, headers: remoteHeaders)
        summary.messagesRemoved = removedCount
        return summary
    }

    /// A folder's UIDNEXT and message count at one sync.
    public struct FolderPosition: Sendable, Hashable {
        public var uidnext: Int64
        public var messages: Int64

        public init(uidnext: Int64, messages: Int64) {
            self.uidnext = uidnext
            self.messages = messages
        }
    }

    /// How many messages left the folder between two syncs. Every message added since takes a new UID, so the count
    /// grows by exactly as much as UIDNEXT unless something was deleted or moved out. Nil when no position is
    /// recorded yet (the first sync, or the first after this was added): unknown, so mail archived elsewhere before
    /// is caught up once.
    public static func removedElsewhere(since seen: FolderPosition?, now: FolderPosition) -> Int? {
        guard let seen, seen.uidnext > 0 else { return nil }
        return Int(max(0, (now.uidnext - seen.uidnext) - (now.messages - seen.messages)))
    }

    /// Whether the folder has cached mail outside the newest page, which only a check of the whole cache can find
    /// gone.
    private func cachesBeyond(_ window: Set<UInt32>, folderId: String) throws -> Bool {
        try db.query(sql: "SELECT uid FROM messages WHERE folder_id = ?;", bindings: [folderId])
            .contains { row in UInt32(exactly: row["uid"] as? Int64 ?? -1).map { !window.contains($0) } ?? false }
    }

    /// The UIDs the newest window says the server no longer has, of `cached`. The window is the server's newest
    /// `limit` messages by sequence number, so a UID from its lowest up that it doesn't list was expunged since it
    /// was cached: deleted or moved in another client. When the window holds fewer than `limit`, it is the whole
    /// folder and any UID it doesn't list is gone. UIDs below a full window are older pages it says nothing about.
    /// An empty window removes nothing, unless the server also counts no messages in the folder (`folderEmpty`): a
    /// server answering with no messages by mistake must not empty the cache. Every candidate is still asked for by
    /// UID before it goes (`removeExpunged`).
    public static func expunged(cached: [UInt32], window: [UInt32], limit: Int, folderEmpty: Bool = false) -> Set<UInt32> {
        guard !window.isEmpty else { return folderEmpty ? Set(cached) : [] }
        let present = Set(window)
        let floor = window.count < limit ? 0 : (window.min() ?? 0)
        return Set(cached.filter { $0 >= floor && !present.contains($0) })
    }

    /// Takes the messages the server no longer has out of the cache (see `expunged`), with their search rows; their
    /// attachments and places in the user's own folders go with them (foreign keys). Returns how many.
    ///
    /// The window alone is not proof. A server that answers the window's SEARCH with only part of the range, or drops
    /// some FETCH answers, makes a short window look like the whole folder, and every cached message outside it would
    /// go (other clients lost whole inboxes that way). So the candidates are asked for again by UID, a separate
    /// command the server answers only for messages it has, and only those it does not return leave the cache. When
    /// that check cannot be made, nothing leaves this round; the next sync tries again.
    private func removeExpunged(
        _ remoteHeaders: [MessageHeaderDTO], limit: Int, folderEmpty: Bool = false, folderName: String, folderId: String
    ) async throws -> Int {
        let rows = try db.query(sql: "SELECT id, uid FROM messages WHERE folder_id = ?;", bindings: [folderId])
        var ids: [UInt32: String] = [:]
        for row in rows {
            if let id = row["id"] as? String, let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) { ids[uid] = id }
        }
        let candidates = Self.expunged(cached: Array(ids.keys), window: remoteHeaders.map(\.uid), limit: limit, folderEmpty: folderEmpty)
        guard !candidates.isEmpty else { return 0 }
        let gone: Set<UInt32>
        do {
            gone = try await confirmedGone(candidates, folder: folderName)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            return 0
        }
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

    /// What checking a folder's cache against the server found.
    public struct CachedMailCheck: Sendable, Hashable {
        /// Cached messages asked for again.
        public var checked = 0
        /// Of those, the ones the server no longer has, taken out of the cache.
        public var removed = 0

        public init(checked: Int = 0, removed: Int = 0) {
            self.checked = checked
            self.removed = removed
        }
    }

    /// "重新同步这个邮箱" for one folder: the newest page first, as any sync, then every cached message asked for
    /// again by UID. Those the server returns get its read and star flags; those it does not return have been deleted
    /// or moved elsewhere and leave the cache. Mail older than the window is otherwise never looked at again, so this
    /// is where its flags and deletions catch up.
    ///
    /// Only mail the server no longer has is removed, so the user's own folders and to-dos keep every message that
    /// still exists (deleting and fetching again would have dropped them: they hang on the message's local id). The
    /// newest window was read a moment before; a fetch that does not return all of it is not to be trusted, and then,
    /// as with an empty window, nothing is removed.
    public func checkCachedMail(folderName: String) async throws -> CachedMailCheck {
        let window = Set(try await syncFolder(folderName: folderName, catchUpRemovals: false).headers.map(\.uid))
        guard let folderId = try db.query(sql: """
            SELECT id FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first?["id"] as? String else {
            return CachedMailCheck()
        }
        return try await reconcileCache(folderName: folderName, folderId: folderId, window: window)
    }

    /// Asks the server for every cached message of the folder by UID: those it returns get its read and star flags,
    /// those it does not return leave the cache. `window` is the newest page just read; unless all of it comes back,
    /// the answer is not trusted and nothing is removed.
    private func reconcileCache(folderName: String, folderId: String, window: Set<UInt32>) async throws -> CachedMailCheck {
        var ids: [UInt32: String] = [:]
        for row in try db.query(sql: "SELECT id, uid FROM messages WHERE folder_id = ?;", bindings: [folderId]) {
            if let id = row["id"] as? String, let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) { ids[uid] = id }
        }
        guard !ids.isEmpty else { return CachedMailCheck() }
        var present: [MessageHeaderDTO] = []
        let sorted = ids.keys.sorted()
        for start in stride(from: 0, to: sorted.count, by: Self.confirmBatch) {
            present += try await session.fetchBatch(folder: folderName, uids: Array(sorted[start..<min(start + Self.confirmBatch, sorted.count)]))
            try Task.checkCancellation()
        }
        let returned = Set(present.map(\.uid))
        let trusted = !window.isEmpty && window.isSubset(of: returned)
        let gone = trusted ? Set(ids.keys).subtracting(returned) : []
        _ = try store(present.filter { ids[$0.uid] != nil }, folderId: folderId)
        if !gone.isEmpty {
            try db.transaction {
                for uid in gone {
                    guard let id = ids[uid] else { continue }
                    try db.executeStatement(sql: "DELETE FROM messages_fts WHERE message_id = ?;", bindings: [id])
                    try db.executeStatement(sql: "DELETE FROM messages WHERE id = ?;", bindings: [id])
                }
            }
        }
        return CachedMailCheck(checked: ids.count, removed: gone.count)
    }

    /// How many UIDs one confirming fetch asks for.
    static let confirmBatch = 200

    /// The candidates the server does not return when asked for them by UID.
    private func confirmedGone(_ candidates: Set<UInt32>, folder: String) async throws -> Set<UInt32> {
        var gone = candidates
        let sorted = candidates.sorted()
        for start in stride(from: 0, to: sorted.count, by: Self.confirmBatch) {
            let chunk = Array(sorted[start..<min(start + Self.confirmBatch, sorted.count)])
            let present = try await session.fetchBatch(folder: folder, uids: chunk)
            gone.subtract(present.map(\.uid))
        }
        return gone
    }

    /// Records how far back this folder has been read page by page. The oldest cached UID does not say that: server
    /// search and the starred view also cache single old messages, and paging from one of those would skip
    /// everything between.
    private func extendPaging(to page: [MessageHeaderDTO], folderId: String) throws {
        guard let oldest = page.map(\.uid).min() else { return }
        try db.executeStatement(
            sql: "UPDATE folders SET paged_to_uid = ? WHERE id = ? AND (paged_to_uid = 0 OR paged_to_uid > ?);",
            bindings: [Int64(oldest), folderId, Int64(oldest)]
        )
    }

    /// Fetches the page of headers just older than the last one read for this folder and returns how many the server
    /// sent: zero means the start of the mailbox. A folder never synchronized gets its first page instead.
    public func syncOlder(folderName: String, limit: Int = firstScreenLimit) async throws -> Int {
        let rows = try db.query(sql: """
            SELECT id, uidvalidity, paged_to_uid FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName])
        guard let folder = rows.first, let folderId = folder["id"] as? String,
              let validity = UInt32(exactly: folder["uidvalidity"] as? Int64 ?? 0), validity > 0,
              let oldest = UInt32(exactly: folder["paged_to_uid"] as? Int64 ?? 0), oldest > 0 else {
            return try await syncFolder(folderName: folderName).headers.count
        }
        let headers = try await session.headers(folder: folderName, uidvalidity: validity, before: oldest, limit: limit)
        try Task.checkCancellation()
        _ = try store(headers, folderId: folderId)
        try extendPaging(to: headers, folderId: folderId)
        return headers.count
    }

    /// Caches the mail starred on the server in one folder, the newest `limit` of it, and returns how many of those
    /// the starred view did not already show.
    public func syncStarred(folderName: String, limit: Int = starredLimit) async throws -> Int {
        guard let target = try await knownFolder(folderName) else { return 0 }
        let headers = try await session.flaggedHeaders(folder: folderName, uidvalidity: target.validity, limit: limit)
        try Task.checkCancellation()
        let shown = Set(try db.query(
            sql: "SELECT uid FROM messages WHERE folder_id = ? AND is_starred != 0;", bindings: [target.id]
        ).compactMap { $0["uid"] as? Int64 })
        _ = try store(headers, folderId: target.id)
        return headers.filter { !shown.contains(Int64($0.uid)) }.count
    }

    /// The folder's row and UIDVALIDITY. A folder never synchronized gets its first page first, which brings them.
    private func knownFolder(_ folderName: String) async throws -> (id: String, validity: UInt32)? {
        func folder() throws -> (id: String, validity: UInt32)? {
            guard let row = try db.query(sql: """
                SELECT id, uidvalidity FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
                """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first,
                  let id = row["id"] as? String,
                  let validity = UInt32(exactly: row["uidvalidity"] as? Int64 ?? 0), validity > 0 else { return nil }
            return (id, validity)
        }
        if let known = try folder() { return known }
        _ = try await syncFolder(folderName: folderName)
        return try folder()
    }

    /// Asks the server to search one folder, caches what it finds like any other page, and returns the cached
    /// message ids, newest first.
    public func searchServer(folderName: String, query: String, limit: Int) async throws -> [String] {
        guard let target = try await knownFolder(folderName) else { return [] }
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

    /// The `recipients` column: To and Cc as ",a,b,", lower case, without duplicates; empty when the header named none.
    public nonisolated static func recipientsColumn(_ header: MessageHeaderDTO) -> String {
        var seen = Set<String>()
        let addresses = (header.to + header.cc)
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
            .filter { !$0.isEmpty && !$0.contains(",") && seen.insert($0).inserted }
        return addresses.isEmpty ? "" : "," + addresses.joined(separator: ",") + ","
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
                // and its FTS row rather than insert an orphan under a fresh UUID. The reply headers fill rows
                // cached before they were kept; \Answered only ever turns on here, since a reply sent from this
                // device marks the row answered without writing the flag to the server.
                let toMe = addressedToAccount(hdr)
                let recipients = Self.recipientsColumn(hdr)
                if !existing.isEmpty {
                    try db.executeStatement(sql: """
                        UPDATE messages SET is_read = ?, is_starred = ?, revision = revision + 1,
                            header_message_id = CASE WHEN header_message_id = '' THEN ? ELSE header_message_id END,
                            in_reply_to = CASE WHEN in_reply_to = '' THEN ? ELSE in_reply_to END,
                            to_me = CASE WHEN ? THEN ? ELSE to_me END,
                            is_answered = CASE WHEN ? THEN 1 ELSE is_answered END,
                            is_bulk = ?,
                            recipients = CASE WHEN recipients = '' THEN ? ELSE recipients END
                        WHERE folder_id = ? AND uid = ?;
                        """, bindings: [hdr.flags.contains(where: { $0.lowercased() == "\\seen" }),
                                         hdr.flags.contains(where: { $0.lowercased() == "\\flagged" }),
                                         hdr.messageId ?? "", hdr.inReplyTo ?? "", toMe != nil, toMe == true,
                                         hdr.isAnswered, hdr.isBulk, recipients, folderId, Int64(hdr.uid)])
                    continue
                }
                let msgId = UUID().uuidString.lowercased()
                let insertMsg = """
                    INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, snippet, received_at_ms, is_read, is_starred, has_attachments,
                                          header_message_id, in_reply_to, to_me, is_answered, is_bulk, recipients)
                    VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
                        hdr.hasAttachments,
                        hdr.messageId ?? "", hdr.inReplyTo ?? "", toMe == true, hdr.isAnswered, hdr.isBulk, recipients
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
