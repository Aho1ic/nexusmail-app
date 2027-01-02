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
    /// Mail the server has and did not hand over (`MessageHeaderDTO.isUnavailable`). It is in `newestPage` and not in
    /// `headers`; the rest of the page came as usual.
    public var unavailableUIDs: Set<UInt32> = []
    /// Mail in `headers` that was refused when it was new and has come since (`RefusedMail`): new to the rules or the notices,
    /// whatever their marks say, until that is settled.
    public var late: [RefusedMail.Duty: Set<UInt32>] = [:]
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
    /// about to check the whole cache itself. `leavesRemovals` skips it too, and leaves it to the next sync of the folder: a session
    /// that cannot compare by number reads every header again for it, which a folder nobody is looking at is not worth.
    ///
    /// When more mail came since the last sync than the newest page holds, the rest is fetched too and `headers` has
    /// all of it (`catchUp`). `reported: false` is for a caller that does not hand the summary to the rules and the
    /// notifications: what it finds new is cached, and stays new for the next sync that does.
    ///
    /// `onArrival` hears of new mail before the newest page is read, where that can be told (`readArrivals`): the page is
    /// hundreds of kilobytes over several round trips, and a person waiting for a code waits for all of it. The sync goes on
    /// when it returns, and its own summary has the same mail once more.
    public func syncFolder(
        folderName: String, catchUpRemovals: Bool = true, leavesRemovals: Bool = false, reported: Bool = true,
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

            // UIDVALIDITY Change Detection (§5.2, §13.1). What is cached stays until the new page is here (`startOver`).
            uidvalidityReset = localUIDValidity != 0 && localUIDValidity != serverUIDValidity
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
        if uidvalidityReset {
            // The server counts mail and lists none: that is no page to give the cached mail up for.
            guard !remoteHeaders.isEmpty || (state.messages ?? 0) == 0 else {
                throw PlatformError(code: .capacityUnavailable, message: "protocol: the renumbered folder was not listed")
            }
            addedCount += try startOver(with: remoteHeaders, folderId: folderId, uidvalidity: serverUIDValidity)
        } else {
            addedCount += try store(remoteHeaders, folderId: folderId)
        }
        try mendPaging(folderId: folderId)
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
        var reached: FolderPosition?
        if let messages = state.messages, position > 0 {
            let now = FolderPosition(uidnext: position, messages: Int64(messages))
            var settled = true
            let window = Set(remoteHeaders.map(\.uid))
            let left = Self.removedElsewhere(since: seen, now: now)
            let hasGone = try state.uidnext > 0 && !uidvalidityReset && left.map { $0 > removed.count } ?? true
                && cachesBeyond(window, folderId: folderId)
            if catchUpRemovals, !leavesRemovals, hasGone {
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
            if session.pollSeconds != nil, !uidvalidityReset, let lowest = remoteHeaders.map(\.uid).min() {
                do {
                    if let own = try await session.ownNumbers(folder: folderName) {
                        try await takeMissing(of: own, folderName: folderName, folderId: folderId, below: lowest, gone: Set(removed.keys))
                    } else if Self.movedIn(since: seen, now: now) > 0 {
                        try await fillGaps(
                            folderName: folderName, folderId: folderId, uidvalidity: serverUIDValidity, below: lowest, gone: Set(removed.keys)
                        )
                    }
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    settled = false
                }
            }
            let unreported = !reported && !uidvalidityReset && (seen?.uidnext ?? 0) > 0 && now.uidnext != seen?.uidnext
            if settled, !unreported {
                // What is left for later counts as still there, so that the folder is as many short the next time.
                let owed = leavesRemovals && hasGone ? max(1, (left ?? 1) - removed.count) : 0
                reached = FolderPosition(uidnext: now.uidnext, messages: now.messages + Int64(owed))
            }
        }
        // The last question, and no reason for the sync to fail: an answer the client cannot read ends the connection. The newest page
        // has just said what there is to say about its own.
        do {
            _ = try await askForRefused(folderName: folderName, folderId: folderId, except: Set((remoteHeaders + between).map(\.uid)))
        } catch where Task.isCancelled || error is CancellationError {
            // Called off meanwhile. The caller still hears what was found, and may not come to do anything about it: the next sync
            // starts from the old position and says it again.
            reached = nil
        } catch {}
        if let reached {
            try db.executeStatement(
                sql: "UPDATE folders SET seen_uidnext = ?, seen_messages = ? WHERE id = ?;", bindings: [reached.uidnext, reached.messages, folderId]
            )
        }
        let known = (remoteHeaders + between.filter { removed[$0.uid] == nil }).filter { !$0.isUnavailable }
        // Nobody would do anything with it: it waits for the next sync that is reported.
        let late = reported ? try RefusedMail.late(folderID: folderId, db: db) : [:]
        let others = late.values.reduce(into: Set()) { $0.formUnion($1) }.subtracting(known.map(\.uid))
        var summary = SyncSummary(folder: folderName, messagesAdded: addedCount, uidvalidityReset: uidvalidityReset, uidValidity: serverUIDValidity,
                                  headers: known + (try cachedHeaders(others, folderId: folderId)))
        summary.late = late
        summary.removedUIDs = Set(removed.keys)
        summary.renumbered = Self.renumbered(summary.headers, removed: removed)
        summary.newestPage = Set(remoteHeaders.map(\.uid))
        summary.unavailableUIDs = Set((remoteHeaders + between).filter(\.isUnavailable).map(\.uid))
        return summary
    }

    /// The server has numbered the folder anew, as QQ and 163 do when they rebuild an index: the cached numbers stand for nothing
    /// any more, or for other mail. The mail itself is mostly the same, so the rows step aside into a hidden folder, as when a
    /// mailbox is received another way (`LeftBehindFolder`): each message that comes in again takes its row along, with the
    /// person's own folders, to-dos and marks not sent yet that hang on it. The newest page does so here, in the same transaction, so
    /// that no moment shows the folder empty; older mail when the history fetch or a page back brings it, and what does not come in
    /// a month goes. Drafts and the outbox are never touched.
    private func startOver(with page: [MessageHeaderDTO], folderId: String, uidvalidity: UInt32) throws -> Int {
        try db.transaction {
            let hidden = UUID().uuidString.lowercased()
            try db.executeStatement(sql: """
                INSERT INTO folders (id, profile_id, account_id, remote_folder, uidvalidity, special_use)
                SELECT ?, profile_id, account_id, ? || remote_folder, uidvalidity, ? FROM folders WHERE id = ?;
                """, bindings: [hidden, LeftBehindFolder.prefix(atMs: Int64(Date().timeIntervalSince1970 * 1000)), Self.vanishedUse, folderId])
            try db.executeStatement(sql: "UPDATE messages SET folder_id = ? WHERE folder_id = ?;", bindings: [hidden, folderId])
            try db.executeStatement(sql: """
                UPDATE folders SET uidvalidity = ?, paged_to_uid = 0, history_reached_ms = 0, history_start = 0,
                    seen_uidnext = 0, seen_messages = 0 WHERE id = ?;
                """, bindings: [Int64(uidvalidity), folderId])
            try RefusedMail.forgetAll(folderID: folderId, db: db)
            let added = try storeRows(page, folderId: folderId)
            // Mail without a Message-ID cannot be told again. Mail thrown away or written as a draft would pass for mail in a search
            // without its folder's role.
            let folder = try db.query(sql: "SELECT remote_folder, special_use FROM folders WHERE id = ?;", bindings: [folderId]).first
            let isDiscarded = ["trash", "junk", "drafts"].contains(folder?["special_use"] as? String ?? "")
                || discards(folder?["remote_folder"] as? String ?? "")
            let leaving = "SELECT m.id FROM messages m WHERE m.folder_id = ? AND NOT \(Self.tiedToMail)"
                + (isDiscarded ? "" : " AND m.header_message_id = ''")
            try db.executeStatement(sql: "DELETE FROM messages WHERE id IN (\(leaving));", bindings: [hidden])
            // What the person put off, or has to do, does not wait for the history fetch: the server is asked for that mail.
            try MailReminderLinks.detach(db: db, messagesWhere: Self.isAloneSQL, bindings: [hidden, hidden, folderId], to: folderId)
            try db.executeStatement(
                sql: "DELETE FROM folders WHERE id = ?1 AND NOT EXISTS (SELECT 1 FROM messages WHERE folder_id = ?1);", bindings: [hidden]
            )
            return added
        }
    }

    /// What the person did with a message (`m`) or still waits to be sent for it: it does not go with its folder.
    public static let tiedToMail = """
        (EXISTS (SELECT 1 FROM mail_collection_items i WHERE i.message_id = m.id)
         OR EXISTS (SELECT 1 FROM mail_snoozes s WHERE s.message_id = m.id)
         OR EXISTS (SELECT 1 FROM mail_todos t WHERE t.message_id = m.id)
         OR EXISTS (SELECT 1 FROM pending_flags p WHERE p.message_id = m.id)
         OR EXISTS (SELECT 1 FROM pending_departures d WHERE d.message_id = m.id))
        """

    /// Whether mail has come to the folder since its last sync, which one question to the server tells. A folder whose server does
    /// not say where it stands is read once.
    public func hasMoved(folderName: String) async throws -> Bool {
        let state = try await session.recentFolderState(name: folderName)
        try Task.checkCancellation()
        guard let folder = try db.query(sql: """
            SELECT uidvalidity, seen_uidnext FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first,
              folder["uidvalidity"] as? Int64 == Int64(state.uidvalidity), let seen = folder["seen_uidnext"] as? Int64, seen > 0 else { return true }
        return state.uidnext > 0 && Int64(state.uidnext) != seen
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
        try cachedHeaders(where: "folder_id = ? AND uid >= ? AND uid < ?", [folderId, first, Int64(lowest)])
    }

    private func cachedHeaders(_ uids: Set<UInt32>, folderId: String) throws -> [MessageHeaderDTO] {
        guard !uids.isEmpty else { return [] }
        return try cachedHeaders(where: "folder_id = ? AND uid IN (SELECT value FROM json_each(?))",
                                 [folderId, String(decoding: try JSONEncoder().encode(uids.sorted()), as: UTF8.self)])
    }

    private func cachedHeaders(where condition: String, _ bindings: [Any]) throws -> [MessageHeaderDTO] {
        try db.query(sql: """
            SELECT uid, header_message_id, from_addr, subject, received_at_ms, is_read, is_starred, is_answered, has_attachments,
                   in_reply_to, is_bulk, category, auto_reply, asks_receipt, receipt_sent, report, is_copied, reply_to
            FROM messages WHERE \(condition) ORDER BY uid DESC;
            """, bindings: bindings).compactMap { row in
            guard let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) else { return nil }
            func set(_ column: String) -> Bool { (row[column] as? Int64 ?? 0) != 0 }
            func text(_ column: String) -> String? { (row[column] as? String).flatMap { $0.isEmpty ? nil : $0 } }
            return MessageHeaderDTO(
                uid: uid, messageId: text("header_message_id"), from: row["from_addr"] as? String ?? "",
                subject: row["subject"] as? String ?? "", dateMs: row["received_at_ms"] as? Int64 ?? 0,
                flags: (set("is_read") ? ["\\Seen"] : []) + (set("is_starred") ? ["\\Flagged"] : []) + (set("is_answered") ? ["\\Answered"] : [])
                    + (set("receipt_sent") ? [MessageHeaderDTO.receiptSentFlag] : []),
                hasAttachments: set("has_attachments"), inReplyTo: text("in_reply_to"), isBulk: set("is_bulk"),
                category: row["category"] as? String, isAutoReply: (row["auto_reply"] as? Int64).map { $0 != 0 },
                asksReceipt: (row["asks_receipt"] as? String).map(Self.receiptAddresses), report: row["report"] as? String,
                isCopied: set("is_copied"), replyTo: Self.receiptAddresses(row["reply_to"] as? String ?? "")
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

    /// How many messages more a folder has than new numbers were given in it: over a session that gives them itself (Graph, EWS)
    /// mail moved in keeps the place its date or its old number gives it, behind mail read long ago, and more may have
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
        let place = try readingPlace(folderId: folderId)
        guard place.pagedTo > 0 else { return }
        let cached = Set(try db.query(sql: "SELECT uid FROM messages WHERE folder_id = ?;", bindings: [folderId])
            .compactMap { UInt32(exactly: $0["uid"] as? Int64 ?? -1) })
        if let since = [place.reachedMs, place.oldestMs].compactMap(\.self).min(),
           let missing = try await session.missingHeaders(folder: folderName, uidvalidity: uidvalidity, sinceMs: since, cached: cached.union(gone)) {
            try Task.checkCancellation()
            _ = try store(missing, folderId: folderId, backfilled: true)
            return
        }
        _ = try await fetchMissing(
            folderName: folderName, folderId: folderId, from: place.pagedTo, below: lowest, except: cached.union(gone),
            messages: .max, uids: Self.missingUIDs, backfilled: true
        )
    }

    /// The same where the folder is this device's own and can say what is in it (`ownNumbers`). Its numbers are those of the whole mailbox:
    /// new mail in another folder would hide from a count what was moved into this one.
    private func takeMissing(of own: [UInt32], folderName: String, folderId: String, below lowest: UInt32, gone: Set<UInt32>) async throws {
        let place = try readingPlace(folderId: folderId)
        guard place.pagedTo > 0 else { return }
        var missing = Set(own.filter { Int64($0) >= place.pagedTo && $0 < lowest }).subtracting(gone)
        guard !missing.isEmpty else { return }
        for row in try db.query(sql: "SELECT uid FROM messages WHERE folder_id = ?;", bindings: [folderId]) {
            if let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) { missing.remove(uid) }
        }
        let wanted = missing.sorted(by: >)
        for start in stride(from: 0, to: wanted.count, by: Self.confirmBatch) {
            let part = Array(wanted[start..<min(start + Self.confirmBatch, wanted.count)])
            _ = try store(try await session.fetchBatch(folder: folderName, uids: part), folderId: folderId, backfilled: true)
            try Task.checkCancellation()
        }
    }

    /// Asks once more, by its number, for mail of the folder that was refused before: what is due, but for `except`, or all of it
    /// with `always`. What was new when it was refused comes as new mail, the rest as old. `validity` is the folder's as it is known
    /// here, for one that is not being synced. Returns what is refused still.
    private func askForRefused(
        folderName: String, folderId: String, except: Set<UInt32> = [], always: Bool = false, validity: UInt32? = nil
    ) async throws -> Set<UInt32> {
        var due = try RefusedMail.due(folderID: folderId, always: always, db: db).filter { !except.contains($0.uid) }
        if !always { due = Array(due.prefix(RefusedMail.askLimit)) }
        var refused: Set<UInt32> = []
        for start in stride(from: 0, to: due.count, by: Self.confirmBatch) {
            let part = due[start..<min(start + Self.confirmBatch, due.count)], wanted = part.map(\.uid), new = Set(part.filter(\.isNew).map(\.uid))
            try RefusedMail.countTry(wanted, folderID: folderId, db: db)
            if start == 0, let validity, try await session.recentFolderState(name: folderName).uidvalidity != validity {
                // The server has counted anew, and the numbers stand for other mail. The next sync of the folder finds that out too.
                try RefusedMail.forgetAll(folderID: folderId, db: db)
                return []
            }
            let found = try await session.fetchBatch(folder: folderName, uids: wanted.sorted()).filter { wanted.contains($0.uid) }
            try Task.checkCancellation()
            _ = try store(found.filter { new.contains($0.uid) }, folderId: folderId)
            _ = try store(found.filter { !new.contains($0.uid) }, folderId: folderId, backfilled: true)
            // What the server does not name has left the folder.
            try RefusedMail.forget(wanted.filter { uid in !found.contains { $0.uid == uid } }, folderID: folderId, db: db)
            refused.formUnion(found.filter(\.isUnavailable).map(\.uid))
        }
        return refused
    }

    /// The same for a folder that is not being synced: the history fetch may have read its last page, and nobody opens it.
    public func askForRefused(folderName: String) async throws {
        guard let folder = try db.query(sql: """
            SELECT id, uidvalidity FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first, let folderId = folder["id"] as? String else { return }
        _ = try await askForRefused(folderName: folderName, folderId: folderId, validity: UInt32(exactly: folder["uidvalidity"] as? Int64 ?? 0) ?? 0)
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
                // Deleted in another app, it turns up in the Trash, and can go back to where it was.
                try MailOrigins.note(leaving: list, isDiscarded: true, db: db)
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
        // However often it was refused; and what still is, is not asked for again among the missing.
        let refused = try await askForRefused(folderName: folderName, folderId: folderId, always: true)
        if let lowest = window.min() {
            try await fillGaps(
                folderName: folderName, folderId: folderId, uidvalidity: summary.uidValidity, below: lowest, gone: refused.union(gone.keys)
            )
        }
        return CachedMailCheck(checked: result.checked, removed: gone.count)
    }

    /// Reads the headers of mail an earlier version cached without the columns that came later (category, automatic
    /// reply, report and request for a receipt, and with them the recipients and the reply headers), or whose subject or sender it could not read
    /// (`isBetter`). Every header read now fills them, so each row needs this once.
    private func completeOldRows(folderName: String, folderId: String) async throws {
        let bare = try db.query(sql: """
            SELECT uid FROM messages WHERE folder_id = ? AND (category IS NULL OR auto_reply IS NULL OR report IS NULL
                OR from_addr = '' OR instr(subject, char(65533)) > 0 OR instr(from_addr, char(65533)) > 0);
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
        /// The marks the person has set and the server had not been told of when it was asked: what it says of them is from before.
        let waiting: Set<Mark>
        let revision: Int64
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
        let rows = try cachedRows(folderId: folderId)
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
                guard let found = try await session.compareCache(
                    folder: folderName, uidvalidity: uidvalidity, with: Self.cached(part, of: rows)
                ) else {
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

    /// Writes the marks that changed on the server, and only those rows. True when there were any; one the person has changed here
    /// and the server has not been told of stays. `ifUntouched`: so does everything of a row that anybody has written since `rows`
    /// were read, for a caller that does not have the account to itself. The server may have been told in the meantime, and then
    /// nothing says any more that its answer is an old one.
    @discardableResult
    private func follow(_ found: CacheDifferencesDTO, rows: [UInt32: CachedRow], ifUntouched: Bool = false) throws -> Bool {
        let changes = [
            (found.read, "is_read = 1", Mark.read), (found.unread, "is_read = 0", .read), (found.starred, "is_starred = 1", .starred),
            (found.unstarred, "is_starred = 0", .starred), (found.answered, "is_answered = 1", nil),
        ].map { uids, value, mark in
            (rows: uids.compactMap { rows[$0] }.filter { row in mark.map { !row.waiting.contains($0) } ?? true }, value: value, mark: mark)
        }
        guard changes.contains(where: { !$0.rows.isEmpty }) else { return false }
        return try db.transaction {
            let touched = ifUntouched ? try rewritten(changes.flatMap { $0.rows }) : []
            var written: Int64 = 0
            for (rows, value, mark) in changes {
                let ids = rows.map(\.id).filter { !touched.contains($0) }
                guard !ids.isEmpty else { continue }
                try db.executeStatement(
                    sql: "UPDATE messages SET \(value), revision = revision + 1 WHERE id IN (SELECT value FROM json_each(?))"
                        + (mark.map { " AND NOT \(Self.isPending($0));" } ?? ";"),
                    bindings: [try Self.jsonList(ids)]
                )
                written += try db.query(sql: "SELECT changes() AS n;").first?["n"] as? Int64 ?? 0
            }
            return written > 0
        }
    }

    /// Those of the rows that were written since they were read.
    private func rewritten(_ rows: [CachedRow]) throws -> Set<String> {
        guard !rows.isEmpty else { return [] }
        let before = Dictionary(rows.map { ($0.id, $0.revision) }) { first, _ in first }
        return Set(try db.query(
            sql: "SELECT id, revision FROM messages WHERE id IN (SELECT value FROM json_each(?));", bindings: [try Self.jsonList(Array(before.keys))]
        ).compactMap { row in
            guard let id = row["id"] as? String, before[id] != (row["revision"] as? Int64) else { return nil }
            return id
        })
    }

    /// How many cached messages one look at the marks compares.
    public static let marksPart = 2_000

    /// What a look at the marks found: whether any changed, and the message below which the next one goes on; nil at the end.
    public struct MarksLook: Sendable, Hashable {
        public let changed: Bool
        public let next: UInt32?
    }

    /// Follows the read marks and stars of a folder's cached mail below `before`, one part of it, newest first. A sync reads the
    /// marks of the newest page alone, so mail read or starred on another device once it is older than that kept its old mark here.
    ///
    /// A few short commands (`compareCache`), or nothing: nil from a session that cannot ask that way, since reading the headers
    /// again would be the whole folder every time. Mail the server no longer has is left to the sync, which sees the count fall.
    ///
    /// It does not have the account to itself, so the person may set a mark while the answer is under way, and the server confirm it:
    /// what they did to a mail meanwhile stands, and the next look compares it again.
    public func followMarks(folderName: String, before: UInt32 = .max, limit: Int = marksPart) async throws -> MarksLook? {
        guard let folder = try db.query(sql: """
            SELECT id, uidvalidity FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first, let folderId = folder["id"] as? String,
            let validity = UInt32(exactly: folder["uidvalidity"] as? Int64 ?? 0), validity > 0 else { return MarksLook(changed: false, next: nil) }
        let rows = try cachedRows(folderId: folderId, below: Int64(before), limit: limit)
        guard !rows.isEmpty else { return MarksLook(changed: false, next: nil) }
        let uids = rows.keys.sorted(by: >)
        guard let found = try await session.compareCache(folder: folderName, uidvalidity: validity, with: Self.cached(uids, of: rows)) else { return nil }
        try Task.checkCancellation()
        return MarksLook(changed: try follow(found, rows: rows, ifUntouched: true), next: uids.count < limit ? nil : uids.last)
    }

    /// Mail of a folder that is unread here and was not among what the server has unread: read on another device meanwhile, or older than
    /// was asked for. No sync follows the marks of a folder nobody has open.
    private func followUnread(in folder: (id: String, validity: UInt32), named name: String, except found: Set<UInt32>) async throws {
        let rows = try cachedRows(folderId: folder.id, limit: Self.marksPart).filter { !$0.value.isRead && !found.contains($0.key) }
        guard !rows.isEmpty else { return }
        var uids = rows.keys.sorted(by: >), answer = CacheDifferencesDTO()
        if let compared = try await session.compareCache(folder: name, uidvalidity: folder.validity, with: Self.cached(uids, of: rows)) {
            answer = compared
        } else {
            uids = Array(uids.prefix(Self.confirmBatch))
            let headers = try await session.fetchBatch(folder: name, uids: uids)
            answer.read = headers.filter { $0.flags.contains("\\Seen") }.map(\.uid)
            answer.missing = Array(Set(uids).subtracting(headers.map(\.uid)))
        }
        try Task.checkCancellation()
        // What has left the folder is for a sync of it to take out, which sees to what hangs on it. Marked as read here, it would stand for
        // the same mail in the folder it went to, where it is unread.
        if !answer.missing.isEmpty { hasMailThatLeft = true }
        answer.missing = []
        _ = try follow(answer, rows: rows, ifUntouched: true)
    }

    private func cachedRows(folderId: String, below: Int64 = .max, limit: Int = .max) throws -> [UInt32: CachedRow] {
        var rows: [UInt32: CachedRow] = [:]
        for row in try db.query(
            sql: """
                SELECT id, uid, is_read, is_starred, is_answered, revision, \(Self.isPending(.read)) AS read_waits, \(Self.isPending(.starred)) AS starred_waits
                FROM messages WHERE folder_id = ? AND uid < ? ORDER BY uid DESC LIMIT ?;
                """, bindings: [folderId, below, Int64(limit)]
        ) {
            guard let id = row["id"] as? String, let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) else { continue }
            func set(_ column: String) -> Bool { (row[column] as? Int64 ?? 0) != 0 }
            rows[uid] = CachedRow(id: id, isRead: set("is_read"), isStarred: set("is_starred"), isAnswered: set("is_answered"),
                                  waiting: Set((set("read_waits") ? [.read] : []) + (set("starred_waits") ? [.starred] : [])),
                                  revision: row["revision"] as? Int64 ?? 0)
        }
        return rows
    }

    private static func cached(_ uids: [UInt32], of rows: [UInt32: CachedRow]) -> CachedMessagesDTO {
        CachedMessagesDTO(
            uids: uids, unread: uids.filter { rows[$0]?.isRead == false }, starred: uids.filter { rows[$0]?.isStarred == true },
            answered: uids.filter { rows[$0]?.isAnswered == true }
        )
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
    ///
    /// `isPageBack` is for the page read back from there, which is older whatever it holds. The newest page and what came between two
    /// syncs may hold mail moved in from another folder (`endOfReading`).
    private func extendPaging(to page: [MessageHeaderDTO], folderId: String, isPageBack: Bool = false) throws {
        guard !page.isEmpty else { return }
        if let oldest = isPageBack ? page.map(\.uid).min() : try endOfReading(in: page, folderId: folderId) {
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
        // What was found from before it is part of the list now. A page of Graph or Exchange leaves out mail that is here under a
        // higher number (`GraphMailSession.headers`), which found mail has once another page came between: there the date says it.
        try db.executeStatement(sql: """
            UPDATE messages SET is_found = 0 WHERE folder_id = ?1 AND is_found != 0
                AND (uid IN (SELECT value FROM json_each(?2)) OR received_at_ms >= ?3 AND EXISTS (
                    SELECT 1 FROM mail_accounts a WHERE a.id = messages.account_id AND a.receiving IN (\(Self.numberedByDate))));
            """, bindings: [folderId, String(decoding: try JSONEncoder().encode(page.map(\.uid)), as: UTF8.self), page.map(\.dateMs).min() ?? 0])
    }

    /// Of a page that is not one read back from the end, the message the folder is now read back to; nil when it reaches no further.
    ///
    /// Over IMAP that is the lowest number. A session that numbers by date gives mail moved in the lowest number yet, and it may be from
    /// yesterday: the next page back would begin there and pass over everything already here, and where that is more than such a page
    /// looks through (`GraphMailSession.scanLimit`) it came back empty, which says that the mailbox begins there, and no older mail was
    /// ever read. So only mail no newer than the message it is to stand for counts, to the whole second, as the page back asks.
    private func endOfReading(in page: [MessageHeaderDTO], folderId: String) throws -> UInt32? {
        let place = try readingPlace(folderId: folderId)
        guard place.isByDate else { return page.map(\.uid).min() }
        guard place.pagedTo > 0 else { return page.min { ($0.dateMs, $0.uid) < ($1.dateMs, $1.uid) }?.uid }
        // Its page was no newer than this.
        guard let stands = place.oldestMs ?? place.reachedMs else { return page.map(\.uid).min() }
        return page.filter { Int64($0.uid) < place.pagedTo && $0.dateMs <= Self.wholeSecond(stands) }.map(\.uid).min()
    }

    /// Puts back what earlier versions did by the lowest number alone. The message a folder was read back to is on its last page, so it
    /// cannot be newer than all of that page; one that is was moved in, and may be gone again. Then the last page is read once more, and
    /// what is older after it. Afterwards the place is on that page, so this happens once.
    private func mendPaging(folderId: String) throws {
        let place = try readingPlace(folderId: folderId)
        guard let oldest = place.oldestMs, let reached = place.reachedMs, oldest > Self.wholeSecond(reached),
              let last = try place.dates?.number(by: reached) else { return }
        try db.executeStatement(sql: "UPDATE folders SET history_start = 0, paged_to_uid = ? WHERE id = ?;", bindings: [last, folderId])
    }

    /// The end of the second a page back is asked for up to.
    private static func wholeSecond(_ ms: Int64) -> Int64 { (ms + 999) / 1000 * 1000 }

    private struct ReadingPlace {
        /// `folders.paged_to_uid`; 0 before the folder's first page.
        let pagedTo: Int64
        /// The newest date on the page that message was on (`history_reached_ms`).
        let reachedMs: Int64?
        /// The date of that message itself, where the numbers do not say how old a mail is, and what says it there.
        let oldestMs: Int64?
        let dates: ReceivedDates?
        let isWhole: Bool
        /// Whether the numbers of this folder say nothing of how old its mail is (`numberedByDate`).
        let isByDate: Bool
    }

    private func readingPlace(folderId: String) throws -> ReadingPlace {
        let folder = try db.query(sql: """
            SELECT f.paged_to_uid AS paged_to_uid, f.history_reached_ms AS reached, f.history_start AS is_whole, f.uidvalidity AS uidvalidity,
                   a.receiving AS receiving
            FROM folders f LEFT JOIN mail_accounts a ON a.id = f.account_id WHERE f.id = ?;
            """, bindings: [folderId]).first ?? [:]
        let pagedTo = folder["paged_to_uid"] as? Int64 ?? 0, reached = folder["reached"] as? Int64 ?? 0
        let receiving = folder["receiving"] as? String ?? ""
        let dates = try ReceivedDates(receiving: receiving, uidvalidity: folder["uidvalidity"] as? Int64 ?? 0, accountID: accountId.rawValue, db: db)
        return ReadingPlace(
            pagedTo: pagedTo, reachedMs: reached > 0 ? reached : nil, oldestMs: pagedTo > 0 ? try dates?.date(of: pagedTo) : nil, dates: dates,
            isWhole: folder["is_whole"] as? Int64 == 1, isByDate: ReceivedDates.Table(receiving: receiving) != nil
        )
    }

    /// The ways of receiving (`mail_accounts.receiving`) whose numbers do not say how old a mail is among those of its folder: what
    /// is come across out of turn, found or moved in, gets the lowest number yet.
    private static let numberedByDate = "'\(GraphMailSession.receiving)', '\(EWSMailSession.receiving)'"

    /// Whether mail is from before its folder was read back to, page by page. A search brings such mail in by itself, and an inbox's
    /// unread number would jump by whatever was found (`messages.is_found`).
    private func isBeyondReach(folderId: String) throws -> (MessageHeaderDTO) -> Bool {
        let place = try readingPlace(folderId: folderId)
        guard !place.isWhole else { return { _ in false } }
        guard place.pagedTo > 0 else { return { _ in true } }
        guard place.isByDate else { return { Int64($0.uid) < place.pagedTo } }
        // As for the gaps (`fillGaps`). What is newer than anything seen has a number from `firstUID` up.
        let since = [place.reachedMs, place.oldestMs].compactMap(\.self).min() ?? 0
        return { Int64($0.uid) < GraphMailSession.firstUID && $0.dateMs < since }
    }

    /// Fetches the page of headers just older than the last one read for this folder and returns how many the server
    /// sent: zero means the start of the mailbox, which the folder then records (`history_start`). A folder never
    /// synchronized gets its first page instead. `backfilled`: the history range fetches it in the background, and the
    /// new rows are marked so nothing treats them as mail that just arrived (AI notes).
    public func syncOlder(folderName: String, limit: Int = firstScreenLimit, backfilled: Bool = false) async throws -> Int {
        if let known = try folder(named: folderName) { try mendPaging(folderId: known.id) }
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
        try extendPaging(to: headers, folderId: folderId, isPageBack: true)
        if headers.isEmpty {
            try db.executeStatement(sql: "UPDATE folders SET history_start = 1 WHERE id = ?;", bindings: [folderId])
            try db.executeStatement(sql: "UPDATE messages SET is_found = 0 WHERE folder_id = ? AND is_found != 0;", bindings: [folderId])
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
        _ = try store(headers, folderId: target.id, isFound: isBeyondReach(folderId: target.id))
        return headers.filter { !shown.contains(Int64($0.uid)) }.count
    }

    /// The folder's row and UIDVALIDITY. A folder never synchronized gets its first page first, which brings them.
    private func knownFolder(_ folderName: String) async throws -> (id: String, validity: UInt32)? {
        if let known = try folder(named: folderName), known.validity > 0 { return known }
        _ = try await syncFolder(folderName: folderName, reported: false)
        return try folder(named: folderName).flatMap { $0.validity > 0 ? $0 : nil }
    }

    private func folder(named folderName: String) throws -> (id: String, validity: UInt32)? {
        try db.query(sql: """
            SELECT id, uidvalidity FROM folders WHERE profile_id = ? AND account_id = ? AND remote_folder = ?;
            """, bindings: [profileId.rawValue, accountId.rawValue, folderName]).first.flatMap { row in
            (row["id"] as? String).map { ($0, UInt32(exactly: row["uidvalidity"] as? Int64 ?? 0) ?? 0) }
        }
    }

    /// The same for a search, which looks through every folder of the mailbox: one never opened is asked where it stands and nothing
    /// more. Its first page would fill the device with mail nobody asked for, and take the time the search has. The folder counts as
    /// never read (`paged_to_uid` 0), so opening it later brings that page as ever.
    private func searchedFolder(_ folderName: String) async throws -> (id: String, validity: UInt32) {
        if let known = try folder(named: folderName), known.validity > 0 { return known }
        let validity = try await session.uidValidity(folder: folderName)
        try Task.checkCancellation()
        try db.executeStatement(sql: """
            INSERT INTO folders (id, profile_id, account_id, remote_folder, uidvalidity) VALUES (?, ?, ?, ?, ?)
            ON CONFLICT(account_id, remote_folder) DO UPDATE SET uidvalidity = excluded.uidvalidity WHERE uidvalidity = 0;
            """, bindings: [UUID().uuidString.lowercased(), profileId.rawValue, accountId.rawValue, folderName, Int64(validity)])
        guard let found = try folder(named: folderName) else { throw PlatformError(code: .resourceNotFound, message: "sync: the folder is gone") }
        return found
    }

    /// A look for unread mail (`searchServer`) found that mail cached of the folder is not there any more: it wants to be synced.
    public private(set) var hasMailThatLeft = false

    /// Asks the server to search one folder, caches what it finds like any other page, and returns the cached
    /// message ids, newest first.
    public func searchServer(folderName: String, for search: MailServerSearch, limit: Int) async throws -> [String] {
        var target = try await searchedFolder(folderName), headers: [MessageHeaderDTO]
        do {
            headers = try await session.search(folder: folderName, uidvalidity: target.validity, for: search, limit: limit)
        } catch let error as PlatformError where Self.cannotLookUp(error) && error.code != .capabilityNotAllowed {
            // The server has numbered the folder anew since it was read: read again, it has the new number.
            _ = try await syncFolder(folderName: folderName, reported: false)
            target = try await searchedFolder(folderName)
            headers = try await session.search(folder: folderName, uidvalidity: target.validity, for: search, limit: limit)
        }
        try Task.checkCancellation()
        _ = try store(headers, folderId: target.id, isFound: isBeyondReach(folderId: target.id))
        if search.unreadSince != nil {
            // The unread mail itself is here: a failure now is no reason to ask for it again.
            do { try await followUnread(in: target, named: folderName, except: Set(headers.map(\.uid))) } catch is CancellationError { throw CancellationError() } catch {}
        }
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
        } catch let error as PlatformError where Self.cannotLookUp(error) {
            _ = try await syncFolder(folderName: folderName, reported: false)
        }
    }

    /// What a look for several messages in a folder says of those that are not cached after it.
    public enum MessageLookup: Sendable {
        /// The server does not have them there.
        case complete
        /// Nothing certain: it found one whose header it did not hand over, which may be any of them.
        case partial
        /// Nothing about mail older than the newest page, which was read because the server cannot be asked so. A look for any others
        /// would read it again.
        case newestPage
    }

    /// The same for several messages, most of which may not be there: one question names them all, and nothing is read for those the
    /// server does not have.
    public func cacheMessages(folderName: String, messageIDs: [String]) async throws -> MessageLookup {
        guard !messageIDs.isEmpty, let target = try await knownFolder(folderName) else { return .complete }
        do {
            if let headers = try await session.find(folder: folderName, uidvalidity: target.validity, messageIDs: messageIDs) {
                try Task.checkCancellation()
                _ = try store(headers, folderId: target.id, isFound: isBeyondReach(folderId: target.id))
                return headers.contains(where: \.isUnavailable) ? .partial : .complete
            }
        } catch let error as PlatformError where Self.cannotLookUp(error) {}
        _ = try await syncFolder(folderName: folderName, reported: false)
        return .newestPage
    }

    /// A session without a lookup by Message-ID, or a folder the server has numbered anew.
    private static func cannotLookUp(_ error: PlatformError) -> Bool {
        error.code == .capabilityNotAllowed || error.code == .revisionConflict || error.message.contains("uidvalidity changed")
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

    /// The `asks_receipt` column: whom the mail asks to tell once it was read, one a line; empty when it does not ask.
    public nonisolated static func receiptColumn(_ addresses: [String]) -> String { addresses.joined(separator: "\n") }
    public nonisolated static func receiptAddresses(_ column: String) -> [String] { column.split(separator: "\n").map(String.init) }

    /// Whether a row of `messages` is known for a read receipt or a bounce. The body can say so where the header does not, and the header,
    /// read again at every sync, does not take it back; nor the category that goes with it.
    private nonisolated static let isReport = "COALESCE(report, '') != ''"

    /// How many of that column's addresses, from its beginning, were written to directly.
    nonisolated static func directRecipients(_ header: MessageHeaderDTO) -> Int64 {
        Int64(recipientsColumn(header.to).split(separator: ",").count)
    }

    /// Inserts headers not yet cached and refreshes the flags of those that are. A cached row keeps its preview and
    /// attachment flag, which the parsed body may already have corrected.
    ///
    /// A message this device has in a folder that is no more (`vanishedUse`) takes its row along: whatever hangs on the
    /// row, a to-do, a place in the person's own folders, an annotation, a mark not sent yet, stays with the message.
    ///
    /// `isFound` says of mail that is new here whether it came out of turn (`isBeyondReach`).
    private func store(
        _ remoteHeaders: [MessageHeaderDTO], folderId: String, backfilled: Bool = false, isFound: (MessageHeaderDTO) -> Bool = { _ in false }
    ) throws -> Int {
        try db.transaction {
            let added = try storeRows(remoteHeaders, folderId: folderId, backfilled: backfilled, isFound: isFound)
            try RefusedMail.tidy(folderID: folderId, db: db)
            return added
        }
    }

    /// Whether the server's text for a subject or a sender is better than the row's. An earlier version read plain GBK bytes as
    /// replacement characters, and lost the whole sender with such a name. That a title could not be read is no title.
    public static func isBetter(_ text: String, than stored: String) -> Bool {
        func lost(_ text: String) -> Int { text.unicodeScalars.count { $0 == "\u{FFFD}" } }
        let missing = ["", POP3MailSession.unreadTitle]
        return !missing.contains(text) && (missing.contains(stored) || lost(text) < lost(stored))
    }

    /// Gives a row the server's subject or sender where it is better. The search index hears of it from a trigger on the row.
    public static func correct(_ id: String, subject: String, from: String, stored: (subject: String, from: String), db: SQLiteDatabase) throws {
        if isBetter(from, than: stored.from) {
            try db.executeStatement(sql: "UPDATE messages SET from_addr = ? WHERE id = ?;", bindings: [from, id])
        }
        guard isBetter(subject, than: stored.subject) else { return }
        try db.executeStatement(sql: "UPDATE messages SET subject = ? WHERE id = ?;", bindings: [subject, id])
    }

    private func storeRows(
        _ remoteHeaders: [MessageHeaderDTO], folderId: String, backfilled: Bool = false, isFound: (MessageHeaderDTO) -> Bool = { _ in false }
    ) throws -> Int {
        var addedCount = 0
        let leftBehind = try leftBehind(folderId: folderId)
        let waiting = try leftBehind.map { try leftBehindRows(of: remoteHeaders, for: $0) } ?? [:]
        for hdr in remoteHeaders {
            // Mail the server does not hand over has nothing to cache, and what is cached of it stays.
            guard !hdr.isUnavailable else {
                try RefusedMail.note(hdr.uid, folderID: folderId, db: db)
                continue
            }
            var existing = try db.query(
                sql: "SELECT id, subject, from_addr FROM messages WHERE folder_id = ? AND uid = ?;",
                bindings: [folderId, Int64(hdr.uid)]
            )
            var isRead = hdr.flags.contains { $0.lowercased() == "\\seen" }
            var isStarred = hdr.flags.contains { $0.lowercased() == "\\flagged" }
            if existing.isEmpty, let leftBehind {
                if let id = waiting[hdr.uid] {
                    // The number can be that of an original which is here already, a POP3 download's: then the search index is to read
                    // that, and no trigger sees it come (`MailSearchIndex.State`).
                    try db.executeStatement(sql: """
                        UPDATE messages SET folder_id = ?, uid = ?, is_found = ?,
                            search_state = CASE WHEN search_state < 2 THEN MIN(search_state, 0) - 1 ELSE search_state END WHERE id = ?;
                        """, bindings: [folderId, Int64(hdr.uid), isFound(hdr), id])
                    existing = try db.query(sql: "SELECT id, subject, from_addr FROM messages WHERE id = ?;", bindings: [id])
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
            // Exchange's list says of an item that it is a report, and files nothing.
            let category = hdr.category ?? (hdr.report.map(\.isEmpty) == false ? "notification" : nil)
            let recipients = Self.recipientsColumn(hdr)
            if !existing.isEmpty {
                try db.executeStatement(sql: """
                    UPDATE messages SET \(Self.given(.read)), \(Self.given(.starred)), revision = revision + 1,
                        header_message_id = CASE WHEN header_message_id = '' THEN ? ELSE header_message_id END,
                        in_reply_to = CASE WHEN in_reply_to = '' THEN ? ELSE in_reply_to END,
                        to_me = CASE WHEN ? THEN ? ELSE to_me END,
                        is_answered = CASE WHEN ? THEN 1 ELSE is_answered END,
                        is_bulk = CASE WHEN ? THEN MAX(is_bulk, ?) ELSE ? END,
                        category = CASE WHEN \(Self.isReport) THEN category ELSE COALESCE(?, category) END,
                        auto_reply = COALESCE(?, auto_reply),
                        asks_receipt = COALESCE(asks_receipt, ?),
                        receipt_sent = MAX(receipt_sent, ?),
                        report = CASE WHEN \(Self.isReport) THEN report ELSE COALESCE(?, report) END,
                        recipients = CASE WHEN recipients = '' THEN ? ELSE recipients END,
                        to_count = CASE WHEN to_count = 0 THEN ? ELSE to_count END,
                        size_bytes = MAX(size_bytes, ?), is_copied = MAX(is_copied, ?),
                        reply_to = CASE WHEN reply_to = '' THEN ? ELSE reply_to END
                    WHERE folder_id = ? AND uid = ?;
                    """, bindings: [isRead, isStarred, hdr.messageId ?? "", hdr.inReplyTo ?? "", toMe != nil, toMe == true,
                                     hdr.isAnswered,
                                     // Graph and Exchange lists tell neither.
                                     hdr.category == nil, hdr.isBulk, hdr.isBulk, category as Any, hdr.isAutoReply as Any,
                                     hdr.asksReceipt.map(Self.receiptColumn) as Any, hdr.isReceiptSent, hdr.report as Any,
                                     recipients, Self.directRecipients(hdr), hdr.sizeBytes, hdr.isCopied, Self.receiptColumn(hdr.replyTo),
                                     folderId, Int64(hdr.uid)])
                if let row = existing.first, let id = row["id"] as? String, let subject = row["subject"] as? String, let from = row["from_addr"] as? String {
                    try Self.correct(id, subject: hdr.subject, from: hdr.from, stored: (subject, from), db: db)
                }
                continue
            }
            let msgId = UUID().uuidString.lowercased()
            let insertMsg = """
                INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, snippet, received_at_ms, is_read, is_starred, has_attachments,
                                      header_message_id, in_reply_to, to_me, is_answered, is_bulk, recipients, to_count, category, backfilled, auto_reply,
                                      asks_receipt, receipt_sent, report, is_found, size_bytes, is_copied, reply_to)
                VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
                    category as Any, backfilled, hdr.isAutoReply as Any, hdr.asksReceipt.map(Self.receiptColumn) as Any,
                    hdr.isReceiptSent, hdr.report as Any, isFound(hdr), hdr.sizeBytes, hdr.isCopied,
                    Self.receiptColumn(hdr.replyTo)
                ]
            )
            addedCount += 1
        }
        return addedCount
    }

    /// The marks a person sets, as `pending_flags` names them.
    private enum Mark: String { case read, starred }

    /// The mark the server gives (bound), for a statement that updates `messages`: not where the person has changed it here and the
    /// server has not been told yet. Its answer is from before that, and written it would show the old mark, and the old number of
    /// unread mail, until the change is put back on top.
    private static func given(_ mark: Mark) -> String {
        "is_\(mark.rawValue) = CASE WHEN \(isPending(mark)) THEN is_\(mark.rawValue) ELSE ? END"
    }

    private static func isPending(_ mark: Mark) -> String {
        "EXISTS (SELECT 1 FROM pending_flags p WHERE p.message_id = messages.id AND p.flag = '\(mark.rawValue)')"
    }

    /// A folder mail can be taken along to.
    private struct LeftBehind {
        let id: String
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
        return LeftBehind(id: folderId, folder: name, sameFolderOnly: ["trash", "junk"].contains(row["special_use"] as? String ?? "") || discards(name),
                          readBeforeMs: reached)
    }

    /// The rows that the mail of a page has in folders that are no more, by its number: found for all of it before the first takes its row,
    /// since mail under one Message-ID is told apart by how many there are (`row(of:among:beside:)`).
    private func leftBehindRows(of page: [MessageHeaderDTO], for target: LeftBehind) throws -> [UInt32: String] {
        var found: [UInt32: String] = [:]
        for (messageID, headers) in Dictionary(grouping: page.filter { !$0.isUnavailable }, by: { $0.messageId ?? "" }) where !messageID.isEmpty {
            let rows = try leftBehindRows(called: messageID, for: target)
            guard !rows.isEmpty else { continue }
            let here = try db.query(
                sql: "SELECT uid, subject, received_at_ms FROM messages WHERE folder_id = ? AND header_message_id = ?;", bindings: [target.id, messageID]
            ).map { ArrivedMail(uid: $0["uid"] as? Int64 ?? 0, subject: $0["subject"] as? String ?? "", receivedAtMs: $0["received_at_ms"] as? Int64 ?? 0) }
            let known = Set(here.map(\.uid)), listed = Set(headers.map { Int64($0.uid) })
            let all = here.filter { !listed.contains($0.uid) }
                + headers.map { ArrivedMail(uid: Int64($0.uid), subject: $0.subject, receivedAtMs: $0.arrivalMs) }
            let taking = headers.filter { !known.contains(Int64($0.uid)) }.compactMap { header in
                Self.row(of: header, among: rows, beside: all.filter { $0.uid != Int64(header.uid) }).map { (uid: header.uid, id: $0.id) }
            }
            // One that two would take is neither's.
            for (id, takers) in Dictionary(grouping: taking, by: \.id) where Set(takers.map(\.uid)).count == 1 { found[takers[0].uid] = id }
        }
        return found
    }

    /// The rows with this Message-ID in folders that are no more. One that was in a folder of this name goes before another; of those the
    /// inbox's for the inbox and another's for any other, since mail to oneself is in Sent as well, which two ways into a mailbox name
    /// differently.
    private func leftBehindRows(called messageID: String, for target: LeftBehind) throws -> [WaitingRow] {
        func isInbox(_ name: String) -> Bool { name.caseInsensitiveCompare("INBOX") == .orderedSame }
        return try db.query(sql: """
            SELECT m.id AS id, m.uid AS uid, m.subject AS subject, m.from_addr AS from_addr, m.received_at_ms AS received_at_ms,
                   f.remote_folder AS remote_folder, f.history_reached_ms AS reached
            FROM messages m JOIN folders f ON f.id = m.folder_id
            WHERE m.header_message_id = ? AND m.account_id = ? AND f.special_use = ? ORDER BY m.uid DESC;
            """, bindings: [messageID, accountId.rawValue, Self.vanishedUse]).compactMap { row in
            let hidden = row["remote_folder"] as? String ?? "", name = LeftBehindFolder.formerName(hidden), folder = name ?? hidden
            let place = folder == target.folder ? 0 : isInbox(folder) == isInbox(target.folder) ? 1 : 2
            guard place == 0 || !target.sameFolderOnly else { return nil }
            // Only `leaveFolders` gives a hidden folder of that name how far back it was read (`LeftBehindFolder.inboxIsShorter`).
            return WaitingRow(id: row["id"] as? String ?? "", uid: row["uid"] as? Int64 ?? 0, folder: folder, place: place,
                              subject: row["subject"] as? String ?? "", from: row["from_addr"] as? String ?? "",
                              receivedAtMs: row["received_at_ms"] as? Int64 ?? 0, isFromOtherWay: name != nil && (row["reached"] as? Int64 ?? 0) > 0)
        }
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
