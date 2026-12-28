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
    public var messagesRemoved: Int { removedUIDs.count }
    /// Their UIDs. Each was asked for by itself and the server did not return it: a page that leaves one out is no proof.
    public var removedUIDs: Set<UInt32> = []
    /// Mail in `headers` that only changed its number in this folder: its UID now, and the one it had, which is among
    /// `removedUIDs`. Exchange gives a message it revises a new UID; so does any server to one moved out and back. Known
    /// by the Message-ID, so mail without one is not among them.
    public var renumbered: [UInt32: UInt32] = [:]
    /// The newest page alone, without what `headers` adds of the mail between it and the last sync.
    var newestPage: Set<UInt32> = []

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
    /// How much mail that came between two syncs, below the newest page, one sync catches up with, and how many UIDs
    /// it asks for to find it: where most of what came has left again, the UIDs are many and the mail is little.
    static let catchUpLimit = 1000
    static let catchUpUIDs = 5000
    /// How many UIDs "重新同步" asks for to find mail missing among the cached.
    static let missingUIDs = 20_000
    /// `folders.special_use` of a folder the mailbox no longer has: renamed or deleted on the server, or from before the
    /// mailbox was read another way. Its mail stays until the same message comes again (`store`).
    public static let vanishedUse = "vanished"

    private let db: SQLiteDatabase
    public let profileId: ProfileID
    public let accountId: AccountID
    private let session: any MailEngineSession
    /// The account's own addresses, lower case: a header whose To holds one of them was addressed to the account
    /// ("待回复"). Empty when the caller does not know them; then a cached row keeps what it had.
    private let ownAddresses: Set<String>
    /// Whether a folder of this name is a trash or junk folder, for a server that does not flag it.
    private let discards: @Sendable (String) -> Bool

    public init(
        db: SQLiteDatabase,
        profileId: ProfileID,
        accountId: AccountID,
        session: any MailEngineSession,
        ownAddresses: Set<String> = [],
        discards: @escaping @Sendable (String) -> Bool = { _ in false }
    ) {
        self.db = db
        self.profileId = profileId
        self.accountId = accountId
        self.session = session
        self.discards = discards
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
    ///
    /// When more mail came since the last sync than the newest page holds, the rest is fetched too and `headers` has
    /// all of it (`catchUp`). `reported: false` is for a caller that does not hand the summary to the rules and the
    /// notifications: what it finds new is cached, and stays new for the next sync that does.
    ///
    /// `onArrival` hears of new mail before the newest page is read, where that can be told (`readArrivals`): the page is
    /// hundreds of kilobytes over several round trips, and a person waiting for a code waits for all of it. The sync goes on
    /// when it returns, and its own summary has the same mail once more.
    public func syncFolder(
        folderName: String, catchUpRemovals: Bool = true, reported: Bool = true,
        onArrival: (@Sendable (SyncSummary, _ new: [MessageHeaderDTO]) async -> Void)? = nil
    ) async throws -> SyncSummary {
        // 1. Select folder on remote server to obtain authoritative UIDVALIDITY, UIDNEXT and the message count
        let state = try await session.recentFolderState(name: folderName)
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
                    // The same mail comes back under new UIDs: what the person set on it waits for that.
                    try MailReminderLinks.detach(
                        db: db, messagesWhere: "folder_id = ?", bindings: [folderId], to: folderId
                    )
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
                    let updateFolder = """
                        UPDATE folders SET uidvalidity = ?, paged_to_uid = 0, history_reached_ms = 0, history_start = 0,
                            seen_uidnext = 0, seen_messages = 0 WHERE id = ?;
                        """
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

        var addedCount = 0
        if let onArrival, let seen, !uidvalidityReset,
           let arrivals = try await readArrivals(folderName: folderName, folderId: folderId, since: seen, state: state) {
            addedCount += arrivals.summary.messagesAdded
            await onArrival(arrivals.summary, arrivals.new)
            try Task.checkCancellation()
        }

        // 3. Fetch the newest headers for the first screen. A hardcoded UID list
        // here would silently sync whatever those UIDs happen to be on this
        // server — which is how the placeholder [1, 2, 3] reached a real mailbox
        // and inserted three unrelated messages.
        let remoteHeaders = try await session.latestHeaders(folder: folderName, limit: Self.firstScreenLimit)
        try Task.checkCancellation()
        addedCount += try store(remoteHeaders, folderId: folderId)
        try extendPaging(to: remoteHeaders, folderId: folderId)
        // Before the position below is recorded: a sync cut short here starts from the old one again.
        var between: [MessageHeaderDTO] = []
        if let seen, seen.uidnext > 0, !uidvalidityReset, let lowest = remoteHeaders.map(\.uid).min(), Int64(lowest) > seen.uidnext,
           state.messages.map({ Int($0) > remoteHeaders.count }) ?? true {
            let caught = try await catchUp(folderName: folderName, folderId: folderId, from: seen.uidnext, below: lowest)
            between = caught.headers
            addedCount += caught.added
            try extendPaging(to: between, folderId: folderId)
        }
        var removed = try await removeExpunged(
            remoteHeaders, limit: Self.firstScreenLimit, folderEmpty: state.messages == 0, folderName: folderName, folderId: folderId
        )
        // Some servers leave UIDNEXT out. The newest message then says where the next sync goes on from, but not how
        // many have come.
        let position = state.uidnext > 0 ? Int64(state.uidnext) : (remoteHeaders.map(\.uid).max().map { Int64($0) + 1 } ?? 0)
        if let messages = state.messages, position > 0 {
            let now = FolderPosition(uidnext: position, messages: Int64(messages))
            var settled = true
            let window = Set(remoteHeaders.map(\.uid))
            let left = Self.removedElsewhere(since: seen, now: now)
            if catchUpRemovals, state.uidnext > 0, !uidvalidityReset, left.map({ $0 > removed.count }) ?? true,
               try cachesBeyond(window, folderId: folderId) {
                do {
                    _ = try await reconcileCache(
                        folderName: folderName, folderId: folderId, uidvalidity: serverUIDValidity, window: window, gone: &removed
                    )
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    // Not recorded, so the next sync checks again.
                    settled = false
                }
            }
            if session.pollSeconds != nil, !uidvalidityReset, let lowest = remoteHeaders.map(\.uid).min(), Self.movedIn(since: seen, now: now) > 0 {
                do {
                    try await fillGaps(
                        folderName: folderName, folderId: folderId, uidvalidity: serverUIDValidity, below: lowest, gone: Set(removed.keys)
                    )
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    settled = false
                }
            }
            let unreported = !reported && !uidvalidityReset && (seen?.uidnext ?? 0) > 0 && now.uidnext != seen?.uidnext
            if settled, !unreported {
                try db.executeStatement(
                    sql: "UPDATE folders SET seen_uidnext = ?, seen_messages = ? WHERE id = ?;",
                    bindings: [now.uidnext, now.messages, folderId]
                )
            }
        }
        var summary = SyncSummary(folder: folderName, messagesAdded: addedCount, uidvalidityReset: uidvalidityReset, uidValidity: serverUIDValidity,
                                  headers: remoteHeaders + between.filter { removed[$0.uid] == nil })
        summary.removedUIDs = Set(removed.keys)
        summary.renumbered = Self.renumbered(summary.headers, removed: removed)
        summary.newestPage = Set(remoteHeaders.map(\.uid))
        return summary
    }

    /// How much new mail is read ahead of the newest page. More than this, and the page is most of it anyway.
    static let arrivalLimit = 10

    /// The headers of the mail that came since the last sync, by themselves, and a summary that shows the newest page as it
    /// will be: the new mail before what the cache has. Nil when there is none, when there is much, and when it takes the whole
    /// page to say what is new:
    ///
    /// - A message whose Message-ID the folder has already, or that has none, may only have changed its number
    ///   (`SyncSummary.renumbered`). That is known once the old number is looked for.
    /// - A session that is polled gives its own numbers and has none for mail it has not listed yet.
    private func readArrivals(
        folderName: String, folderId: String, since seen: FolderPosition, state: FolderStateDTO
    ) async throws -> (summary: SyncSummary, new: [MessageHeaderDTO])? {
        let next = Int64(state.uidnext)
        guard session.pollSeconds == nil, seen.uidnext > 0, next > seen.uidnext, next - seen.uidnext <= Int64(Self.arrivalLimit) else { return nil }
        let wanted = Set((seen.uidnext..<next).compactMap { UInt32(exactly: $0) })
        let found = try await session.fetchBatch(folder: folderName, uids: wanted.sorted()).filter { wanted.contains($0.uid) }
        try Task.checkCancellation()
        let messageIDs = Set(found.compactMap(\.messageId))
        guard !found.isEmpty, messageIDs.count == found.count, try messageIDs.allSatisfy({ id in
            try db.query(sql: "SELECT 1 FROM messages WHERE header_message_id = ? AND folder_id = ? AND uid < ? LIMIT 1;",
                         bindings: [id, folderId, seen.uidnext]).isEmpty
        }) else { return nil }
        let added = try store(found, folderId: folderId)
        let floor = try db.query(
            sql: "SELECT uid FROM messages WHERE folder_id = ? AND uid < ? ORDER BY uid DESC LIMIT 1 OFFSET ?;",
            bindings: [folderId, seen.uidnext, Int64(Self.firstScreenLimit - 1)]
        ).first?["uid"] as? Int64 ?? 0
        let cached = seen.uidnext > UInt32.max ? [] : try cachedHeaders(folderId: folderId, from: floor, below: UInt32(seen.uidnext))
        return (SyncSummary(folder: folderName, messagesAdded: added, uidvalidityReset: false, uidValidity: state.uidvalidity,
                            headers: found.sorted { $0.uid > $1.uid } + cached), found)
    }

    /// The mail that came since the last sync below the newest page: every message with a UID from `first` up to
    /// `lowest`, newest first until `catchUpLimit`. Asked for by UID, never as "the page before", so no older mail
    /// comes with it (and a POP3 session has no reason to log in for some). Each batch is cached as it arrives; a sync
    /// that starts again asks only for what is not here yet and takes the rest from the cache, so one with little time
    /// still gets further every time.
    private func catchUp(
        folderName: String, folderId: String, from first: Int64, below lowest: UInt32
    ) async throws -> (headers: [MessageHeaderDTO], added: Int) {
        let cached = try cachedHeaders(folderId: folderId, from: first, below: lowest)
        let caught = try await fetchMissing(
            folderName: folderName, folderId: folderId, from: first, below: lowest, except: Set(cached.map(\.uid)),
            messages: Self.catchUpLimit - cached.count, uids: Self.catchUpUIDs, backfilled: false
        )
        return (cached + caught.headers, caught.added)
    }

    /// Asks for the UIDs from `first` up to `below` that are not in `except`, highest first, and caches what the server
    /// has of them, until `messages` came or `uids` were asked for. A batch is no more mail than the newest page, which
    /// has just come over this connection: a bigger one could time out on a slow one, every time, with nothing kept.
    /// Where most numbers have no mail any more, more are asked for at once.
    private func fetchMissing(
        folderName: String, folderId: String, from first: Int64, below: UInt32, except: Set<UInt32>,
        messages: Int, uids: Int, backfilled: Bool
    ) async throws -> (headers: [MessageHeaderDTO], added: Int) {
        var headers: [MessageHeaderDTO] = []
        var added = 0, asked = 0
        var next = below, size = Self.firstScreenLimit
        while headers.count < messages, asked < uids {
            var batch: [UInt32] = []
            while Int64(next) > max(first, 1), batch.count < size {
                next -= 1
                if !except.contains(next) { batch.append(next) }
            }
            guard !batch.isEmpty else { break }
            asked += batch.count
            let wanted = Set(batch)
            let found = try await session.fetchBatch(folder: folderName, uids: batch).filter { wanted.contains($0.uid) }
            try Task.checkCancellation()
            added += try store(found, folderId: folderId, backfilled: backfilled)
            headers += found
            size = found.count * 4 < batch.count ? min(size * 2, Self.confirmBatch) : Self.firstScreenLimit
        }
        return (headers, added)
    }

    /// Headers as the cache has them, for mail a sync cut short had already fetched.
    private func cachedHeaders(folderId: String, from first: Int64, below lowest: UInt32) throws -> [MessageHeaderDTO] {
        try db.query(sql: """
            SELECT uid, header_message_id, from_addr, subject, received_at_ms, is_read, is_starred, is_answered, has_attachments,
                   in_reply_to, is_bulk, category, auto_reply
            FROM messages WHERE folder_id = ? AND uid >= ? AND uid < ? ORDER BY uid DESC;
            """, bindings: [folderId, first, Int64(lowest)]).compactMap { row in
            guard let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) else { return nil }
            func set(_ column: String) -> Bool { (row[column] as? Int64 ?? 0) != 0 }
            func text(_ column: String) -> String? { (row[column] as? String).flatMap { $0.isEmpty ? nil : $0 } }
            return MessageHeaderDTO(
                uid: uid, messageId: text("header_message_id"), from: row["from_addr"] as? String ?? "",
                subject: row["subject"] as? String ?? "", dateMs: row["received_at_ms"] as? Int64 ?? 0,
                flags: (set("is_read") ? ["\\Seen"] : []) + (set("is_starred") ? ["\\Flagged"] : []) + (set("is_answered") ? ["\\Answered"] : []),
                hasAttachments: set("has_attachments"), inReplyTo: text("in_reply_to"), isBulk: set("is_bulk"),
                category: row["category"] as? String, isAutoReply: (row["auto_reply"] as? Int64).map { $0 != 0 }
            )
        }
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

    /// How many messages more a folder has than new numbers were given in it: over a session that gives them itself (Graph, EWS,
    /// POP3) mail moved in keeps the place its date or its old number gives it, behind mail read long ago, and more may have
    /// come at once than one sync catches up with. Over IMAP every message added takes a number of its own.
    static func movedIn(since seen: FolderPosition?, now: FolderPosition) -> Int {
        guard let seen, seen.uidnext > 0 else { return 0 }
        return Int(max(0, (now.messages - seen.messages) - (now.uidnext - seen.uidnext)))
    }

    /// Reads the mail that is missing among what is cached of a folder, as far back as it was read, below the newest page. It
    /// comes as old mail: neither the rules nor the notifications hear of it.
    private func fillGaps(
        folderName: String, folderId: String, uidvalidity: UInt32, below lowest: UInt32, gone: Set<UInt32>
    ) async throws {
        guard let folder = try db.query(sql: """
            SELECT f.paged_to_uid AS paged_to_uid, f.history_reached_ms AS reached,
                   (SELECT m.received_at_ms FROM messages m WHERE m.folder_id = f.id AND m.uid = f.paged_to_uid) AS oldest
            FROM folders f WHERE f.id = ?;
            """, bindings: [folderId]).first, let pagedTo = folder["paged_to_uid"] as? Int64, pagedTo > 0 else { return }
        let cached = Set(try db.query(sql: "SELECT uid FROM messages WHERE folder_id = ?;", bindings: [folderId])
            .compactMap { UInt32(exactly: $0["uid"] as? Int64 ?? -1) })
        if let since = [folder["reached"], folder["oldest"]].compactMap({ $0 as? Int64 }).filter({ $0 > 0 }).min(),
           let missing = try await session.missingHeaders(folder: folderName, uidvalidity: uidvalidity, sinceMs: since, cached: cached.union(gone)) {
            try Task.checkCancellation()
            _ = try store(missing, folderId: folderId, backfilled: true)
            return
        }
        _ = try await fetchMissing(
            folderName: folderName, folderId: folderId, from: pagedTo, below: lowest, except: cached.union(gone),
            messages: .max, uids: Self.missingUIDs, backfilled: true
        )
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

    /// Which of `headers` are messages just taken out of the same folder under a lower UID (`removed`, with their
    /// Message-IDs), and that UID. Another folder's copy never counts: Gmail's All Mail and Sent hold the same IDs.
    static func renumbered(_ headers: [MessageHeaderDTO], removed: [UInt32: String]) -> [UInt32: UInt32] {
        var numbers: [String: UInt32] = [:]
        for (uid, messageID) in removed where !messageID.isEmpty { numbers[messageID] = max(uid, numbers[messageID] ?? 0) }
        guard !numbers.isEmpty else { return [:] }
        var renumbered: [UInt32: UInt32] = [:]
        for header in headers {
            guard let messageID = header.messageId, let before = numbers[messageID], before < header.uid else { continue }
            renumbered[header.uid] = before
        }
        return renumbered
    }

    /// Takes the messages the server no longer has out of the cache (see `expunged`), with their search rows; their
    /// attachments and places in the user's own folders go with them (foreign keys). Returns their UIDs, each with the
    /// Message-ID it had here ("" for none).
    ///
    /// The window alone is not proof. A server that answers the window's SEARCH with only part of the range, or drops
    /// some FETCH answers, makes a short window look like the whole folder, and every cached message outside it would
    /// go (other clients lost whole inboxes that way). So the candidates are asked for again by UID, a separate
    /// command the server answers only for messages it has, and only those it does not return leave the cache. What
    /// that check does not get to stays this round; the next sync tries again.
    private func removeExpunged(
        _ remoteHeaders: [MessageHeaderDTO], limit: Int, folderEmpty: Bool = false, folderName: String, folderId: String
    ) async throws -> [UInt32: String] {
        let rows = try db.query(sql: "SELECT id, uid FROM messages WHERE folder_id = ?;", bindings: [folderId])
        var ids: [UInt32: String] = [:]
        for row in rows {
            if let id = row["id"] as? String, let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) { ids[uid] = id }
        }
        let candidates = Self.expunged(cached: Array(ids.keys), window: remoteHeaders.map(\.uid), limit: limit, folderEmpty: folderEmpty)
        var gone: [UInt32: String] = [:]
        do {
            try await removeConfirmed(candidates, folderName: folderName, gone: &gone) { ids[$0] }
        } catch is CancellationError {
            throw CancellationError()
        } catch {}
        return gone
    }

    /// Takes those of `candidates` out of the cache that the server does not return when asked for them by UID, and adds
    /// them to `gone`, as `removeExpunged` gives them. `row` gives the id of a cached message. Each batch goes as soon as
    /// it is confirmed, so on a slow line there are fewer to ask about the next time.
    private func removeConfirmed(
        _ candidates: Set<UInt32>, folderName: String, gone: inout [UInt32: String], row: (UInt32) -> String?
    ) async throws {
        for batch in Self.confirmBatches(candidates) {
            let confirmed = batch.subtracting(try await session.fetchBatch(folder: folderName, uids: batch.sorted()).map(\.uid))
            try Task.checkCancellation()
            try remove(confirmed, gone: &gone, row: row)
        }
    }

    /// Takes these messages out of the cache and adds them to `gone`, all at once: each look into the search table by
    /// message reads the whole of it.
    private func remove(_ uids: Set<UInt32>, gone: inout [UInt32: String], row: (UInt32) -> String?) throws {
        var messageIDs = Dictionary(uniqueKeysWithValues: uids.map { ($0, "") })
        let ids = uids.compactMap(row)
        if !ids.isEmpty {
            let list = try Self.jsonList(ids)
            try db.transaction {
                for left in try db.query(
                    sql: "SELECT uid, header_message_id FROM messages WHERE id IN (SELECT value FROM json_each(?));", bindings: [list]
                ) {
                    guard let uid = UInt32(exactly: left["uid"] as? Int64 ?? -1) else { continue }
                    messageIDs[uid] = left["header_message_id"] as? String ?? ""
                }
                try db.executeStatement(sql: "DELETE FROM messages_fts WHERE message_id IN (SELECT value FROM json_each(?));", bindings: [list])
                try db.executeStatement(sql: "DELETE FROM messages WHERE id IN (SELECT value FROM json_each(?));", bindings: [list])
            }
        }
        gone.merge(messageIDs) { known, _ in known }
    }

    /// Row ids for one statement, however many there are.
    private static func jsonList(_ ids: [String]) throws -> String { String(decoding: try JSONEncoder().encode(ids), as: UTF8.self) }

    /// Of these UIDs, the ones a page of the folder leaves out and the server does not return when asked for them
    /// either: for mail this device announced but never cached (a push), which the sync's own check does not cover.
    /// Mail that arrived after the page was read is returned, since this asks later. None when the check cannot be made.
    public func confirmedMissing(_ uids: Set<UInt32>, from page: [MessageHeaderDTO], folderName: String) async -> Set<UInt32> {
        var missing = Self.expunged(cached: Array(uids), window: page.map(\.uid), limit: Self.firstScreenLimit)
        for batch in Self.confirmBatches(missing) {
            guard let present = try? await session.fetchBatch(folder: folderName, uids: batch.sorted()) else { return [] }
            missing.subtract(present.map(\.uid))
        }
        return missing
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

    /// "重新同步这个邮箱" for one folder: the newest page first, as any sync, then every cached message compared with the
    /// server. Those it has get its read and star flags; those it does not have were deleted or moved elsewhere and
    /// leave the cache. Mail older than the window is otherwise only compared when some of it has left, so this
    /// is where its flags and deletions catch up. Mail missing among the cached is fetched last (`fillGaps`).
    ///
    /// Only mail the server no longer has is removed, so the user's own folders and to-dos keep every message that
    /// still exists (deleting and fetching again would have dropped them: they hang on the message's local id). The
    /// newest window was read a moment before; an answer that does not hold all of it is not to be trusted, and then,
    /// as with an empty window, nothing is removed.
    public func checkCachedMail(folderName: String) async throws -> CachedMailCheck {
        let summary = try await syncFolder(folderName: folderName, catchUpRemovals: false, reported: false)
        let window = summary.newestPage
        guard let folder = try db.query(sql: """
            SELECT id FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first, let folderId = folder["id"] as? String else {
            return CachedMailCheck()
        }
        var gone: [UInt32: String] = [:]
        let result = try await reconcileCache(
            folderName: folderName, folderId: folderId, uidvalidity: summary.uidValidity, window: window, gone: &gone
        )
        if !result.readHeaders { try await completeOldRows(folderName: folderName, folderId: folderId) }
        if let lowest = window.min() {
            try await fillGaps(
                folderName: folderName, folderId: folderId, uidvalidity: summary.uidValidity, below: lowest, gone: Set(gone.keys)
            )
        }
        return CachedMailCheck(checked: result.checked, removed: gone.count)
    }

    /// Reads the headers of mail an earlier version cached without the columns that came later (category, automatic
    /// reply, and with them the recipients and the reply headers). Every header read now fills them, so each row needs
    /// this once.
    private func completeOldRows(folderName: String, folderId: String) async throws {
        let bare = try db.query(sql: """
            SELECT uid FROM messages WHERE folder_id = ? AND (category IS NULL OR auto_reply IS NULL);
            """, bindings: [folderId]).compactMap { UInt32(exactly: $0["uid"] as? Int64 ?? -1) }
        for batch in Self.confirmBatches(Set(bare)) {
            let headers = try await session.fetchBatch(folder: folderName, uids: batch.sorted())
            try Task.checkCancellation()
            _ = try store(headers.filter { batch.contains($0.uid) }, folderId: folderId)
        }
    }

    private struct CachedRow {
        let id: String
        let isRead, isStarred, isAnswered: Bool
    }

    /// Compares every cached message of the folder with the server: its marks follow, and what the server no longer has
    /// leaves the cache and is added to `gone`. `window` is the newest page just read; unless all of it is in the answer,
    /// the answer is not trusted and nothing is removed.
    ///
    /// The session compares by UID where it can (`compareCache`). A list that leaves a message out is then only the first
    /// word: it goes when the server, asked for that message by itself with another command, does not return it either.
    /// Where the session cannot, every header is asked for again (`readHeaders`).
    ///
    /// Newest first and a part at a time, each kept when it is answered, so a check cut short on a slow line has less to
    /// write and to confirm the next time.
    private func reconcileCache(
        folderName: String, folderId: String, uidvalidity: UInt32, window: Set<UInt32>, gone: inout [UInt32: String]
    ) async throws -> (checked: Int, readHeaders: Bool) {
        var rows: [UInt32: CachedRow] = [:]
        for row in try db.query(sql: "SELECT id, uid, is_read, is_starred, is_answered FROM messages WHERE folder_id = ?;", bindings: [folderId]) {
            guard let id = row["id"] as? String, let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) else { continue }
            func set(_ column: String) -> Bool { (row[column] as? Int64 ?? 0) != 0 }
            rows[uid] = CachedRow(id: id, isRead: set("is_read"), isStarred: set("is_starred"), isAnswered: set("is_answered"))
        }
        // The newest page leads, so the answer to the first part says whether the server is to be believed. What the
        // person moved out of it since it was read is not cached any more, and not asked about.
        let page = window.intersection(rows.keys)
        let sorted = page.sorted(by: >) + rows.keys.filter { !page.contains($0) }.sorted(by: >)
        var readHeaders = false, trusted = false
        var start = 0
        while start < sorted.count {
            let part = Array(sorted[start..<min(sorted.count, start + (readHeaders ? Self.confirmBatch : Self.compareBatch))])
            let missing: Set<UInt32>
            if readHeaders {
                let headers = try await session.fetchBatch(folder: folderName, uids: part).filter { rows[$0.uid] != nil }
                try Task.checkCancellation()
                _ = try store(headers, folderId: folderId)
                missing = Set(part).subtracting(headers.map(\.uid))
            } else {
                let cached = CachedMessagesDTO(
                    uids: part, unread: part.filter { rows[$0]?.isRead == false }, starred: part.filter { rows[$0]?.isStarred == true },
                    answered: part.filter { rows[$0]?.isAnswered == true }
                )
                guard let found = try await session.compareCache(folder: folderName, uidvalidity: uidvalidity, with: cached) else {
                    readHeaders = true
                    continue
                }
                try Task.checkCancellation()
                try follow(found, rows: rows)
                missing = Set(found.missing).intersection(part)
            }
            if start == 0 { trusted = !page.isEmpty && page.isDisjoint(with: missing) }
            if trusted, readHeaders {
                try remove(missing, gone: &gone) { rows[$0]?.id }
            } else if trusted {
                try await removeConfirmed(missing, folderName: folderName, gone: &gone) { rows[$0]?.id }
            }
            start += part.count
        }
        return (rows.count, readHeaders)
    }

    /// Writes the marks that changed on the server, and only those rows.
    private func follow(_ found: CacheDifferencesDTO, rows: [UInt32: CachedRow]) throws {
        let changes = [
            (found.read, "is_read = 1"), (found.unread, "is_read = 0"), (found.starred, "is_starred = 1"),
            (found.unstarred, "is_starred = 0"), (found.answered, "is_answered = 1"),
        ].map { uids, mark in (ids: uids.compactMap { rows[$0]?.id }, mark: mark) }.filter { !$0.ids.isEmpty }
        guard !changes.isEmpty else { return }
        try db.transaction {
            for change in changes {
                try db.executeStatement(
                    sql: "UPDATE messages SET \(change.mark), revision = revision + 1 WHERE id IN (SELECT value FROM json_each(?));",
                    bindings: [try Self.jsonList(change.ids)]
                )
            }
        }
    }

    /// How many cached messages one comparison names, the most a session takes.
    static let compareBatch = 10_000
    /// How many UIDs one fetch asks for that confirms what left, or that reads headers again.
    static let confirmBatch = 200

    private static func confirmBatches(_ uids: Set<UInt32>) -> [Set<UInt32>] {
        let sorted = uids.sorted()
        return stride(from: 0, to: sorted.count, by: confirmBatch).map { Set(sorted[$0..<min($0 + confirmBatch, sorted.count)]) }
    }

    /// Records how far back this folder has been read page by page. The oldest cached UID does not say that: server
    /// search and the starred view also cache single old messages, and paging from one of those would skip
    /// everything between.
    ///
    /// How far back in time that reaches goes with it (`history_reached_ms`), for the history range: the newest date
    /// on the page, so one message with a backdated Date header does not make the whole folder look read to there.
    private func extendPaging(to page: [MessageHeaderDTO], folderId: String) throws {
        guard let oldest = page.map(\.uid).min() else { return }
        let reached = page.map(\.dateMs).max() ?? 0
        try db.executeStatement(
            sql: """
                UPDATE folders SET paged_to_uid = ?,
                    history_reached_ms = CASE WHEN ? > 0 AND (history_reached_ms = 0 OR history_reached_ms > ?) THEN ? ELSE history_reached_ms END
                WHERE id = ? AND (paged_to_uid = 0 OR paged_to_uid > ?);
                """,
            bindings: [Int64(oldest), reached, reached, reached, folderId, Int64(oldest)]
        )
    }

    /// Fetches the page of headers just older than the last one read for this folder and returns how many the server
    /// sent: zero means the start of the mailbox, which the folder then records (`history_start`). A folder never
    /// synchronized gets its first page instead. `backfilled`: the history range fetches it in the background, and the
    /// new rows are marked so nothing treats them as mail that just arrived (AI notes).
    public func syncOlder(folderName: String, limit: Int = firstScreenLimit, backfilled: Bool = false) async throws -> Int {
        let rows = try db.query(sql: """
            SELECT id, uidvalidity, paged_to_uid FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName])
        guard let folder = rows.first, let folderId = folder["id"] as? String,
              let validity = UInt32(exactly: folder["uidvalidity"] as? Int64 ?? 0), validity > 0,
              let oldest = UInt32(exactly: folder["paged_to_uid"] as? Int64 ?? 0), oldest > 0 else {
            return try await syncFolder(folderName: folderName, reported: false).headers.count
        }
        let headers = try await session.headers(folder: folderName, uidvalidity: validity, before: oldest, limit: limit)
        try Task.checkCancellation()
        _ = try store(headers, folderId: folderId, backfilled: backfilled)
        try extendPaging(to: headers, folderId: folderId)
        if headers.isEmpty {
            try db.executeStatement(sql: "UPDATE folders SET history_start = 1 WHERE id = ?;", bindings: [folderId])
        }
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
        _ = try await syncFolder(folderName: folderName, reported: false)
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

    /// Looks in one folder for the message with this Message-ID and caches its header as a server search does: mail
    /// this app moved there, which the newest page holds only when it is recent. A session without such a lookup, or a
    /// folder the server renumbered, gets the newest page read instead.
    public func cacheMessage(folderName: String, messageID: String) async throws {
        guard let target = try await knownFolder(folderName) else { return }
        do {
            let headers = try await session.find(folder: folderName, uidvalidity: target.validity, messageID: messageID)
            try Task.checkCancellation()
            _ = try store(headers, folderId: target.id)
        } catch let error as PlatformError where error.code == .capabilityNotAllowed || error.code == .revisionConflict
            || error.message.contains("uidvalidity changed") {
            _ = try await syncFolder(folderName: folderName, reported: false)
        }
    }

    /// The `recipients` column: To and Cc as ",a,b,", lower case, without duplicates; empty when the header named none.
    public nonisolated static func recipientsColumn(_ header: MessageHeaderDTO) -> String { recipientsColumn(header.to + header.cc) }

    /// The column for these bare addresses.
    public nonisolated static func recipientsColumn(_ recipients: [String]) -> String {
        var seen = Set<String>()
        let addresses = recipients
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
            .filter { !$0.isEmpty && !$0.contains(",") && seen.insert($0).inserted }
        return addresses.isEmpty ? "" : "," + addresses.joined(separator: ",") + ","
    }

    /// How many of that column's addresses, from its beginning, were written to directly.
    nonisolated static func directRecipients(_ header: MessageHeaderDTO) -> Int64 {
        Int64(recipientsColumn(header.to).split(separator: ",").count)
    }

    /// Inserts headers not yet cached and refreshes the flags of those that are. A cached row keeps its preview and
    /// attachment flag, which the parsed body may already have corrected.
    ///
    /// A message this device has in a folder that is no more (`vanishedUse`) takes its row along: whatever hangs on the
    /// row, a to-do, a place in the person's own folders, an annotation, a mark not sent yet, stays with the message.
    private func store(_ remoteHeaders: [MessageHeaderDTO], folderId: String, backfilled: Bool = false) throws -> Int {
        var addedCount = 0
        try db.transaction {
            let leftBehind = try leftBehind(folderId: folderId)
            for hdr in remoteHeaders {
                var existing = try db.query(
                    sql: "SELECT id FROM messages WHERE folder_id = ? AND uid = ?;",
                    bindings: [folderId, Int64(hdr.uid)]
                )
                var isRead = hdr.flags.contains { $0.lowercased() == "\\seen" }
                var isStarred = hdr.flags.contains { $0.lowercased() == "\\flagged" }
                if existing.isEmpty, let leftBehind {
                    if let id = try leftBehindRow(of: hdr, for: leftBehind) {
                        try db.executeStatement(sql: "UPDATE messages SET folder_id = ?, uid = ? WHERE id = ?;",
                                                bindings: [folderId, Int64(hdr.uid), id])
                        existing = [["id": id]]
                        if let marks = try handOverMarks(of: id, to: hdr.uid) { (isRead, isStarred) = marks }
                    } else if hdr.dateMs < leftBehind.readBeforeMs, let marks = try takeForRead(hdr.uid) {
                        (isRead, isStarred) = marks
                    }
                }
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
                            is_bulk = CASE WHEN ? THEN MAX(is_bulk, ?) ELSE ? END,
                            category = COALESCE(?, category),
                            auto_reply = COALESCE(?, auto_reply),
                            recipients = CASE WHEN recipients = '' THEN ? ELSE recipients END,
                            to_count = CASE WHEN to_count = 0 THEN ? ELSE to_count END
                        WHERE folder_id = ? AND uid = ?;
                        """, bindings: [isRead, isStarred, hdr.messageId ?? "", hdr.inReplyTo ?? "", toMe != nil, toMe == true,
                                         hdr.isAnswered,
                                         // Graph and Exchange lists tell neither.
                                         hdr.category == nil, hdr.isBulk, hdr.isBulk, hdr.category as Any, hdr.isAutoReply as Any,
                                         recipients, Self.directRecipients(hdr), folderId, Int64(hdr.uid)])
                    continue
                }
                let msgId = UUID().uuidString.lowercased()
                let insertMsg = """
                    INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, snippet, received_at_ms, is_read, is_starred, has_attachments,
                                          header_message_id, in_reply_to, to_me, is_answered, is_bulk, recipients, to_count, category, backfilled, auto_reply)
                    VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
                        isRead,
                        isStarred,
                        hdr.hasAttachments,
                        hdr.messageId ?? "", hdr.inReplyTo ?? "", toMe == true, hdr.isAnswered, hdr.isBulk, recipients, Self.directRecipients(hdr),
                        hdr.category as Any, backfilled, hdr.isAutoReply as Any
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

    /// A folder mail can be taken along to.
    private struct LeftBehind {
        let folder: String
        /// A copy in the trash or in junk is no place for what the person filed or has to do; only mail that was in that very
        /// folder before.
        let sameFolderOnly: Bool
        /// How far back this device had read the folder of this name the way before; 0 when it had none.
        let readBeforeMs: Int64
    }

    /// Nil when the account has no mail in folders that are no more and had none of this name, which spares the look for each
    /// header.
    private func leftBehind(folderId: String) throws -> LeftBehind? {
        guard let row = try db.query(sql: """
            SELECT new.remote_folder AS remote_folder, new.special_use AS special_use,
                   EXISTS (SELECT 1 FROM folders f JOIN messages m ON m.folder_id = f.id
                           WHERE f.account_id = new.account_id AND f.special_use = ?2) AS waits,
                   (SELECT MIN(old.history_reached_ms) FROM folders old WHERE old.account_id = new.account_id AND old.special_use = ?2
                        AND old.history_reached_ms > 0 AND \(LeftBehindFolder.isFormerSQL)) AS reached
            FROM folders new WHERE new.id = ?1 AND new.special_use != ?2;
            """, bindings: [folderId, Self.vanishedUse]).first, let name = row["remote_folder"] as? String else { return nil }
        let reached = row["reached"] as? Int64 ?? 0
        guard reached > 0 || row["waits"] as? Int64 == 1 else { return nil }
        return LeftBehind(folder: name, sameFolderOnly: ["trash", "junk"].contains(row["special_use"] as? String ?? "") || discards(name),
                          readBeforeMs: reached)
    }

    /// The row of the same message in a folder that is no more. One that was in a folder of this name goes before a copy from
    /// another; of those the inbox's for the inbox and another's for any other, since mail to oneself is in Sent as well,
    /// which two ways into a mailbox name differently; then the newest.
    private func leftBehindRow(of header: MessageHeaderDTO, for target: LeftBehind) throws -> String? {
        guard let messageID = header.messageId, !messageID.isEmpty else { return nil }
        let same = try db.query(sql: """
            SELECT m.id AS id, m.subject AS subject, m.from_addr AS from_addr, m.received_at_ms AS received_at_ms, f.remote_folder AS remote_folder
            FROM messages m JOIN folders f ON f.id = m.folder_id
            WHERE m.header_message_id = ? AND m.account_id = ? AND f.special_use = ? ORDER BY m.uid DESC;
            """, bindings: [messageID, accountId.rawValue, Self.vanishedUse]).filter {
            Self.isSameMail(header, subject: $0["subject"] as? String ?? "", from: $0["from_addr"] as? String ?? "",
                            receivedAtMs: $0["received_at_ms"] as? Int64 ?? 0)
        }
        func formerName(_ row: [String: Any]) -> String { LeftBehindFolder.formerName(row["remote_folder"] as? String ?? "") ?? "" }
        func isInbox(_ name: String) -> Bool { name.caseInsensitiveCompare("INBOX") == .orderedSame }
        if let here = same.first(where: { formerName($0) == target.folder }) { return here["id"] as? String }
        guard !target.sameFolderOnly else { return nil }
        return (same.first { isInbox(formerName($0)) == isInbox(target.folder) } ?? same.first)?["id"] as? String
    }

    /// A POP3 server keeps no marks, so mail that comes from one says nothing of having been read. What the row had goes into
    /// this device's record of the maildrop, unless another device has said otherwise, and comes back from there. Nil for a
    /// mailbox whose server keeps them.
    private func handOverMarks(of id: String, to uid: UInt32) throws -> (isRead: Bool, isStarred: Bool)? {
        try db.executeStatement(sql: """
            UPDATE pop3_messages SET (is_read, is_starred, is_answered) = (SELECT is_read, is_starred, is_answered FROM messages WHERE id = ?1)
            WHERE account_id = ?2 AND uid = ?3 AND read_ms = 0 AND starred_ms = 0;
            """, bindings: [id, accountId.rawValue, Int64(uid)])
        return try pop3Marks(uid)
    }

    /// Mail in a maildrop from before anything this device had of the folder. The server cannot say that it was read, and as
    /// unread it would come by the hundred, so it counts as read, unless another device has said otherwise. Nil as above.
    private func takeForRead(_ uid: UInt32) throws -> (isRead: Bool, isStarred: Bool)? {
        try db.executeStatement(sql: "UPDATE pop3_messages SET is_read = 1 WHERE account_id = ? AND uid = ? AND read_ms = 0;",
                                bindings: [accountId.rawValue, Int64(uid)])
        return try pop3Marks(uid)
    }

    private func pop3Marks(_ uid: UInt32) throws -> (isRead: Bool, isStarred: Bool)? {
        try db.query(sql: "SELECT is_read, is_starred FROM pop3_messages WHERE account_id = ? AND uid = ?;",
                     bindings: [accountId.rawValue, Int64(uid)]).first.map {
            (($0["is_read"] as? Int64 ?? 0) != 0, ($0["is_starred"] as? Int64 ?? 0) != 0)
        }
    }
}
