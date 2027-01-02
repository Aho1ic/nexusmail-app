import Foundation
import Testing
import NexusCore
import NexusPersistence
@testable import NexusMailEngine

/// An IMAP folder: messages under growing UIDs, some of which have left again. `failsAt` fails that request for UIDs.
private actor GrowingSession: MailEngineSession {
    private var uids: [UInt32] = []
    private var next: UInt32 = 1
    private var validity: UInt32 = 42
    private(set) var asked: [[UInt32]] = []
    private(set) var pages = 0
    private var failsAt: Int?
    /// The most messages one request gets before it times out.
    private var slowAbove = Int.max
    private var tellsNext = true
    private var pageFails = false
    /// How often the newest page was read.
    private(set) var newestPages = 0
    /// Message-IDs other than a message's own: another message's, or none.
    private var messageIDs: [UInt32: String?] = [:]
    nonisolated let pollSeconds: Int?
    init(pollSeconds: Int? = nil) { self.pollSeconds = pollSeconds }
    func name(_ uid: UInt32, _ messageID: String?) { messageIDs[uid] = messageID }

    func deliver(_ count: Int, thenGone: Set<UInt32> = []) {
        for _ in 0..<count {
            if !thenGone.contains(next) { uids.append(next) }
            next += 1
        }
    }
    func renumber(from first: UInt32) {
        validity += 1
        uids = uids.indices.map { first + UInt32($0) }
        next = first + UInt32(uids.count)
    }
    func fail(atRequest request: Int?) { failsAt = request.map { asked.count + $0 } }
    /// That request waits until whoever asked is called off.
    private var stallsAt: Int?
    func stall(atRequest request: Int) { stallsAt = asked.count + request }
    func failPages(_ value: Bool) { pageFails = value }
    func timeOut(above count: Int) { slowAbove = count }
    func leaveOutNext() { tellsNext = false }
    /// Messages the server has and does not hand over.
    private var withheld: Set<UInt32> = []
    func withhold(_ uids: Set<UInt32>) { withheld = uids }
    func expunge(_ gone: Set<UInt32>) { uids.removeAll { gone.contains($0) } }
    /// Senders and subjects other than a message's own.
    private var texts: [UInt32: (from: String, subject: String)] = [:]
    func write(_ uid: UInt32, from: String, subject: String) { texts[uid] = (from, subject) }
    func clear() { asked = [] }

    private func header(_ uid: UInt32) -> MessageHeaderDTO {
        if withheld.contains(uid) { return MessageHeaderDTO(uid: uid, from: "", subject: "", dateMs: 0, isUnavailable: true) }
        return MessageHeaderDTO(uid: uid, messageId: messageIDs[uid] ?? "<\(uid)@x>", from: texts[uid]?.from ?? "s@example.test",
                                subject: texts[uid]?.subject ?? "Mail \(uid)", dateMs: Int64(uid) * 1000)
    }
    func listFolders() async throws -> [FolderDTO] { [FolderDTO(name: "INBOX")] }
    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) { (validity, next) }
    func folderState(name: String) async throws -> FolderStateDTO {
        FolderStateDTO(uidvalidity: validity, uidnext: tellsNext ? next : 0, messages: UInt32(uids.count))
    }
    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] {
        newestPages += 1
        if pageFails { throw URLError(.timedOut) }
        return uids.suffix(limit).map(header)
    }
    func headers(folder: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        pages += 1
        return uids.filter { $0 < uid }.suffix(limit).map(header)
    }
    func fetchBatch(folder: String, uids wanted: [UInt32]) async throws -> [MessageHeaderDTO] {
        asked.append(wanted)
        if asked.count == failsAt { throw URLError(.timedOut) }
        if asked.count == stallsAt { try await Task.sleep(for: .seconds(60)) }
        let wanted = Set(wanted)
        let found = uids.filter(wanted.contains)
        if found.count > slowAbove { throw URLError(.timedOut) }
        return found.map(header)
    }
    func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO { throw CancellationError() }
    func startIdle(folder: String) async throws {}
    func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool { false }
    func stopIdle() async throws {}
    func disconnect() async throws {}
}

/// More mail than one page came between two syncs.
struct SyncCatchUpTests {
    private struct Fixture {
        let db: SQLiteDatabase
        let session: GrowingSession
        let sync: SyncCoordinator
        let account = AccountID()
        init(pollSeconds: Int? = nil) throws {
            session = GrowingSession(pollSeconds: pollSeconds)
            db = try SQLiteDatabase(path: ":memory:")
            try MigrationRunner.apply(db: db)
            let profile = ProfileID()
            try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
            try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
            sync = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        }
        func cached(_ condition: String = "1") throws -> [Int64] {
            try db.query(sql: "SELECT uid FROM messages WHERE \(condition) ORDER BY uid;").compactMap { $0["uid"] as? Int64 }
        }
    }

    private func uids(_ summary: SyncSummary, above mark: UInt32 = 0) -> [UInt32] { summary.headers.map(\.uid).filter { $0 > mark }.sorted() }

    @Test func allThatCameSinceTheLastSyncIsCachedAndReported() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(try f.cached().count == 50)
        await f.session.deliver(120)
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(summary.messagesAdded == 120)
        #expect(uids(summary, above: 60) == Array(61...180))
        #expect(try f.cached() == Array(11...180))
        // Only what is missing was asked for, and no older mail came with it.
        #expect(await f.session.asked == [Array((81...130).reversed()), Array((61...80).reversed())])
        #expect(await f.session.pages == 0)
        let third = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(third.messagesAdded == 0 && third.headers.count == 50)
        #expect(await f.session.asked.count == 2)
    }

    /// A folder that had no mail at the last sync, and mail that left again before this one.
    @Test func numbersWithoutMailEndTheCatchUpToo() async throws {
        let f = try Fixture()
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(700, thenGone: Set(100...640))
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(summary) == Array(1...99) + Array(641...700))
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(try f.cached().count == 159)
        // "Load older" goes on below all of it.
        #expect(try await f.sync.syncOlder(folderName: "INBOX") == 0)
    }

    /// The server has it and does not hand it over: the rest of the page comes, nothing blank is cached or announced, and
    /// what was cached of the message before is not taken for deleted.
    @Test func aMessageTheServerWithholdsStopsNothingAndIsNotTakenForGone() async throws {
        let f = try Fixture()
        await f.session.deliver(20)
        await f.session.withhold([13])
        let first = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(first) == Array(1...12) + Array(14...20) && first.unavailableUIDs == [13])
        #expect(try f.cached().count == 19)
        await f.session.deliver(5)
        await f.session.withhold([13, 18])
        let second = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(second, above: 20) == Array(21...25) && second.removedUIDs.isEmpty && second.unavailableUIDs == [13, 18])
        #expect(try f.cached("subject = 'Mail 18'") == [18])
        #expect(try f.cached().count == 24)
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(try f.cached().count == 24)
        await f.session.withhold([])
        let third = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(third.unavailableUIDs.isEmpty)
        #expect(try f.cached() == Array(1...25))
    }

    // MARK: Refused mail

    /// Everything refused is asked for by the next sync.
    private func letWaitsPass(_ f: Fixture) throws { try f.db.execute(sql: "UPDATE refused_messages SET ask_at_ms = 0 WHERE ask_at_ms IS NOT NULL;") }
    private func refused(_ f: Fixture) throws -> [Int64] {
        try f.db.query(sql: "SELECT uid FROM refused_messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 }
    }
    private func settle(_ duty: RefusedMail.Duty, _ summary: SyncSummary, _ f: Fixture) throws {
        try RefusedMail.settle(duty, summary.late[duty] ?? [], accountID: f.account.rawValue, folder: "INBOX", db: f.db)
    }

    /// Two mails came together and the server could not read the first for a moment. All the marks went past it with the second,
    /// and nobody ever heard of it.
    @Test func newMailRefusedForAMomentIsStillNewWhenItComes() async throws {
        let f = try Fixture()
        await f.session.deliver(100)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(2)
        await f.session.withhold([101])
        let first = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(first, above: 100) == [102] && first.late.isEmpty)
        await f.session.withhold([])
        // A sync that nobody acts on leaves it for the next.
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(try f.cached("uid > 100 AND backfilled = 0") == [101, 102])
        let second = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(second, above: 100) == [101, 102])
        #expect(second.late == [.rules: [101], .notice: [101]])
        try settle(.rules, second, f)
        let third = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(third.late == [.notice: [101]])
        try settle(.notice, third, f)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").late.isEmpty)
        #expect(try refused(f).isEmpty)
    }

    /// Below the newest page no listing names it any more: it is asked for by its number, new mail and what the history fetch met.
    @Test func mailRefusedBelowTheNewestPageIsAskedForAgain() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(120)
        await f.session.withhold([5, 70, 100])
        let first = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(first, above: 60) == Array(61...180).filter { $0 != 70 && $0 != 100 })
        #expect(try await f.sync.syncOlder(folderName: "INBOX", backfilled: true) == 10)
        #expect(try refused(f) == [5, 70, 100])
        // Not before its time.
        try f.db.execute(sql: "UPDATE refused_messages SET ask_at_ms = 9000000000000;")
        await f.session.clear()
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(await f.session.asked.isEmpty)

        await f.session.withhold([100])
        try letWaitsPass(f)
        let second = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(await f.session.asked == [[5, 70, 100]])
        #expect(second.late == [.rules: [70], .notice: [70]])
        #expect(second.headers.count == 51 && second.headers.first { $0.uid == 70 }?.subject == "Mail 70")
        #expect(try f.cached() == Array(1...180).filter { $0 != 100 })
        #expect(try f.cached("backfilled = 1") == Array(1...10))
        #expect(try refused(f) == [70, 100])
        // It has left the folder before the server could read it.
        await f.session.expunge([100])
        try letWaitsPass(f)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(try refused(f) == [70])
        // Numbers of another epoch stand for other mail.
        await f.session.renumber(from: 500)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").late.isEmpty)
        #expect(try refused(f).isEmpty)
    }

    /// One the server never hands over costs a few questions, and "重新同步" one more.
    @Test func mailRefusedForGoodIsLeftAloneInTheEnd() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        await f.session.withhold([5])
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        _ = try await f.sync.syncOlder(folderName: "INBOX")
        for _ in 0..<20 {
            try letWaitsPass(f)
            _ = try await f.sync.syncFolder(folderName: "INBOX")
        }
        #expect(await f.session.asked == Array(repeating: [5], count: RefusedMail.waits.count))
        await f.session.clear()
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(await f.session.asked.flatMap { $0 }.filter { $0 == 5 }.count == 1)
        await f.session.withhold([])
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(try f.cached() == Array(1...60) && refused(f).isEmpty)
    }

    /// A folder that is not synced again, as the archive after the last page of the history fetch.
    @Test func aFolderNobodyOpensIsAskedToo() async throws {
        let f = try Fixture(), account = f.account.rawValue
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.withhold([5])
        _ = try await f.sync.syncOlder(folderName: "INBOX", backfilled: true)
        #expect(try RefusedMail.missing(accountID: account, db: f.db).map(\.uid) == [5])
        await f.session.withhold([])
        try letWaitsPass(f)
        #expect(try RefusedMail.foldersDue(accountID: account, db: f.db) == ["INBOX"])
        try await f.sync.askForRefused(folderName: "INBOX")
        #expect(try f.cached("backfilled = 1") == Array(1...10))
        #expect(try RefusedMail.foldersDue(accountID: account, db: f.db).isEmpty)
        // Numbers that stand for other mail by now are not asked for.
        await f.session.withhold([4])
        try f.db.execute(sql: "DELETE FROM messages WHERE uid = 4;")
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(try refused(f) == [4])
        await f.session.renumber(from: 500)
        await f.session.clear()
        try letWaitsPass(f)
        try await f.sync.askForRefused(folderName: "INBOX")
        #expect(await f.session.asked.isEmpty)
        #expect(try refused(f).isEmpty)
    }

    /// In the newest page the listings ask for it themselves. That counts, or it would stay due and be a reason for a sync without end.
    @Test func aMessageRefusedInTheNewestPageIsNotDueForEver() async throws {
        let f = try Fixture()
        await f.session.deliver(20)
        await f.session.withhold([13])
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        for tries in 2...RefusedMail.waits.count + 1 {
            #expect(try RefusedMail.foldersDue(accountID: f.account.rawValue, db: f.db).isEmpty)
            try letWaitsPass(f)
            #expect(try RefusedMail.foldersDue(accountID: f.account.rawValue, db: f.db) == ["INBOX"])
            _ = try await f.sync.syncFolder(folderName: "INBOX")
            #expect(try f.db.query(sql: "SELECT tries FROM refused_messages;").first?["tries"] as? Int64 == Int64(tries))
        }
        try letWaitsPass(f)
        #expect(try RefusedMail.foldersDue(accountID: f.account.rawValue, db: f.db).isEmpty)
        #expect(await f.session.asked.isEmpty)
    }

    /// The question comes last. One that ends the connection counts as asked, or it would end it at every sync.
    @Test func aQuestionThatFailsIsNoReasonForTheSyncToFail() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        await f.session.withhold([5])
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        _ = try await f.sync.syncOlder(folderName: "INBOX")
        try letWaitsPass(f)
        await f.session.fail(atRequest: 1)
        #expect(try await f.sync.syncFolder(folderName: "INBOX").headers.count == 50)
        #expect(try f.db.query(sql: "SELECT tries FROM refused_messages WHERE ask_at_ms > 0;").first?["tries"] as? Int64 == 2)
    }

    /// The app is left while that question is out. How far the folder was read stood written down already, and nobody had heard of
    /// what came: the next sync went on behind it, without the notices and the rules for all but the newest page.
    @Test func aSyncCalledOffWhileItAsksForRefusedMailSaysItAgain() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        await f.session.withhold([5])
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        _ = try await f.sync.syncOlder(folderName: "INBOX")
        try letWaitsPass(f)
        await f.session.deliver(120)
        // After the two of the catch-up.
        await f.session.stall(atRequest: 3)
        let first = Task { try await f.sync.syncFolder(folderName: "INBOX") }
        for _ in 0..<1000 {
            if await f.session.asked.last == [5] { break }
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(await f.session.asked.last == [5])
        first.cancel()
        // What changed its number or left is known to this sync alone.
        #expect(uids(try await first.value, above: 60) == Array(61...180))
        #expect(uids(try await f.sync.syncFolder(folderName: "INBOX"), above: 60) == Array(61...180))
        #expect(try await f.sync.syncFolder(folderName: "INBOX").headers.count == 50)
    }

    /// 926 kept plain GBK as replacement characters, and lost the sender with such a name. The server's text takes their place in the
    /// list and in the search; one that is no better does not.
    @Test func whatAnEarlierVersionStoredGarbledIsCorrected() async throws {
        let f = try Fixture()
        for uid in [3, 55] as [UInt32] { await f.session.write(uid, from: "招商银行 <s@bank.test>", subject: "对账单 \(uid)") }
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        _ = try await f.sync.syncOlder(folderName: "INBOX")
        try f.db.execute(sql: """
            UPDATE messages SET subject = char(65533, 65533), from_addr = '' WHERE uid IN (3, 55);
            UPDATE messages SET search_state = 2;
            """)
        func texts(_ uid: Int64) throws -> [String?] {
            let row = try f.db.query(sql: "SELECT subject, from_addr FROM messages WHERE uid = ?;", bindings: [uid]).first
            return ["subject", "from_addr"].map { row?[$0] as? String }
        }
        func right(_ uid: Int64) -> [String?] { ["对账单 \(uid)", "招商银行 <s@bank.test>"] }
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(try texts(55) == right(55) && texts(3).first == "\u{FFFD}\u{FFFD}")
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(try texts(3) == right(3))
        #expect(try f.cached("search_state <= 0") == [3, 55], "the search index reads these again, and no others")
        await f.session.write(55, from: "", subject: "\u{FFFD}")
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(try texts(55) == right(55))
    }

    // MARK: Cut short

    /// Cut short, it reports nothing, and the next one asks only for the rest and reports all of it.
    @Test func aCatchUpCutShortGoesOnWhereItStopped() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(600)
        await f.session.fail(atRequest: 2)
        await #expect(throws: (any Error).self) { try await f.sync.syncFolder(folderName: "INBOX") }
        let done = try f.cached("uid > 60")
        #expect(done == Array(561...660))
        // More came meanwhile.
        await f.session.deliver(80)
        await f.session.fail(atRequest: nil)
        await f.session.clear()
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(summary, above: 60) == Array(61...740))
        #expect(Set(summary.headers.map(\.uid)).count == summary.headers.count)
        #expect(summary.headers.first { $0.uid == 500 }?.subject == "Mail 500")
        let asked = await f.session.asked.flatMap { $0 }
        #expect(asked.allSatisfy { !(561...660).contains($0) })
        #expect(try await f.sync.syncFolder(folderName: "INBOX").headers.count == 50)
    }

    /// A line that carries a page of mail but not much more: it still gets there, and every sync before that keeps what came.
    @Test func aSlowLineIsNotAskedForMoreThanAPage() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.timeOut(above: 60)
        await f.session.deliver(300)
        #expect(uids(try await f.sync.syncFolder(folderName: "INBOX"), above: 60) == Array(61...360))
        // Numbers without mail are asked for many at a time.
        await f.session.clear()
        await f.session.deliver(900, thenGone: Set(361...1200))
        #expect(uids(try await f.sync.syncFolder(folderName: "INBOX"), above: 360) == Array(1201...1260))
        #expect(await f.session.asked.prefix(6).map(\.count) == [50, 100, 200, 200, 200, 100])
    }

    /// A server that does not say which number comes next.
    @Test func withoutANextNumberTheNewestMessageIsThePosition() async throws {
        let f = try Fixture()
        await f.session.leaveOutNext()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(120)
        #expect(uids(try await f.sync.syncFolder(folderName: "INBOX"), above: 60) == Array(61...180))
        #expect(try await f.sync.syncFolder(folderName: "INBOX").headers.count == 50)
        #expect(try f.cached() == Array(11...180))
    }

    /// Past the limit the catch-up ends for good; "重新同步" fetches what it left, as old mail.
    @Test func theCatchUpHasALimitAndACheckOfTheCacheFetchesTheRest() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(1300)
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(summary) == Array(311...1360))
        await f.session.clear()
        #expect(try await f.sync.syncFolder(folderName: "INBOX").messagesAdded == 0)
        #expect(await f.session.asked.isEmpty)

        let check = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(check == SyncCoordinator.CachedMailCheck(checked: 1100, removed: 0))
        #expect(try f.cached() == Array(11...1360))
        #expect(try f.cached("backfilled = 1") == Array(61...310))
        #expect(try await f.sync.syncFolder(folderName: "INBOX").headers.count == 50)
    }

    /// New mail that "重新同步", or a folder opened by hand, found first is still new to the next sync that reports.
    @Test func whatACheckOfTheCacheFindsNewIsStillReported() async throws {
        let f = try Fixture()
        await f.session.deliver(60)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.deliver(120)
        _ = try await f.sync.checkCachedMail(folderName: "INBOX")
        #expect(try f.cached("uid > 60 AND backfilled = 0").count == 120)
        await f.session.deliver(50)
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(uids(summary, above: 60) == Array(61...230))
    }

    /// A folder the server renumbered starts anew even when the sync that noticed failed: its old mail is not new.
    @Test func aRenumberedFolderHasNothingToCatchUpWith() async throws {
        let f = try Fixture()
        await f.session.deliver(200)
        _ = try await f.sync.syncFolder(folderName: "INBOX")
        await f.session.renumber(from: 1000)
        await f.session.failPages(true)
        await #expect(throws: (any Error).self) { try await f.sync.syncFolder(folderName: "INBOX") }
        await f.session.failPages(false)
        let summary = try await f.sync.syncFolder(folderName: "INBOX")
        #expect(summary.headers.count == 50)
        #expect(try f.cached("folder_id IN (SELECT id FROM folders WHERE remote_folder = 'INBOX')").count == 50)
    }

    /// What `onArrival` was told, and how many newest pages had been read by then.
    private actor Told {
        private(set) var arrivals: [(new: [UInt32], page: [UInt32], pages: Int)] = []
        func add(_ new: [UInt32], _ page: [UInt32], _ pages: Int) { arrivals.append((new, page, pages)) }
    }

    private func sync(_ f: Fixture, telling told: Told) async throws -> SyncSummary {
        try await f.sync.syncFolder(folderName: "INBOX") { [session = f.session] summary, new in
            await told.add(new.map(\.uid), summary.headers.map(\.uid), await session.newestPages)
        }
    }

    /// A person waits for this mail: its header is one small request, the newest page several and hundreds of kilobytes.
    @Test func newMailIsToldBeforeTheNewestPageIsRead() async throws {
        let f = try Fixture(), told = Told()
        await f.session.deliver(60)
        _ = try await sync(f, telling: told)
        #expect(await told.arrivals.isEmpty, "a first sync has nothing to compare with")
        await f.session.deliver(2)
        let summary = try await sync(f, telling: told)
        let arrival = try #require(await told.arrivals.first)
        #expect(arrival.new == [61, 62] && arrival.pages == 1)
        // As the newest page will be, so that whoever compares mail with what stands beside it can.
        #expect(arrival.page == Array((11...62).reversed()))
        #expect(await f.session.asked == [[61, 62]])
        #expect(uids(summary, above: 60) == [61, 62] && summary.messagesAdded == 2)
        _ = try await sync(f, telling: told)
        #expect(await told.arrivals.count == 1)
    }

    /// Told again rather than not at all: the sync that told it did not get to the end.
    @Test func arrivalsOfASyncCutShortAreToldAgain() async throws {
        let f = try Fixture(), told = Told()
        await f.session.deliver(60)
        _ = try await sync(f, telling: told)
        await f.session.deliver(1)
        await f.session.failPages(true)
        await #expect(throws: (any Error).self) { try await sync(f, telling: told) }
        #expect(try f.cached("uid > 60") == [61])
        await f.session.failPages(false)
        #expect(uids(try await sync(f, telling: told), above: 60) == [61])
        #expect(await told.arrivals.map(\.new) == [[61], [61]])
    }

    /// Whether mail is new is not always told by its number. What the whole sync has to find out is not told ahead of it.
    @Test func whatMayBeOldMailIsNotToldAhead() async throws {
        for messageID in ["<30@x>", nil] {
            let f = try Fixture(), told = Told()
            await f.session.deliver(60)
            _ = try await sync(f, telling: told)
            await f.session.deliver(2)
            await f.session.name(62, messageID)
            #expect(uids(try await sync(f, telling: told), above: 60) == [61, 62])
            #expect(await told.arrivals.isEmpty, "Message-ID \(messageID ?? "none")")
        }
        // More than a few.
        let many = try Fixture(), told = Told()
        await many.session.deliver(60)
        _ = try await sync(many, telling: told)
        await many.session.deliver(SyncCoordinator.arrivalLimit + 1)
        _ = try await sync(many, telling: told)
        // Every number is another one.
        await many.session.renumber(from: 500)
        await many.session.deliver(1)
        _ = try await sync(many, telling: told)
        // A session that numbers mail itself.
        let polled = try Fixture(pollSeconds: 20)
        await polled.session.deliver(60)
        _ = try await sync(polled, telling: told)
        await polled.session.deliver(1)
        _ = try await sync(polled, telling: told)
        #expect(await told.arrivals.isEmpty)
    }
}
