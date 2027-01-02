import Foundation
import Testing
import NexusCore
import NexusPersistence
@testable import NexusMailEngine

/// An IMAP folder whose server compares a cache by UID, and a record of what it was asked.
private actor ComparingSession: MailEngineSession {
    struct Marks { var read = true, starred = false, answered = false }

    private var messages: [UInt32: Marks]
    private let next: UInt32
    /// How many cached messages each comparison named, and the UIDs of each fetch of headers.
    private(set) var compared: [Int] = []
    private(set) var fetched: [[UInt32]] = []
    /// What the server's lists leave out although it has it.
    private var leftOut: Set<UInt32> = []
    private var refusesToCompare = false
    /// The comparison, or the fetch, that fails, counted from now.
    private var failingComparison: Int?
    private var failingFetch: Int?
    private var duringFetch: (@Sendable () throws -> Void)?
    private var duringComparison: (@Sendable () throws -> Void)?

    init(count: UInt32) {
        messages = Dictionary(uniqueKeysWithValues: (1...count).map { ($0, Marks()) })
        next = count + 1
    }

    func remove(_ uids: Set<UInt32>) { uids.forEach { messages[$0] = nil } }
    func change(_ uids: Set<UInt32>, _ change: @Sendable (inout Marks) -> Void) { uids.forEach { change(&messages[$0]!) } }
    func leaveOut(_ uids: Set<UInt32>) { leftOut = uids }
    func refuseToCompare() { refusesToCompare = true }
    func failComparison(_ number: Int?) { failingComparison = number.map { compared.count + $0 } }
    func failFetch(_ number: Int?) { failingFetch = number.map { fetched.count + $0 } }
    func duringNextFetch(_ act: @escaping @Sendable () throws -> Void) { duringFetch = act }
    /// Done once the server has its answer, and before that is here.
    func duringNextComparison(_ act: @escaping @Sendable () throws -> Void) { duringComparison = act }
    func clear() { (compared, fetched) = ([], []) }

    private func header(_ uid: UInt32) -> MessageHeaderDTO {
        let marks = messages[uid]!
        return MessageHeaderDTO(
            uid: uid, messageId: "<\(uid)@x>", from: "s@example.test", subject: "Mail \(uid)", dateMs: Int64(uid) * 1000,
            flags: (marks.read ? ["\\Seen"] : []) + (marks.starred ? ["\\Flagged"] : []) + (marks.answered ? ["\\Answered"] : []),
            to: ["me@example.test"], category: "", isAutoReply: false, asksReceipt: [], report: ""
        )
    }
    func listFolders() async throws -> [FolderDTO] { [FolderDTO(name: "INBOX")] }
    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) { (42, next) }
    func folderState(name: String) async throws -> FolderStateDTO {
        FolderStateDTO(uidvalidity: 42, uidnext: next, messages: UInt32(messages.count))
    }
    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] {
        messages.keys.sorted().suffix(limit).map(header)
    }
    func fetchBatch(folder: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] {
        fetched.append(uids)
        if fetched.count == failingFetch { throw URLError(.timedOut) }
        try duringFetch?()
        duringFetch = nil
        return uids.filter { messages[$0] != nil }.map(header)
    }
    func compareCache(folder: String, uidvalidity: UInt32, with cached: CachedMessagesDTO) async throws -> CacheDifferencesDTO? {
        if refusesToCompare { return nil }
        #expect(uidvalidity == 42 && cached.uids.count <= SyncCoordinator.compareBatch)
        compared.append(cached.uids.count)
        if compared.count == failingComparison { throw URLError(.timedOut) }
        let unread = Set(cached.unread), starred = Set(cached.starred), answered = Set(cached.answered)
        var found = CacheDifferencesDTO()
        for uid in cached.uids {
            guard let marks = messages[uid], !leftOut.contains(uid) else { found.missing.append(uid); continue }
            if marks.read, unread.contains(uid) { found.read.append(uid) }
            if !marks.read, !unread.contains(uid) { found.unread.append(uid) }
            if marks.starred, !starred.contains(uid) { found.starred.append(uid) }
            if !marks.starred, starred.contains(uid) { found.unstarred.append(uid) }
            if marks.answered, !answered.contains(uid) { found.answered.append(uid) }
        }
        try duringComparison?()
        duringComparison = nil
        return found
    }
    func search(folder: String, uidvalidity: UInt32, for search: MailServerSearch, limit: Int) async throws -> [MessageHeaderDTO] {
        messages.filter { !$0.value.read || !search.isUnread }.keys.sorted().suffix(limit).map(header)
    }
    func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO { throw CancellationError() }
    func startIdle(folder: String) async throws {}
    func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool { false }
    func stopIdle() async throws {}
    func disconnect() async throws {}
}

/// The cache of a folder compared with the server by UID, without reading headers again.
struct CacheComparisonTests {
    private struct Fixture {
        let db: SQLiteDatabase
        let session: ComparingSession
        let sync: SyncCoordinator

        /// A folder of `count` messages, all of them cached, whose last sync is recorded.
        init(_ count: UInt32) async throws {
            db = try SQLiteDatabase(path: ":memory:")
            try MigrationRunner.apply(db: db)
            session = ComparingSession(count: count)
            let profile = ProfileID(), account = AccountID()
            try db.executeStatement(
                sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue]
            )
            try db.executeStatement(
                sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'ref', 'healthy');",
                bindings: [account.rawValue, profile.rawValue]
            )
            sync = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
            _ = try await sync.syncFolder(folderName: "INBOX")
            guard count > 50 else { return }
            let folder = try #require(db.query(sql: "SELECT id FROM folders;").first?["id"] as? String)
            try db.executeStatement(sql: """
                WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
                INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, is_read, category, auto_reply, asks_receipt, report)
                SELECT 'm' || i, ?, ?, ?, i, 's@example.test', 'Mail ' || i, i * 1000, 1, '', 0, '', '' FROM n;
                """, bindings: [Int64(count) - 50, profile.rawValue, account.rawValue, folder])
            await session.clear()
        }

        func cached(_ condition: String = "1") throws -> [Int64] {
            try db.query(sql: "SELECT uid FROM messages WHERE \(condition) ORDER BY uid;").compactMap { $0["uid"] as? Int64 }
        }
        func count(_ table: String) throws -> Int64? { try db.query(sql: "SELECT COUNT(*) AS n FROM \(table);").first?["n"] as? Int64 }
    }

    /// "重新同步" on a server that compares by number reads no headers but those of mail an earlier version could not read.
    @Test func garbledRowsAreReadAgainByACheckOfTheCache() async throws {
        let f = try await Fixture(600)
        try f.db.execute(sql: "UPDATE messages SET subject = 'a' || char(65533) WHERE uid = 7; UPDATE messages SET from_addr = '' WHERE uid = 9;")
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(await f.session.fetched == [[7, 9]])
        #expect(try f.cached("subject = 'Mail ' || uid AND from_addr = 's@example.test'").count == 600)
    }

    /// A folder nobody has open is asked for its unread mail: what was read on another device meanwhile is read here as well, however old.
    @Test func whatIsNoLongerUnreadFollowsALookForUnreadMail() async throws {
        let f = try await Fixture(600)
        await f.session.change([3, 598, 599]) { $0.read = false }
        try f.db.execute(sql: "UPDATE messages SET is_read = 0 WHERE uid IN (3, 5, 400);")
        let search = MailServerSearch(words: "", after: Date(timeIntervalSince1970: 0), isUnread: true)
        #expect(try await f.sync.searchServer(folderName: "INBOX", for: search, limit: 100).count == 3)
        #expect(try f.cached("is_read = 0") == [3, 598, 599])
        #expect(await f.session.compared == [2], "only those the server did not name")
        // Nothing of the kind after a search for words.
        try f.db.execute(sql: "UPDATE messages SET is_read = 0 WHERE uid = 5;")
        _ = try await f.sync.searchServer(folderName: "INBOX", for: MailServerSearch(words: "x", after: Date(timeIntervalSince1970: 0), isUnread: true), limit: 100)
        #expect(await f.session.compared == [2])
    }

    /// Moved to another folder, it is unread there: marked as read here it would hide that one.
    @Test func whatHasLeftIsNotTakenForRead() async throws {
        let f = try await Fixture(600)
        await f.session.change([3, 598]) { $0.read = false }
        await f.session.remove([3])
        try f.db.execute(sql: "UPDATE messages SET is_read = 0 WHERE uid IN (3, 5);")
        let search = MailServerSearch(words: "", after: Date(timeIntervalSince1970: 0), isUnread: true)
        _ = try await f.sync.searchServer(folderName: "INBOX", for: search, limit: 100)
        #expect(try f.cached("is_read = 0") == [3, 598])
        #expect(await f.sync.hasMailThatLeft)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [3])
    }

    /// One message archived elsewhere among 600: the list is compared once and that message alone is asked for by
    /// itself. No header is read again. The next sync asks nothing.
    @Test func mailRemovedBelowThePageIsFoundByUIDsAlone() async throws {
        let f = try await Fixture(600)
        await f.session.remove([7])
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(summary.removedUIDs == [7])
        #expect(try f.cached().count == 599 && f.cached("uid = 7").isEmpty)
        #expect(await f.session.compared == [600])
        #expect(await f.session.fetched == [[7]])
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs.isEmpty)
        #expect(await f.session.compared.count == 1)
    }

    /// A list without the newest page, which was read a moment before, is not believed: nothing leaves the cache and
    /// nothing more is asked. What it says of marks has an evidence of its own and is followed.
    @Test func aListWithoutTheNewestPageRemovesNothing() async throws {
        let f = try await Fixture(600)
        await f.session.remove([7])
        await f.session.change([20]) { $0.read = false }
        await f.session.leaveOut(Set(1...10).union([590]))
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs.isEmpty)
        #expect(try f.cached().count == 600)
        #expect(await f.session.fetched.isEmpty)
        #expect(try f.cached("is_read = 0") == [20])
    }

    /// A list may leave out mail the server has. Each message it leaves out is asked for by itself, and only one that does
    /// not come back then either is taken out. When that question fails, nothing goes and the next sync checks again.
    @Test func mailAListLeavesOutStaysUntilASecondAnswerAgrees() async throws {
        let f = try await Fixture(600)
        await f.session.remove([7])
        await f.session.leaveOut([5, 6, 300])
        await f.session.failFetch(1)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs.isEmpty)
        #expect(try f.cached().count == 600)
        await f.session.failFetch(nil)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [7])
        #expect(try f.cached().count == 599)
        #expect(await f.session.fetched == [[5, 6, 7, 300], [5, 6, 7, 300]])
    }

    /// The person archives a message of the newest page while the sync is at work. The rest of the page still tells
    /// whether the server's list is complete, and the older message that left elsewhere is found.
    @Test func archivingDuringTheSyncDoesNotSpoilTheCheck() async throws {
        let f = try await Fixture(600)
        await f.session.remove([7, 590])
        let db = f.db
        await f.session.duringNextFetch { try db.executeStatement(sql: "DELETE FROM messages WHERE uid = 580;", bindings: []) }
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [7, 590])
        #expect(try f.cached("uid IN (7, 580, 590)").isEmpty)
        #expect(await f.session.compared == [598])
    }

    /// 30,000 cached messages: three comparisons, and only the rows whose marks changed are written. A reply sent from
    /// here is not known to the server and keeps its mark.
    @Test func marksFollowTheServerAndOnlyChangedRowsAreWritten() async throws {
        let f = try await Fixture(30_000)
        try f.db.execute(sql: """
            UPDATE messages SET is_read = 0 WHERE uid IN (3, 15000, 29999);
            UPDATE messages SET is_starred = 1 WHERE uid IN (4, 16000);
            UPDATE messages SET is_answered = 1 WHERE uid = 8;
            UPDATE messages SET revision = 1;
            """)
        await f.session.change([29_999]) { $0.read = false }
        await f.session.change([10, 20_000]) { $0.read = false }
        await f.session.change([16_000, 25_000]) { $0.starred = true }
        await f.session.change([9]) { $0.answered = true }
        await f.session.remove([1, 12_345])
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(summary.removedUIDs == [1, 12_345])
        #expect(await f.session.compared == [10_000, 10_000, 10_000])
        #expect(await f.session.fetched == [[12_345], [1]])
        #expect(try f.cached("is_read = 0") == [10, 20_000, 29_999])
        #expect(try f.cached("is_starred = 1") == [16_000, 25_000])
        #expect(try f.cached("is_answered = 1") == [8, 9])
        // The newest page is refreshed by every sync; below it, seven rows changed.
        #expect(try f.cached("revision > 1 AND uid <= 29950") == [3, 4, 9, 10, 15_000, 20_000, 25_000])
        #expect(try f.count("messages") == 29_998)
    }

    /// Cut short on a slow line, a check keeps the parts that were answered, newest first; the position is not recorded,
    /// so the next sync does the rest.
    @Test func aCheckCutShortKeepsWhatWasAnswered() async throws {
        let f = try await Fixture(25_000)
        await f.session.remove([24_000, 100])
        await f.session.failComparison(2)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [24_000])
        #expect(try f.cached("uid IN (100, 24000)") == [100])
        await f.session.failComparison(nil)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [100])
        #expect(try f.cached("uid IN (100, 24000)").isEmpty)
        #expect(await f.session.compared == [10_000, 10_000, 10_000, 10_000, 4_999])
    }

    /// A lot was deleted elsewhere, and the line fails while that is being confirmed: what was confirmed is gone and told,
    /// and only the rest is asked for the next time.
    @Test func whatWasConfirmedBeforeAFailureIsGone() async throws {
        let f = try await Fixture(600)
        await f.session.remove(Set(1...300))
        await f.session.failFetch(2)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == Set(1...200))
        #expect(try f.cached().count == 400)
        await f.session.failFetch(nil)
        await f.session.clear()
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == Set(201...300))
        #expect(await f.session.compared == [400])
        #expect(await f.session.fetched == [Array(201...300)])
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs.isEmpty)
        #expect(await f.session.compared == [400])
    }

    /// The 12,000 newest messages were deleted elsewhere, and the line failed before that was confirmed: the newest page
    /// is old mail now, with more cached above it than one comparison takes. It still comes first.
    @Test func theNewestPageComesFirstHoweverMuchIsCachedAboveIt() async throws {
        let f = try await Fixture(12_600)
        await f.session.remove(Set(601...12_600))
        await f.session.failFetch(1)
        let first = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(first.removedUIDs == Set(601...12_600))
        #expect(await f.session.compared == [10_000, 2_600])
        #expect(try f.cached() == Array(1...600))
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs.isEmpty)
    }

    /// A server that refuses such a search, or a session without one, has its headers read as before: 200 at a time,
    /// newest first, each kept as it comes.
    @Test func aSessionThatCannotCompareReadsTheHeaders() async throws {
        let f = try await Fixture(600)
        await f.session.refuseToCompare()
        await f.session.remove([7])
        await f.session.change([500, 8]) { $0.starred = true }
        await f.session.failFetch(2)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs.isEmpty)
        #expect(try f.cached("is_starred = 1") == [500])
        await f.session.failFetch(nil)
        await f.session.clear()
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [7])
        #expect(try f.cached("is_starred = 1") == [8, 500])
        #expect(await f.session.fetched.map(\.count) == [200, 200, 200])
        #expect(await f.session.fetched.first == Array((401...600).reversed()))
    }

    /// "重新同步" compares by UID too. Mail an earlier version cached without its category or recipients has its header
    /// read for them, once.
    @Test func aThoroughCheckCompletesOldRowsOnce() async throws {
        let f = try await Fixture(600)
        try f.db.execute(sql: """
            UPDATE messages SET category = NULL WHERE uid BETWEEN 11 AND 260;
            UPDATE messages SET auto_reply = NULL WHERE uid = 300;
            UPDATE messages SET (asks_receipt, report) = (NULL, NULL) WHERE uid IN (301, 302);
            """)
        await f.session.remove([20])
        await f.session.change([30, 400]) { $0.read = false }
        let check = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(check == SyncCoordinator.CachedMailCheck(checked: 600, removed: 1))
        #expect(try f.cached("is_read = 0") == [30, 400])
        #expect(try f.cached("category IS NULL OR auto_reply IS NULL OR asks_receipt IS NULL OR report IS NULL").isEmpty)
        #expect(try f.cached("recipients = ',me@example.test,'").count == 50 + 252)
        #expect(await f.session.fetched.map(\.count) == [1, 200, 52])
        await f.session.clear()
        #expect(try await f.sync.checkCachedMail(folderName: "INBOX") == SyncCoordinator.CachedMailCheck(checked: 599, removed: 0))
        #expect(await f.session.fetched.isEmpty)
    }

    /// The words the bridge and the app exchange: `TestCompareCacheTellsWhatChanged` pins the same answer.
    @Test func theBridgesAnswerIsReadAsItWritesIt() throws {
        let answer = #"{"missing":[6],"read":[1],"unread":[4,7],"starred":[4,8],"unstarred":[1],"answered":[5]}"#
        #expect(try JSONDecoder().decode(CacheDifferencesDTO.self, from: Data(answer.utf8))
            == CacheDifferencesDTO(missing: [6], read: [1], unread: [4, 7], starred: [4, 8], unstarred: [1], answered: [5]))
        let encoder = JSONEncoder()
        encoder.outputFormatting = .sortedKeys
        let request = try encoder.encode(CachedMessagesDTO(uids: [4_294_967_295, 1], unread: [1]))
        #expect(String(decoding: request, as: UTF8.self) == #"{"answered":[],"starred":[],"uids":[4294967295,1],"unread":[1]}"#)
    }

    /// "全部标为已读" on the phone: a sync reads the marks of the newest page alone. The look at the rest goes part by part, reads no
    /// header, takes nothing out and leaves a change alone that the server has not been told yet.
    @Test func marksOfOlderMailFollowAPartAtATime() async throws {
        let f = try await Fixture(600)
        try f.db.execute(sql: """
            UPDATE messages SET is_read = 0 WHERE uid IN (3, 200, 590);
            INSERT INTO pending_flags(message_id,flag,value,previous,created_at_ms) SELECT id, 'read', 1, 0, 1 FROM messages WHERE uid = 20;
            """)
        await f.session.change([20]) { $0.read = false }
        await f.session.change([30, 400]) { $0.starred = true }
        await f.session.remove([7])
        let first = try #require(try await f.sync.followMarks(folderName: "INBOX", limit: 250))
        #expect(first.changed && first.next == 351)
        #expect(try f.cached("is_read = 0") == [3, 200] && f.cached("is_starred = 1") == [400])
        let second = try #require(try await f.sync.followMarks(folderName: "INBOX", before: 351, limit: 250))
        #expect(second.changed && second.next == 101)
        let last = try #require(try await f.sync.followMarks(folderName: "INBOX", before: 101, limit: 250))
        #expect(last.changed && last.next == nil)
        #expect(try f.cached("is_read = 0").isEmpty && f.cached("is_starred = 1") == [30, 400])
        #expect(try f.cached().count == 600)
        #expect(await f.session.compared == [250, 250, 100])
        #expect(await f.session.fetched.isEmpty)
        #expect(try await f.sync.followMarks(folderName: "INBOX")?.changed == false)
    }

    enum Tap: CaseIterable { case beforeTheQuestion, afterIt }

    /// The person sets a mark, and the server confirms it, while its answer from before that is under way: nothing is pending any more, and
    /// the answer took the mark away again.
    @Test(arguments: [("read", "is_read"), ("starred", "is_starred")], Tap.allCases)
    func aMarkConfirmedDuringTheLookStands(mark: (flag: String, column: String), tap: Tap) async throws {
        let f = try await Fixture(60)
        await f.session.change([5, 6]) { ($0.read, $0.starred) = (false, false) }
        try f.db.execute(sql: "UPDATE messages SET \(mark.column) = 1 WHERE uid IN (5, 6);")
        let pending = """
            INSERT INTO pending_flags(message_id, flag, value, previous, created_at_ms) SELECT id, '\(mark.flag)', 1, 0, 1 FROM messages WHERE uid = 5;
            """
        if tap == .beforeTheQuestion { try f.db.execute(sql: pending) }
        let db = f.db
        await f.session.duringNextComparison {
            // A star is confirmed without its row being written once more (`PersonalMailStore.sendStar`).
            if tap == .afterIt { try db.execute(sql: pending + "UPDATE messages SET \(mark.column) = 1, revision = revision + 1 WHERE uid = 5;") }
            try db.execute(sql: "DELETE FROM pending_flags;")
        }
        #expect(try await f.sync.followMarks(folderName: "INBOX")?.changed == true)
        // The other mail, which nobody touched, follows.
        #expect(try f.cached("uid IN (5, 6) AND \(mark.column) = 1") == [5])
    }

    /// Sent is read when nobody looks at it, and an action waits meanwhile. What has left there is looked for when somebody opens it.
    @Test func whatHasLeftCanBeLookedForLater() async throws {
        let f = try await Fixture(600)
        await f.session.remove([7, 9])
        for _ in 0..<2 {
            #expect(try await f.sync.syncFolder(folderName: "INBOX", leavesRemovals: true).removedUIDs.isEmpty)
        }
        #expect(await f.session.compared.isEmpty)
        #expect(try f.cached().count == 600)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").removedUIDs == [7, 9])
        #expect(await f.session.compared == [600])
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(await f.session.compared == [600])
    }

    /// Asked every quarter of an hour, a server that cannot compare would have every header read again.
    @Test func marksAreNotReadByHeaders() async throws {
        let f = try await Fixture(600)
        await f.session.refuseToCompare()
        #expect(try await f.sync.followMarks(folderName: "INBOX") == nil)
        #expect(await f.session.fetched.isEmpty)
    }
}
