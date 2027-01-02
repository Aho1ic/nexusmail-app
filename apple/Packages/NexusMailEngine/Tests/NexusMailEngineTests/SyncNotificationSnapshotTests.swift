import Foundation
import Testing
import NexusCore
import NexusPersistence
@testable import NexusMailEngine

private actor SnapshotSession: MailEngineSession {
    private(set) var selections = 0
    private(set) var headerReads = 0
    var headers = [MessageHeaderDTO(uid: 9, from: "sender@example.test", subject: "Synthetic", dateMs: 1)]
    func setHeaders(uids: [UInt32]) {
        headers = uids.map { MessageHeaderDTO(uid: $0, from: "sender@example.test", subject: "Synthetic \($0)", dateMs: Int64($0)) }
    }
    func setReplyHeaders(_ value: [MessageHeaderDTO]) { headers = value }
    func setFlags(_ flags: [String]) { headers[0] = MessageHeaderDTO(uid: 9, from: "sender@example.test", subject: "Synthetic", dateMs: 1, flags: flags) }
    func listFolders() async throws -> [FolderDTO] { [FolderDTO(name: "INBOX")] }
    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) { selections += 1; return (validity, 10) }
    var validity: UInt32 = 42
    func setValidity(_ value: UInt32) { validity = value }
    /// UIDNEXT and the message count the server reports; nil reports no count, as a session that cannot tell.
    var state: (uidnext: UInt32, messages: UInt32)?
    private var stateValidity: UInt32 = 42
    func setState(uidnext: UInt32, messages: UInt32, validity: UInt32 = 42) { (state, stateValidity) = ((uidnext, messages), validity) }
    func folderState(name: String) async throws -> FolderStateDTO {
        guard let state else {
            let selected = try await selectFolder(name: name)
            return FolderStateDTO(uidvalidity: selected.uidvalidity, uidnext: selected.uidnext, messages: nil)
        }
        selections += 1
        return FolderStateDTO(uidvalidity: stateValidity, uidnext: state.uidnext, messages: state.messages)
    }
    private var failsHeaders = false
    func failHeaders(_ fails: Bool) { failsHeaders = fails }
    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] {
        if failsHeaders { throw URLError(.networkConnectionLost) }
        headerReads += 1
        return headers
    }
    /// What a lookup by Message-ID searches; nil is a session without one.
    private var findable: [MessageHeaderDTO]?
    func setFindable(_ value: [MessageHeaderDTO]?) { findable = value }
    func find(folder: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO] {
        guard let findable else { throw PlatformError(code: .capabilityNotAllowed, message: "no lookup") }
        // As the bridge words it.
        guard uidvalidity == validity else {
            throw PlatformError(code: .capacityUnavailable, message: "protocol: mailbox uidvalidity changed; sync before retrying")
        }
        return findable.filter { $0.messageId == messageID }
    }
    func find(folder: String, uidvalidity: UInt32, messageIDs: [String]) async throws -> [MessageHeaderDTO]? {
        findable?.filter { $0.isUnavailable || messageIDs.contains($0.messageId ?? "") }
    }
    /// What the server really holds, when a test makes the window disagree with it; nil answers every UID as gone.
    var serverUIDs: Set<UInt32>?
    var confirmFails = false
    private(set) var confirmRequests: [[UInt32]] = []
    func setServer(_ uids: Set<UInt32>?, confirmFails: Bool = false) { serverUIDs = uids; self.confirmFails = confirmFails }
    func fetchBatch(folder: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] {
        confirmRequests.append(uids)
        if confirmFails { throw URLError(.timedOut) }
        guard let serverUIDs else { return [] }
        return uids.filter { serverUIDs.contains($0) }.map { MessageHeaderDTO(uid: $0, from: "sender@example.test", subject: "Synthetic \($0)", dateMs: Int64($0)) }
    }
    func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO { throw CancellationError() }
    func startIdle(folder: String) async throws {}
    func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool { false }
    func stopIdle() async throws {}
    func disconnect() async throws {}
}

struct SyncNotificationSnapshotTests {
    /// A folder the mailbox no longer has, renamed on the server or from another way of receiving it: the same message takes
    /// its row along when it comes again, so nothing that hangs on the row is lost.
    @Test func mailInAVanishedFolderTakesItsRowAlong() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r'),('b','p','qq','r2');
            INSERT INTO folders(id,profile_id,account_id,remote_folder,uidvalidity,special_use) VALUES
                ('old','p','a','\u{1}5\u{1}INBOX',7,'vanished'),('sent','p','a','\u{1}5\u{1}Sent',7,'vanished'),('work','p','a','Work',8,''),
                ('other','p','b','INBOX',7,'vanished');
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms,header_message_id) VALUES
                ('copy','p','a','sent',90,'x','One',1,'<1>'),('one','p','a','old',3,'x','One',1,'<1>'),('two','p','a','old',4,'x','Another subject',9000000,'<2>'),
                ('three','p','a','work',5,'x','Three',1,'<3>'),('four','p','b','other',6,'x','Four',1,'<4>'),('none','p','a','old',7,'x','No id',1,'');
            """)
        let session = SnapshotSession()
        await session.setReplyHeaders([
            MessageHeaderDTO(uid: 501, messageId: "<1>", from: "x", subject: "One", dateMs: 1, flags: ["\\Seen"]),
            MessageHeaderDTO(uid: 502, messageId: "<2>", from: "x", subject: "Two", dateMs: 1),
            MessageHeaderDTO(uid: 503, messageId: "<3>", from: "x", subject: "Three", dateMs: 1),
            MessageHeaderDTO(uid: 504, messageId: "<4>", from: "x", subject: "Four", dateMs: 1),
            MessageHeaderDTO(uid: 505, from: "x", subject: "No id", dateMs: 1),
        ])
        let summary = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
            .syncFolder(folderName: "INBOX")
        let rows = try db.query(sql: """
            SELECT m.id AS id, m.uid AS uid, m.is_read AS is_read FROM messages m JOIN folders f ON f.id = m.folder_id
            WHERE f.account_id = 'a' AND f.remote_folder = 'INBOX' ORDER BY m.uid;
            """)
        // From the folder of the same name rather than from Sent, which keeps its copy.
        #expect(rows.first?["id"] as? String == "one" && rows.first?["is_read"] as? Int64 == 1)
        #expect(rows.count == 5 && Set(rows.dropFirst().compactMap { $0["id"] as? String }).isDisjoint(with: ["copy", "two", "three", "four", "none"]))
        #expect(summary.messagesAdded == 4)
        #expect(try db.query(sql: "SELECT id FROM messages WHERE folder_id = 'old' ORDER BY id;").compactMap { $0["id"] as? String } == ["none", "two"])
        #expect(try db.query(sql: "SELECT folder_id FROM messages WHERE id = 'three';").first?["folder_id"] as? String == "work")

        // What the person filed or has to do stays out of the trash; what was in that very folder goes back to it.
        try db.execute(sql: """
            INSERT INTO folders(id,profile_id,account_id,remote_folder,uidvalidity,special_use) VALUES
                ('bin','p','a','Trash',42,'trash'),('oldbin','p','a','\u{1}5\u{1}Trash',7,'vanished');
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms,header_message_id) VALUES
                ('five','p','a','old',8,'x','Five',1,'<5>'),('six','p','a','oldbin',9,'x','Six',1,'<6>');
            """)
        await session.setReplyHeaders([5, 6].map { MessageHeaderDTO(uid: 510 + $0, messageId: "<\($0)>", from: "x", subject: $0 == 5 ? "Five" : "Six", dateMs: 1) })
        for folder in ["Trash", "Bin"] {
            _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session,
                                          discards: { $0 == "Bin" }).syncFolder(folderName: folder)
        }
        func folder(_ id: String) throws -> String? { try db.query(sql: "SELECT folder_id FROM messages WHERE id = ?;", bindings: [id]).first?["folder_id"] as? String }
        #expect(try folder("five") == "old" && folder("six") == "bin")
    }

    /// Mail to oneself is in the inbox and in Sent, which another way in can call Sent Items: each row stays what it was,
    /// whichever folder is read first.
    @Test(arguments: [["Sent Items", "INBOX"], ["INBOX", "Sent Items"]])
    func mailToOneselfKeepsItsTwoRows(order: [String]) async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','outlook','r');
            INSERT INTO folders(id,profile_id,account_id,remote_folder,uidvalidity,special_use) VALUES
                ('in','p','a','\u{1}5\u{1}Inbox',7,'vanished'),('out','p','a','\u{1}5\u{1}Sent',7,'vanished');
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms,header_message_id) VALUES
                ('received','p','a','in',500,'x','Passport',1,'<1>'),('sent','p','a','out',90,'x','Passport',1,'<1>');
            """)
        let session = SnapshotSession()
        await session.setReplyHeaders([MessageHeaderDTO(uid: 9, messageId: "<1>", from: "x", subject: "Passport", dateMs: 1)])
        for folder in order {
            _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
                .syncFolder(folderName: folder)
        }
        func folder(_ id: String) throws -> String? {
            try db.query(sql: "SELECT f.remote_folder AS name FROM messages m JOIN folders f ON f.id = m.folder_id WHERE m.id = ?;", bindings: [id])
                .first?["name"] as? String
        }
        #expect(try folder("received") == "INBOX" && folder("sent") == "Sent Items")
    }

    /// Two ways into a mailbox need not write a header alike, nor round its time alike. One server says the same of a mail as before.
    @Test func theSameMailIsKnownAgain() {
        func same(_ header: MessageHeaderDTO, _ subject: String, from: String = "Ann <ann@x.test>", at ms: Int64 = 1_000_000, otherWay: Bool = true) -> Bool {
            SyncCoordinator.isSameMail(header, as: WaitingRow(id: "r", uid: 1, subject: subject, from: from, receivedAtMs: ms, isFromOtherWay: otherWay))
        }
        func header(at ms: Int64, arrived: Int64? = nil) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: 1, messageId: "<1>", from: "\"Ann B\" <Ann@x.test>", subject: "Re: a  long subject", dateMs: ms, arrivedMs: arrived)
        }
        let title = "Re: a long\r\n subject", close = header(at: 1_060_000), sameSecond = header(at: 1_000_000)
        #expect(same(close, title) && !same(close, title, otherWay: false) && same(sameSecond, title, otherWay: false))
        #expect(same(close, "=?utf-8?q?undecoded?=") && !same(sameSecond, "=?utf-8?q?undecoded?=", otherWay: false))
        #expect(!same(close, title, at: 0) && !same(close, "Another", from: "ben@x.test"))
        // An earlier version could not read such a subject, nor its sender.
        #expect(same(close, "\u{FFFD}\u{FFFD}", from: "") && !same(close, "\u{FFFD}\u{FFFD}", from: "", at: 0))
        #expect(same(sameSecond, "\u{FFFD}\u{FFFD}", from: "", otherWay: false) && !same(close, "\u{FFFD}\u{FFFD}", from: "", otherWay: false))
        // Written a day before it came, or by a clock that is wrong: it is the time it came that counts.
        #expect(same(header(at: 1, arrived: 1_002_000), title) && same(header(at: 9_000_000, arrived: 1_002_000), title))
        #expect(!same(header(at: 1_000_000, arrived: 9_000_000), title) && !same(header(at: 500_000), title))
        #expect(LeftBehindFolder.formerName(LeftBehindFolder.prefix(atMs: 5) + "Sent Items") == "Sent Items")
        #expect(LeftBehindFolder.parse(LeftBehindFolder.prefix(atMs: 5) + "INBOX")?.atMs == 5 && LeftBehindFolder.parse("INBOX") == nil)
    }

    /// One server gives a mail one time and one title in all its folders, so another of either is another mail, however close. Only of a
    /// row that an earlier version stored garbled the sender says it.
    @Test func theSameMailIsKnownInTwoFolders() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try db.execute(sql: "CREATE TABLE t (id TEXT, subject TEXT, from_addr TEXT, received_at_ms INTEGER);")
        let first = (subject: "Plan", from: "Ann <Ann@x.test>", ms: Int64(1_000_000))
        for (subject, from, ms, isSame) in [
            ("Plan", "ben@x.test", 1_000_000, true), ("Plan", "Ann <Ann@x.test>", 1_001_000, false),
            ("Other", "Ann <Ann@x.test>", 1_000_000, false), ("Other", "", 1_000_000, true),
            ("\u{FFFD}", "\"Ann B\" <ann@x.test>", 1_000_000, true), ("\u{FFFD}", "ann@x.test", 1_060_000, false),
            ("\u{FFFD}", "ben@x.test", 1_000_000, false), ("\u{FFFD}", "", 1_000_000, true), ("\u{FFFD}", "", 0, false),
        ] as [(String, String, Int64, Bool)] {
            try db.execute(sql: "DELETE FROM t;")
            try db.executeStatement(sql: "INSERT INTO t VALUES ('a', ?, ?, ?), ('b', ?, ?, ?);", bindings: [first.subject, first.from, first.ms, subject, from, ms])
            for (a, b) in [("a", "b"), ("b", "a")] {
                let found = try db.query(sql: "SELECT 1 FROM t x JOIN t y ON x.id = '\(a)' AND y.id = '\(b)' AND \(SyncCoordinator.sameMailSQL("x", "y"));")
                #expect(!found.isEmpty == isSame, "\(subject) \(from) \(ms)")
            }
        }
    }

    /// POP3 keeps no marks: mail that had some keeps them, unless another device of the person has said otherwise.
    @Test func marksOutliveTheWayToPOP3() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref,receiving) VALUES('a','p','imap','r','pop3');
            INSERT INTO folders(id,profile_id,account_id,remote_folder,uidvalidity,special_use) VALUES('old','p','a','\u{1}5\u{1}INBOX',7,'vanished');
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms,header_message_id,is_read,is_starred,is_answered) VALUES
                ('one','p','a','old',1,'x','One',1,'<1>',1,1,1),('two','p','a','old',2,'x','Two',1,'<2>',1,0,0);
            INSERT INTO pop3_messages(account_id,uidl,uid,first_seen_ms) VALUES('a','u1',501,1),('a','u2',502,1);
            UPDATE pop3_messages SET read_ms = 9000 WHERE uid = 502;
            """)
        let session = SnapshotSession()
        await session.setReplyHeaders([
            MessageHeaderDTO(uid: 501, messageId: "<1>", from: "x", subject: "One", dateMs: 1),
            MessageHeaderDTO(uid: 502, messageId: "<2>", from: "x", subject: "Two", dateMs: 1),
        ])
        _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
            .syncFolder(folderName: "INBOX")
        func marks(_ table: String, _ key: String) throws -> [Int64?] {
            let row = try #require(try db.query(sql: "SELECT is_read, is_starred, is_answered FROM \(table) WHERE \(key);").first)
            return ["is_read", "is_starred", "is_answered"].map { row[$0] as? Int64 }
        }
        #expect(try marks("messages", "id = 'one'") == [1, 1, 1] && marks("pop3_messages", "uid = 501") == [1, 1, 1])
        #expect(try marks("messages", "id = 'two'") == [0, 0, 0] && marks("pop3_messages", "uid = 502") == [0, 0, 0])
    }

    @Test func summaryReusesExactlyTheCommittedRemoteSnapshot() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        let summary = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(summary.uidValidity == 42)
        let expectedHeaders = await session.headers
        #expect(summary.headers == expectedHeaders)
        #expect(summary.messagesAdded == 1)
        #expect(await session.selections == 1)
        #expect(await session.headerReads == 1)
        #expect(try db.query(sql: "SELECT uid FROM messages;").first?["uid"] as? Int64 == 9)
        let stableID = try #require(db.query(sql: "SELECT id FROM messages;").first?["id"] as? String)
        await session.setFlags(["\\Seen", "\\Flagged"])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let refreshed = try #require(db.query(sql: "SELECT id, is_read, is_starred FROM messages;").first)
        #expect(refreshed["id"] as? String == stableID)
        #expect(refreshed["is_read"] as? Int64 == 1)
        #expect(refreshed["is_starred"] as? Int64 == 1)
    }

    /// Mail deleted or moved in another client leaves the cache on the next sync; older pages outside a full window
    /// stay, and a window shorter than the limit is the whole folder.
    @Test func mailTheServerNoLongerHasLeavesTheCache() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func cached() throws -> [Int64] { try db.query(sql: "SELECT uid FROM messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 } }

        await session.setHeaders(uids: [3, 5, 7, 9])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try cached() == [3, 5, 7, 9])
        // 9 (the newest) and 3 (the oldest) were deleted elsewhere; the window is the whole folder.
        await session.setHeaders(uids: [5, 7])
        let summary = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(summary.messagesRemoved == 2 && summary.removedUIDs == [3, 9])
        #expect(try cached() == [5, 7])

        // A short window is not the whole folder until the server confirms it: a SEARCH that answered with only part
        // of the range (here just 7) leaves the rest, which the server still returns by UID.
        await session.setHeaders(uids: [7])
        await session.setServer([5, 7])
        let partial = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(partial.messagesRemoved == 0 && partial.removedUIDs.isEmpty)
        #expect(try cached() == [5, 7])
        #expect(await session.confirmRequests.last == [5])
        // A confirmation that cannot be made removes nothing this round, and the sync itself still succeeds.
        await session.setServer([7], confirmFails: true)
        let unconfirmed = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(unconfirmed.messagesRemoved == 0)
        #expect(try cached() == [5, 7])
        // Once the server confirms 5 is gone, it goes.
        await session.setServer([7])
        #expect(try await coordinator.syncFolder(folderName: "INBOX").messagesRemoved == 1)
        #expect(try cached() == [7])

        // A full window says nothing about UIDs below it.
        #expect(SyncCoordinator.expunged(cached: [1, 2, 10, 11, 12], window: [10, 12], limit: 2) == [11])
        // An empty answer never empties the cache.
        #expect(SyncCoordinator.expunged(cached: [1, 2], window: [], limit: 50).isEmpty)
        #expect(SyncCoordinator.expunged(cached: [5, 7], window: [5, 7, 8], limit: 50).isEmpty)
    }

    /// A server that gives a changed message a new UID makes an old mail look like one that has just come. The sync knows it
    /// by the Message-ID of the row that leaves in the same round and says which number it had.
    @Test func mailUnderANewNumberIsToldFromNewMail() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'outlook', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func mail(_ uid: UInt32, _ id: String?) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, messageId: id, from: "ann@example.test", subject: "Plan", dateMs: 1)
        }
        func sync(_ folder: String, _ mail: [MessageHeaderDTO]) async throws -> SyncSummary {
            await session.setReplyHeaders(mail)
            return try await coordinator.syncFolder(folderName: folder)
        }
        #expect(try await sync("INBOX", [mail(3, "<a@x>"), mail(4, "<b@x>"), mail(5, nil)]).renumbered.isEmpty)
        // Another folder holds the same mail, as Gmail's All Mail and Sent do.
        #expect(try await sync("Sent", [mail(30, "<b@x>")]).renumbered.isEmpty)

        // The first was changed on a computer; the one without a Message-ID too, and nothing says so. One is really new.
        let changed = try await sync("INBOX", [mail(4, "<b@x>"), mail(6, "<a@x>"), mail(7, ""), mail(8, "<c@x>")])
        #expect(changed.renumbered == [6: 3] && changed.removedUIDs == [3, 5])
        #expect(try await sync("INBOX", [mail(4, "<b@x>"), mail(6, "<a@x>"), mail(7, nil), mail(8, "<c@x>")]).renumbered.isEmpty)

        // The same message turning up in the inbox while another folder's copy leaves is new to the inbox.
        #expect(try await sync("Sent", [mail(31, "<d@x>")]).removedUIDs == [30])
        #expect(try await sync("INBOX", [mail(4, "<b@x>"), mail(6, "<a@x>"), mail(7, nil), mail(8, "<c@x>"), mail(9, "<d@x>")]).renumbered.isEmpty)
        // Until the server confirms that the old one is gone, there are two.
        await session.setServer([4])
        #expect(try await sync("INBOX", [mail(6, "<a@x>"), mail(7, nil), mail(8, "<c@x>"), mail(9, "<d@x>"), mail(10, "<b@x>")]).renumbered.isEmpty)
    }

    /// The same for mail older than the newest page: its row leaves when the whole cache is checked.
    @Test func oldMailUnderANewNumberIsFoundBelowTheWindow() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'outlook', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        let window = Array(UInt32(100)..<UInt32(100 + SyncCoordinator.firstScreenLimit))
        await session.setHeaders(uids: window)
        await session.setState(uidnext: 150, messages: 51)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let folder = try #require(db.query(sql: "SELECT id FROM folders;").first?["id"] as? String)
        try db.executeStatement(sql: """
            INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, header_message_id)
            VALUES ('old', ?, ?, ?, 2, 'old@example.test', 'Old', 1, '<old@x>');
            """, bindings: [profile.rawValue, account.rawValue, folder])

        let headers = window.dropFirst().map { MessageHeaderDTO(uid: $0, from: "sender@example.test", subject: "Synthetic", dateMs: 1) }
        await session.setReplyHeaders(headers + [MessageHeaderDTO(uid: 150, messageId: "<old@x>", from: "old@example.test", subject: "Old", dateMs: 1)])
        await session.setServer(Set(window).union([150]))
        await session.setState(uidnext: 151, messages: 51)
        let summary = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(summary.removedUIDs == [2] && summary.renumbered == [150: 2])
    }

    /// "重新同步": mail older than the window is asked for again by UID. What the server still has gets its flags,
    /// what it no longer has leaves the cache, and a fetch that does not return the window it just read removes nothing.
    @Test func checkingTheCacheCatchesUpOldMail() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func cached() throws -> [Int64] { try db.query(sql: "SELECT uid FROM messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 } }

        // A full window (100–149), and three older messages cached by paging, one of them read here.
        let window = Array(UInt32(100)..<UInt32(100 + SyncCoordinator.firstScreenLimit))
        await session.setHeaders(uids: window)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let folder = try #require(db.query(sql: "SELECT id FROM folders;").first?["id"] as? String)
        for uid in [1, 2, 3] {
            try db.executeStatement(sql: """
                INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, is_read)
                VALUES (?, ?, ?, ?, ?, 'old@example.test', 'Old', 1, 1);
                """, bindings: ["old-\(uid)", profile.rawValue, account.rawValue, folder, Int64(uid)])
        }
        // An ordinary sync says nothing about them: they are below a full window.
        await session.setServer(Set(window).union([1, 3]))
        #expect(try await coordinator.syncFolder(folderName: "INBOX").messagesRemoved == 0)
        #expect(try cached().count == window.count + 3)

        // The check: 2 was deleted elsewhere, 1 was marked unread elsewhere.
        let check = try await coordinator.checkCachedMail(folderName: "INBOX")
        #expect(check == SyncCoordinator.CachedMailCheck(checked: window.count + 3, removed: 1))
        #expect(try cached().prefix(2) == [1, 3])
        #expect(try db.query(sql: "SELECT is_read FROM messages WHERE uid = 1;").first?["is_read"] as? Int64 == 0)
        #expect(try db.query(sql: "SELECT id FROM messages WHERE uid = 1;").first?["id"] as? String == "old-1")

        // A server whose fetch does not return the window it just listed is not believed.
        await session.setServer([1])
        #expect(try await coordinator.checkCachedMail(folderName: "INBOX").removed == 0)
        #expect(try cached().count == window.count + 2)
        // A fetch that fails fails the check, and removes nothing.
        await session.setServer([1], confirmFails: true)
        await #expect(throws: (any Error).self) { try await coordinator.checkCachedMail(folderName: "INBOX") }
        #expect(try cached().count == window.count + 2)
    }

    /// Mail archived in another client below the newest page leaves the cache at the next sync: the count dropped
    /// while UIDNEXT did not, so the cache is checked past the page. Nothing changed, or a removal this app made
    /// itself, asks the server nothing more.
    @Test func aSmallerCountCatchesUpMailRemovedBelowTheWindow() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func cached() throws -> [Int64] { try db.query(sql: "SELECT uid FROM messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 } }

        let window = Array(UInt32(100)..<UInt32(100 + SyncCoordinator.firstScreenLimit))
        await session.setHeaders(uids: window)
        await session.setState(uidnext: 150, messages: 53)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let folder = try #require(db.query(sql: "SELECT id FROM folders;").first?["id"] as? String)
        for uid in [1, 2, 3] {
            try db.executeStatement(sql: """
                INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, is_read)
                VALUES (?, ?, ?, ?, ?, 'old@example.test', 'Old', 1, 1);
                """, bindings: ["old-\(uid)", profile.rawValue, account.rawValue, folder, Int64(uid)])
        }
        // Nothing left the folder: the cache below the page is not asked about.
        await session.setServer(Set(window).union([1, 2, 3]))
        #expect(try await coordinator.syncFolder(folderName: "INBOX").messagesRemoved == 0)
        #expect(await session.confirmRequests.isEmpty)

        // 2 is archived elsewhere: one fewer message, the same UIDNEXT.
        await session.setServer(Set(window).union([1, 3]))
        await session.setState(uidnext: 150, messages: 52)
        #expect(try await coordinator.syncFolder(folderName: "INBOX").messagesRemoved == 1)
        #expect(try cached().prefix(2) == [1, 3])
        let asked = await session.confirmRequests.count
        #expect(asked > 0)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(await session.confirmRequests.count == asked)

        // 3 is archived here: the app lowers the recorded count with the row (as `moveOut` does), so the next sync
        // does not read the drop as mail removed elsewhere.
        try db.executeStatement(sql: "DELETE FROM messages WHERE uid = 3;")
        try db.executeStatement(sql: "UPDATE folders SET seen_messages = seen_messages - 1 WHERE id = ?;", bindings: [folder])
        await session.setServer(Set(window).union([1]))
        await session.setState(uidnext: 150, messages: 51)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(await session.confirmRequests.count == asked)
        // New mail alone is not a removal either.
        await session.setState(uidnext: 152, messages: 53)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(await session.confirmRequests.count == asked)
    }

    @Test func removalsElsewhereAreTheShortfallOfTheCount() {
        let seen = SyncCoordinator.FolderPosition(uidnext: 100, messages: 40)
        #expect(SyncCoordinator.removedElsewhere(since: nil, now: seen) == nil)
        #expect(SyncCoordinator.removedElsewhere(since: .init(uidnext: 0, messages: 0), now: seen) == nil)
        #expect(SyncCoordinator.removedElsewhere(since: seen, now: seen) == 0)
        #expect(SyncCoordinator.removedElsewhere(since: seen, now: .init(uidnext: 103, messages: 43)) == 0)
        #expect(SyncCoordinator.removedElsewhere(since: seen, now: .init(uidnext: 103, messages: 41)) == 2)
        #expect(SyncCoordinator.removedElsewhere(since: seen, now: .init(uidnext: 100, messages: 37)) == 3)
    }

    /// The reply headers are kept with each message: addressed to the account (To, not a copy), what it answers,
    /// \Answered and list mail. A coordinator that does not know the account's address leaves "addressed" as it was.
    @Test func replyHeadersAreKeptAndFilledIn() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        await session.setReplyHeaders([
            MessageHeaderDTO(uid: 1, messageId: "<a@example.test>", from: "ann@example.test", subject: "Plan", dateMs: 1,
                             flags: ["\\Answered"], inReplyTo: "<sent@nexusmail.local>", to: ["me@example.test"]),
            MessageHeaderDTO(uid: 2, messageId: "<b@example.test>", from: "bob@example.test", subject: "FYI", dateMs: 2,
                             to: ["team@example.test"], cc: ["me@example.test"]),
            MessageHeaderDTO(uid: 3, messageId: "<c@example.test>", from: "news@example.test", subject: "Weekly", dateMs: 3,
                             to: ["me@example.test"], isBulk: true),
        ])
        let knowing = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session, ownAddresses: ["ME@example.test"])
        _ = try await knowing.syncFolder(folderName: "INBOX")
        func row(_ uid: Int64) throws -> [String: Any] {
            try #require(db.query(sql: "SELECT * FROM messages WHERE uid = ?;", bindings: [uid]).first)
        }
        #expect(try row(1)["to_me"] as? Int64 == 1 && row(1)["is_answered"] as? Int64 == 1)
        #expect(try row(1)["header_message_id"] as? String == "<a@example.test>" && row(1)["in_reply_to"] as? String == "<sent@nexusmail.local>")
        #expect(try row(2)["to_me"] as? Int64 == 0)
        #expect(try row(3)["is_bulk"] as? Int64 == 1 && row(3)["to_me"] as? Int64 == 1)
        // Of whom it names, the first so many were written to directly.
        #expect(try row(1)["to_count"] as? Int64 == 1 && row(2)["to_count"] as? Int64 == 1 && row(2)["recipients"] as? String == ",team@example.test,me@example.test,")
        #expect(SyncCoordinator.directRecipients(MessageHeaderDTO(
            uid: 9, from: "a@example.test", subject: "", dateMs: 1, to: ["one@example.test", "One@example.test ", "two@example.test"], cc: ["three@example.test"]
        )) == 2)
        // Cached before that was kept: it is filled in when its header is read again.
        try db.executeStatement(sql: "UPDATE messages SET to_count = 0 WHERE uid = 1;")

        // A sync that does not know the address keeps the mark; \Answered set here stays set.
        try db.executeStatement(sql: "UPDATE messages SET is_answered = 1 WHERE uid = 2;")
        let unknowing = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        _ = try await unknowing.syncFolder(folderName: "INBOX")
        #expect(try row(1)["to_me"] as? Int64 == 1 && row(1)["to_count"] as? Int64 == 1)
        #expect(try row(2)["is_answered"] as? Int64 == 1)
    }

    /// Mail a push announced that was never cached: it is gone only when the page leaves it out and the server, asked by
    /// UID, does not return it either, whatever its number: the newest is what is dealt with elsewhere most often.
    @Test func announcedMailIsGoneOnlyWhenTheServerSaysSo() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(), accountId: AccountID(), session: session)
        let page = [5, 7].map { MessageHeaderDTO(uid: $0, from: "sender@example.test", subject: "Synthetic", dateMs: 1) }
        await session.setServer([4, 5, 7, 10])
        #expect(await coordinator.confirmedMissing([4, 5, 6, 9, 10], from: page, folderName: "INBOX") == [6, 9])
        #expect(await session.confirmRequests == [[4, 6, 9, 10]])
        await session.setServer([7], confirmFails: true)
        #expect(await coordinator.confirmedMissing([6], from: page, folderName: "INBOX").isEmpty)
        #expect(await coordinator.confirmedMissing([6], from: [], folderName: "INBOX").isEmpty)
    }

    /// A folder the server renumbered is read again from the start. Mail of the new first page takes its row along, with the
    /// snooze and the to-do on it; for older mail they wait for the copy, which the server is asked for.
    @Test func aRenumberedFolderKeepsWhatWasSetOnItsMail() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        func mail(_ uid: UInt32, _ id: String) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, messageId: "<\(id)@x>", from: "ann@example.test", subject: "Plan \(id)", dateMs: Int64(uid))
        }
        await session.setReplyHeaders([mail(9, "a"), mail(3, "old")])
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func row(_ uid: Int64) throws -> String? {
            try db.query(sql: """
                SELECT m.id AS id FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.remote_folder = 'INBOX' AND m.uid = ?;
                """, bindings: [uid]).first?["id"] as? String
        }
        let kept = try #require(try row(9)), old = try #require(try row(3))
        for id in [kept, old] {
            try db.executeStatement(sql: "INSERT INTO mail_snoozes (message_id, account_id, until_ms, created_at_ms) VALUES (?, ?, 5, 1);", bindings: [id, account.rawValue])
            try db.executeStatement(sql: "INSERT INTO mail_todos (id, account_id, message_id, title, created_at_ms) VALUES (?, ?, ?, 'Pay', 1);", bindings: ["t" + id, account.rawValue, id])
        }
        func tied(_ table: String) throws -> [String] {
            try db.query(sql: "SELECT message_id FROM \(table) WHERE message_id IS NOT NULL;").compactMap { $0["message_id"] as? String }.sorted()
        }
        await session.setValidity(43)
        await session.setReplyHeaders([mail(501, "a")])
        #expect(try await coordinator.syncFolder(folderName: "INBOX").uidvalidityReset)
        #expect(try row(501) == kept && row(9) == nil)
        #expect(try tied("mail_snoozes") == [kept] && tied("mail_todos") == [kept])
        #expect(try db.query(sql: "SELECT header_message_id FROM mail_snoozes_waiting;").first?["header_message_id"] as? String == "<old@x>")

        await session.setFindable([mail(480, "old")])
        try await coordinator.cacheMessage(folderName: "INBOX", messageID: "<old@x>")
        try MailReminderLinks.link(db: db) { _, copies in copies.indices.first }
        #expect(try row(480) == old)
        #expect(try tied("mail_snoozes") == [kept, old].sorted() && tied("mail_todos") == [kept, old].sorted())
        #expect(try db.query(sql: "SELECT id FROM mail_snoozes_waiting;").isEmpty)
    }

    /// A scanner gives all its mail one Message-ID and one title. Renumbered, two of them swapped their rows: the row of one day showed
    /// the mail of the other, and deleted it.
    @Test(arguments: [[0, 1], [1, 0], [0, 1, 2], [2, 0, 1]] as [[Int64]])
    func scansKeepTheirRowsInARenumberedFolder(order: [Int64]) async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        func scan(_ uid: Int64, day: Int64) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: UInt32(uid), messageId: "<scan@printer>", from: "printer@example.test", subject: "Scan", dateMs: (day + 1) * 86_400_000)
        }
        await session.setReplyHeaders(order.map { scan(10 * ($0 + 1), day: $0) })
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func ids() throws -> [String?] {
            try order.indices.map { day in
                let rows = try db.query(sql: """
                    SELECT m.id AS id FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.remote_folder = 'INBOX' AND m.received_at_ms = ?
                        AND m.uid = CASE f.uidvalidity WHEN 42 THEN ? ELSE ? END;
                    """, bindings: [Int64(day + 1) * 86_400_000, Int64(day + 1) * 10, Int64(day + 1)])
                return rows.count == 1 ? rows[0]["id"] as? String : nil
            }
        }
        let before = try ids()
        #expect(!before.contains(nil))
        await session.setValidity(43)
        await session.setReplyHeaders(order.map { scan($0 + 1, day: $0) })
        #expect(try await coordinator.syncFolder(folderName: "INBOX").uidvalidityReset)
        #expect(try ids() == before)
    }

    /// The old scan is below the new page and a new one is on it: that is no row's mail. What the person has to do with the old one
    /// stays with its row, since the server asked for the Message-ID could answer with the new one, and goes along when its own mail comes.
    @Test func aNewScanDoesNotTakeAnOldOnesRow() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        func scan(_ uid: UInt32, at ms: Int64) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, messageId: "<scan@printer>", from: "printer@example.test", subject: "Scan", dateMs: ms)
        }
        await session.setReplyHeaders([scan(10, at: 1_000)])
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func inbox() throws -> [Int64: String] {
            Dictionary(try db.query(sql: """
                SELECT m.id AS id, m.uid AS uid FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.remote_folder = 'INBOX';
                """).map { ($0["uid"] as? Int64 ?? 0, $0["id"] as? String ?? "") }, uniquingKeysWith: { first, _ in first })
        }
        let old = try #require(try inbox()[10])
        try db.executeStatement(sql: "INSERT INTO mail_todos (id, account_id, message_id, title, created_at_ms) VALUES ('t', 'a', ?, 'Pay', 1);", bindings: [old])
        try db.executeStatement(sql: "INSERT INTO mail_snoozes (message_id, account_id, until_ms, created_at_ms) VALUES (?, 'a', 5, 1);", bindings: [old])
        func tied(_ table: String) throws -> String? { try db.query(sql: "SELECT message_id FROM \(table);").first?["message_id"] as? String }

        await session.setValidity(43)
        await session.setReplyHeaders([scan(9, at: 5 * 86_400_000)])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try inbox().keys.sorted() == [9] && inbox()[9] != old)
        #expect(try db.query(sql: "SELECT received_at_ms FROM messages WHERE uid = 9;").first?["received_at_ms"] as? Int64 == 5 * 86_400_000)
        try MailReminderLinks.link(db: db) { _, copies in copies.indices.first }
        #expect(try tied("mail_todos") == old && tied("mail_snoozes") == old)

        await session.setFindable([scan(9, at: 5 * 86_400_000), scan(2, at: 1_000)])
        try await coordinator.cacheMessage(folderName: "INBOX", messageID: "<scan@printer>")
        #expect(try inbox()[2] == old && inbox().count == 2)
        #expect(try tied("mail_todos") == old && tied("mail_snoozes") == old)
    }

    /// The old scan was deleted on the computer and another made a minute later, before the server numbered the folder anew. The new one
    /// stood in the old one's row, with its date and its to-do, and went when the person deleted that again.
    @Test func aScanDoesNotTakeTheRowOfOneThatIsGone() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        func scan(_ uid: UInt32, at ms: Int64) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, messageId: "<scan@printer>", from: "printer@example.test", subject: "Scan", dateMs: ms)
        }
        await session.setReplyHeaders([scan(10, at: 100_000_000)])
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func inbox() throws -> [String: Any]? {
            try db.query(sql: """
                SELECT m.id AS id, m.uid AS uid, m.received_at_ms AS ms FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.remote_folder = 'INBOX';
                """).first
        }
        let old = try #require(try inbox()?["id"] as? String)
        await session.setValidity(43)
        await session.setReplyHeaders([scan(1, at: 100_060_000)])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let row = try #require(try inbox())
        #expect(row["uid"] as? Int64 == 1 && row["ms"] as? Int64 == 100_060_000 && row["id"] as? String != old)
    }

    /// Two that nothing tells apart get new rows: either may be the row's.
    @Test func mailThatCannotBeToldApartGetsNewRows() {
        func scan(at ms: Int64, _ subject: String = "Scan", overPOP3: Bool = false, uid: UInt32 = 1) -> MessageHeaderDTO {
            // Over POP3 the printer's clock says something else.
            MessageHeaderDTO(uid: uid, messageId: "<scan@printer>", from: "printer@example.test", subject: subject, dateMs: overPOP3 ? 7 : ms,
                             arrivedMs: overPOP3 ? ms : nil)
        }
        func row(_ id: String, at ms: Int64, _ subject: String = "Scan", folder: String = "INBOX", otherWay: Bool = false) -> WaitingRow {
            WaitingRow(id: id, uid: Int64(id.utf8.first ?? 0), folder: folder, place: folder == "INBOX" ? 0 : 2, subject: subject,
                       from: "printer@example.test", receivedAtMs: ms, isFromOtherWay: otherWay)
        }
        // The others came after it.
        func taken(_ header: MessageHeaderDTO, _ rows: [WaitingRow], _ others: [(subject: String, receivedAtMs: Int64)] = []) -> String? {
            SyncCoordinator.row(of: header, among: rows, beside: others.enumerated().map {
                ArrivedMail(uid: Int64(100 + $0.offset), subject: $0.element.subject, receivedAtMs: $0.element.receivedAtMs)
            })?.id
        }
        let minute: Int64 = 60_000
        #expect(taken(scan(at: minute), [row("a", at: minute), row("b", at: minute)]) == nil)
        #expect(taken(scan(at: minute), [row("a", at: minute)], [("Scan", minute)]) == nil)
        // On one server the second tells them apart.
        #expect(taken(scan(at: minute), [row("a", at: minute), row("b", at: minute + 1_000)], [("Scan", minute + 1_000)]) == "a")
        #expect(taken(scan(at: minute + 1_000), [row("a", at: minute)]) == nil)
        // A copy in another folder is the same mail, and another title is another one.
        #expect(taken(scan(at: minute), [row("a", at: minute), row("b", at: minute, folder: "Sent")]) == "a")
        #expect(taken(scan(at: minute), [row("a", at: minute), row("b", at: minute, "Fax")], [("Fax", minute)]) == "a")

        // Another way in may give another time: the row is the mail's only while no other within the two minutes is known.
        #expect(taken(scan(at: 2 * minute), [row("a", at: minute, otherWay: true)]) == "a")
        #expect(taken(scan(at: 2 * minute), [row("a", at: minute, otherWay: true)], [("Scan", 3 * minute)]) == nil)
        #expect(taken(scan(at: 2 * minute), [row("a", at: minute, otherWay: true), row("b", at: 3 * minute, otherWay: true)]) == nil)
        #expect(taken(scan(at: 9 * minute), [row("a", at: 99 * minute, otherWay: true)]) == nil)
        // The server's own time to the second is certain; the second in a Received line can be that of the mail before.
        let two = [row("a", at: minute, otherWay: true), row("b", at: minute + 5_000, otherWay: true)]
        #expect(taken(scan(at: minute), two) == "a" && taken(scan(at: minute, overPOP3: true), two) == nil)
        #expect(taken(scan(at: minute, overPOP3: true), [row("a", at: minute + 3_000, otherWay: true)]) == "a")
        // As many as there were go in the order the server numbered them, also where the times cross.
        #expect(taken(scan(at: minute + 1_000, overPOP3: true), two, [("Scan", minute)]) == "a")
        #expect(taken(scan(at: minute, overPOP3: true, uid: 200), two, [("Scan", minute + 1_000)]) == "b")
        #expect(taken(scan(at: minute), [row("a", at: minute), row("b", at: minute)], [("Scan", minute)]) == "a")
        // Another title is no such mail, and one gone or new leaves nothing to go by, however far along the sitting it was.
        #expect(taken(scan(at: minute, overPOP3: true), two, [("Fax", minute)]) == nil)
        let sitting = (0..<4).map { row(["a", "b", "c", "d"][$0], at: Int64(2 * $0 + 1) * minute, otherWay: true) }
        let came = (1..<4).map { (subject: "Scan", receivedAtMs: Int64(2 * $0 + 1) * minute - 2_000) }
        #expect(taken(scan(at: minute - 2_000, overPOP3: true), sitting, came) == "a")
        #expect(taken(scan(at: minute - 2_000, overPOP3: true), sitting, Array(came.dropLast())) == nil)
        #expect(taken(scan(at: minute - 2_000, overPOP3: true), Array(sitting.dropLast()), came) == nil)
        // Of two folders the nearer row, however the folders are called; of copies as near as clocks go the first.
        #expect(taken(scan(at: 2 * minute), [row("a", at: minute, otherWay: true), row("b", at: 2 * minute, folder: "Archive", otherWay: true)]) == "b")
        #expect(taken(scan(at: minute), [row("a", at: minute + 1_000, otherWay: true), row("b", at: minute, folder: "Sent", otherWay: true)]) == "a")
        // Over POP3 that is all of the two minutes: the line is written before the mail is filed, and nobody says how long.
        #expect(taken(scan(at: minute, overPOP3: true), [row("a", at: minute + 8_000, otherWay: true), row("b", at: minute, folder: "Sent", otherWay: true)]) == "a")
    }

    /// A mailbox received another way lists its newest mail first: a scan that came while it was refused is not the one from before.
    @Test func scansKeepTheirRowsWhenTheWayInChanges() async throws {
        let day: Int64 = 86_400_000
        let (db, session) = try leftBehind("""
            ('monday','p','a','old',10,'x','Scan',\(2 * day),'<scan>'),('tuesday','p','a','old',20,'x','Scan',\(3 * day),'<scan>'),
            ('late','p','a','old',30,'x','Letter',\(3 * day),'<letter>'),('ahead','p','a','old',40,'x','Note',\(3 * day),'<note>')
            """, reachedMs: day)
        // Over POP3: a scan is written some seconds before it comes, the letter was a day before, and the note's clock is an hour ahead.
        await session.setReplyHeaders([(506, "note", "Note", 3 * day + 3_600_000, 3 * day), (505, "scan", "Scan", 6 * day - 9_000, 6 * day),
                                       (504, "letter", "Letter", 2 * day, 3 * day - 1_000), (503, "scan", "Scan", 3 * day - 9_000, 3 * day),
                                       (502, "scan", "Scan", 2 * day - 9_000, 2 * day)].map {
            MessageHeaderDTO(uid: $0.0, messageId: "<\($0.1)>", from: "x", subject: $0.2, dateMs: $0.3, arrivedMs: $0.4)
        })
        _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
            .syncFolder(folderName: "INBOX")
        #expect(try ["monday", "tuesday", "late", "ahead"].map { try inboxUID(db, $0) } == [502, 503, 504, 506])
        #expect(try db.query(sql: "SELECT received_at_ms FROM messages WHERE uid = 505;").first?["received_at_ms"] as? Int64 == 6 * day - 9_000)
    }

    /// Tuesday's scan was deleted on the web, and Monday's was moved back into the inbox from the archive. It is Monday's, whichever
    /// folder its row waits in, and with no row of its own it gets a new one: in Tuesday's, deleting that again deleted Monday's.
    @Test(arguments: [true, false])
    func anEarlierScanDoesNotTakeTheRowOfALaterOneThatIsGone(isInArchive: Bool) async throws {
        let day: Int64 = 86_400_000
        let (db, session) = try leftBehind("""
            ('tuesday','p','a','old',20,'x','Scan',\(3 * day),'<scan>')\(isInArchive ? ",('monday','p','a','kept',4,'x','Scan',\(2 * day),'<scan>')" : "")
            """, reachedMs: day)
        await session.setReplyHeaders([MessageHeaderDTO(uid: 1000, messageId: "<scan>", from: "x", subject: "Scan", dateMs: 2 * day)])
        _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
            .syncFolder(folderName: "INBOX")
        #expect(try inboxUID(db, "tuesday") == nil && inboxUID(db, "monday") == (isInArchive ? 1000 : nil))
        #expect(try db.query(sql: "SELECT received_at_ms FROM messages WHERE uid = 1000;").first?["received_at_ms"] as? Int64 == 2 * day)
    }

    /// A mail that came directly and through a list is in the inbox twice, with one Message-ID and one title. Over POP3 both came back as
    /// new, unread, and the to-do on one could not be opened. As many as there were, they go in the order they came.
    @Test(arguments: [0, 1_000, 40_000, 100_000] as [Int64])
    func mailDeliveredTwiceKeepsBothRowsOverPOP3(apart: Int64) async throws {
        let day: Int64 = 86_400_000
        let (db, session) = try leftBehind("""
            ('direct','p','a','old',10,'x','Minutes',\(3 * day),'<twice>'),('list','p','a','old',11,'x','Minutes',\(3 * day + apart),'<twice>'),
            ('later','p','a','old',12,'x','Minutes',\(3 * day + 2 * apart),'<twice>')
            """, reachedMs: day)
        await session.setReplyHeaders([(503, 2 * apart), (502, apart), (501, 0)].map {
            MessageHeaderDTO(uid: $0.0, messageId: "<twice>", from: "x", subject: "Minutes", dateMs: 3 * day - 60_000, arrivedMs: 3 * day + $0.1 - 4_000)
        })
        _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
            .syncFolder(folderName: "INBOX")
        #expect(try ["direct", "list", "later"].map { try inboxUID(db, $0) } == [501, 502, 503])
    }

    /// A letter to oneself is in the inbox and in Sent, and the server writes its Received line some seconds before it files the mail: that
    /// second can be the one of the copy in Sent, whose row the inbox then showed, while the to-do stayed on the hidden one.
    @Test(arguments: [(1_000, 0), (3_000, -1_000), (4_000, 0), (8_000, 1_000), (60_000, 0)] as [(Int64, Int64)])
    func aLetterToOneselfKeepsItsInboxRowOverPOP3(filed: Int64, sent: Int64) async throws {
        let day: Int64 = 86_400_000
        let (db, session) = try leftBehind("""
            ('received','p','a','old',10,'x','Note',\(3 * day + filed),'<self>'),('sent','p','a','kept',4,'x','Note',\(3 * day + sent),'<self>')
            """, reachedMs: day, other: "Sent")
        await session.setReplyHeaders([MessageHeaderDTO(uid: 500, messageId: "<self>", from: "x", subject: "Note", dateMs: 3 * day, arrivedMs: 3 * day)])
        _ = try await SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
            .syncFolder(folderName: "INBOX")
        #expect(try inboxUID(db, "received") == 500 && inboxUID(db, "sent") == nil)
    }

    /// A mailbox that was received another way, with these rows waiting from then: in its inbox, `old`, and in another folder, `kept`.
    private func leftBehind(_ rows: String, reachedMs: Int64, other: String = "Archive") throws -> (SQLiteDatabase, SnapshotSession) {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','imap','r');
            INSERT INTO folders(id,profile_id,account_id,remote_folder,uidvalidity,special_use,history_reached_ms) VALUES
                ('old','p','a','\u{1}5\u{1}INBOX',7,'vanished',\(reachedMs)),('kept','p','a','\u{1}5\u{1}\(other)',7,'vanished',\(reachedMs));
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms,header_message_id) VALUES \(rows);
            """)
        return (db, SnapshotSession())
    }

    private func inboxUID(_ db: SQLiteDatabase, _ id: String) throws -> Int64? {
        try db.query(sql: "SELECT m.uid AS uid FROM messages m JOIN folders f ON f.id = m.folder_id WHERE m.id = ? AND f.remote_folder = 'INBOX';",
                     bindings: [id]).first?["uid"] as? Int64
    }

    /// The connection drops between the news of the new numbers and the new first page: the inbox was empty until it was back, and
    /// the person's own folders had lost its mail for good.
    @Test func aRenumberedFolderKeepsItsMailUntilTheNewPageIsHere() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        func mail(_ uid: UInt32, _ id: String?) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, messageId: id, from: "ann@example.test", subject: "Plan \(id ?? "")", dateMs: Int64(uid))
        }
        await session.setReplyHeaders([mail(9, "<a>"), mail(8, "<b>"), mail(7, nil)])
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func inbox() throws -> [String: Int64] {
            Dictionary(try db.query(sql: """
                SELECT m.id AS id, m.uid AS uid FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.remote_folder = 'INBOX';
                """).map { ($0["id"] as? String ?? "", $0["uid"] as? Int64 ?? 0) }, uniquingKeysWith: { first, _ in first })
        }
        let before = try inbox()
        let a = try #require(before.first { $0.value == 9 }?.key), b = try #require(before.first { $0.value == 8 }?.key)
        try db.execute(sql: """
            INSERT INTO mail_collections(id,profile_id,name,created_at_ms) VALUES('c','p','Trip',1);
            INSERT INTO mail_collection_items(collection_id,message_id,added_at_ms) SELECT 'c', id, 1 FROM messages WHERE uid IN (8, 9);
            INSERT INTO pending_flags(message_id,flag,value,previous,created_at_ms) VALUES('\(a)','read',1,0,1);
            UPDATE messages SET is_read = 1 WHERE id = '\(a)';
            """)

        await session.setValidity(43)
        await session.failHeaders(true)
        await #expect(throws: (any Error).self) { try await coordinator.syncFolder(folderName: "INBOX") }
        #expect(try inbox() == before)
        // A server that counts mail and lists none is not believed either.
        await session.failHeaders(false)
        await session.setReplyHeaders([])
        await session.setState(uidnext: 600, messages: 2, validity: 43)
        await #expect(throws: (any Error).self) { try await coordinator.syncFolder(folderName: "INBOX") }
        #expect(try inbox() == before)

        await session.setReplyHeaders([mail(501, "<a>")])
        #expect(try await coordinator.syncFolder(folderName: "INBOX").uidvalidityReset)
        // The change not sent yet stands over what the server says, and goes out with the new number.
        #expect(try inbox() == [a: 501])
        #expect(try db.query(sql: "SELECT is_read FROM messages WHERE id = ?;", bindings: [a]).first?["is_read"] as? Int64 == 1)
        // Older mail waits with its place in the person's folder; mail that cannot be told again does not.
        #expect(try db.query(sql: "SELECT id FROM messages;").count == 2)
        #expect(try await !coordinator.syncFolder(folderName: "INBOX").uidvalidityReset)
        await session.setReplyHeaders([mail(501, "<a>"), mail(500, "<b>")])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try inbox() == [a: 501, b: 500])
        #expect(try db.query(sql: "SELECT message_id FROM mail_collection_items;").count == 2)
    }

    /// The hidden folder goes with the last of its mail, or a server that renumbers again and again would leave one each time.
    @Test func nothingIsLeftOfARenumberedFolderWhoseMailIsAllBack() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        for round in UInt32(0)..<3 {
            await session.setValidity(43 + round)
            await session.setReplyHeaders([MessageHeaderDTO(uid: 9 + round, messageId: "<a>", from: "x", subject: "One", dateMs: 1)])
            _ = try await coordinator.syncFolder(folderName: "INBOX")
            #expect(try db.query(sql: "SELECT id FROM folders;").count == 1 && db.query(sql: "SELECT id FROM messages;").count == 1)
        }
    }

    /// The person has just read the last unread mail; the page asked for before that says otherwise. Written, it brought the number
    /// back until the sync was over.
    @Test func aChangeNotSentYetStandsOverTheServersAnswer() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        func page(_ flags: [String]) -> [MessageHeaderDTO] { [MessageHeaderDTO(uid: 9, messageId: "<a>", from: "x", subject: "One", dateMs: 1, flags: flags)] }
        await session.setReplyHeaders(page(["\\Flagged"]))
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func marks() throws -> [Int64?] {
            let row = try #require(db.query(sql: "SELECT is_read, is_starred FROM messages;").first)
            return [row["is_read"] as? Int64, row["is_starred"] as? Int64]
        }
        #expect(try marks() == [0, 1])
        try db.execute(sql: """
            UPDATE messages SET is_read = 1;
            INSERT INTO pending_flags(message_id,flag,value,previous,created_at_ms) SELECT id, 'read', 1, 0, 1 FROM messages;
            """)
        await session.setReplyHeaders(page([]))
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        // The star, which nobody touched here, follows.
        #expect(try marks() == [1, 0])
        try db.execute(sql: "DELETE FROM pending_flags;")
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try marks() == [0, 0])
    }

    /// One question says whether a folder has something new.
    @Test func aFolderThatHasNotMovedIsNotRead() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','qq','r');
            """)
        let session = SnapshotSession()
        await session.setHeaders(uids: [9])
        await session.setState(uidnext: 10, messages: 1)
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        #expect(try await coordinator.hasMoved(folderName: "Sent"))
        #expect(await session.headerReads == 0)
        _ = try await coordinator.syncFolder(folderName: "Sent", leavesRemovals: true)
        #expect(try await !coordinator.hasMoved(folderName: "Sent"))
        await session.setHeaders(uids: [9, 10])
        await session.setState(uidnext: 11, messages: 2)
        #expect(try await coordinator.hasMoved(folderName: "Sent"))
        #expect(try await coordinator.syncFolder(folderName: "Sent", leavesRemovals: true).messagesAdded == 1)
        await session.setState(uidnext: 11, messages: 2, validity: 43)
        #expect(try await coordinator.hasMoved(folderName: "Sent"))
        // A server that does not say where the folder stands.
        await session.setState(uidnext: 0, messages: 2)
        #expect(try await !coordinator.hasMoved(folderName: "Sent"))
    }

    /// Several messages are looked up in one go, and nothing is read for those that are not there. Where that cannot be done the newest
    /// page is read, and the caller hears that it need not ask for more.
    @Test func severalMessagesAreCachedByOneQuestion() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES('p','test','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES('a','p','gmail','r');
            """)
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: ProfileID(rawValue: "p"), accountId: AccountID(rawValue: "a"), session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func cached() throws -> [Int64] { try db.query(sql: "SELECT uid FROM messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 } }
        await session.setFindable([1, 2, 3].map { MessageHeaderDTO(uid: $0, messageId: "<\($0)@x>", from: "ann@example.test", subject: "Plan \($0)", dateMs: 1) })
        let reads = await session.headerReads
        #expect(try await coordinator.cacheMessages(folderName: "INBOX", messageIDs: ["<1@x>", "<3@x>", "<none@x>"]) == .complete)
        #expect(try cached() == [1, 3, 9])
        #expect(await session.headerReads == reads)
        // Something was found, and the server does not say what.
        await session.setFindable([MessageHeaderDTO(uid: 5, from: "", subject: "", dateMs: 0, isUnavailable: true)])
        #expect(try await coordinator.cacheMessages(folderName: "INBOX", messageIDs: ["<2@x>"]) == .partial)
        await session.setFindable(nil)
        #expect(try await coordinator.cacheMessages(folderName: "INBOX", messageIDs: ["<2@x>"]) == .newestPage)
        #expect(await session.headerReads == reads + 1)
    }

    /// Mail this app moved is looked up by its Message-ID and cached alone; a session without that lookup, and a folder
    /// the server renumbered, get the newest page read.
    @Test func oneMessageIsCachedByItsMessageID() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func cached() throws -> [Int64] {
            try db.query(sql: "SELECT m.uid AS uid FROM messages m JOIN folders f ON f.id = m.folder_id WHERE f.remote_folder = 'Archive' ORDER BY m.uid;")
                .compactMap { $0["uid"] as? Int64 }
        }
        await session.setFindable([MessageHeaderDTO(uid: 2, messageId: "<old@x>", from: "ann@example.test", subject: "Plan", dateMs: 1)])
        try await coordinator.cacheMessage(folderName: "Archive", messageID: "<old@x>")
        // The folder was never read: its newest page comes first.
        #expect(try cached() == [2, 9])
        let reads = await session.headerReads
        try await coordinator.cacheMessage(folderName: "Archive", messageID: "<none@x>")
        let after = await session.headerReads
        #expect(try cached() == [2, 9] && after == reads)

        await session.setValidity(43)
        try await coordinator.cacheMessage(folderName: "Archive", messageID: "<old@x>")
        #expect(try cached() == [9])
        await session.setFindable(nil)
        await session.setHeaders(uids: [9, 11])
        try await coordinator.cacheMessage(folderName: "Archive", messageID: "<old@x>")
        #expect(try cached() == [9, 11])
    }

    /// The automatic-reply mark is kept with the row, and a refresh by an engine that does not say leaves it.
    @Test func theAutomaticReplyMarkIsKept() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        func header(_ uid: UInt32, _ mark: Bool?) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, from: "ann@example.test", subject: "Away", dateMs: 1, isAutoReply: mark)
        }
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func marks() throws -> [Int64?] { try db.query(sql: "SELECT auto_reply FROM messages ORDER BY uid;").map { $0["auto_reply"] as? Int64 } }
        await session.setReplyHeaders([header(1, true), header(2, false), header(3, nil)])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try marks() == [1, 0, nil])
        await session.setReplyHeaders([header(1, nil), header(2, nil), header(3, true)])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try marks() == [1, 0, 1])
        let back = try JSONDecoder().decode(MessageHeaderDTO.self, from: JSONEncoder().encode(header(1, true)))
        #expect(back.isAutoReply == true)
        let old = try JSONDecoder().decode(MessageHeaderDTO.self, from: Data(#"{"uid":1,"from":"a","subject":"s","dateMs":1,"flags":[],"sizeBytes":0}"#.utf8))
        #expect(old.isAutoReply == nil)
    }

    /// Whom a mail asks to tell, whether somebody has, and whether it is a report itself. The header is read at every sync and does not
    /// take back what the body or another program said since.
    @Test func whatIsKnownOfReceiptsIsKept() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        func rows() throws -> [String] {
            try db.query(sql: """
                SELECT replace(COALESCE(asks_receipt, 'NULL'), char(10), '+') || '|' || receipt_sent || '|' || COALESCE(report, 'NULL') || '|' || COALESCE(category, 'NULL') AS line
                FROM messages ORDER BY uid;
                """).compactMap { $0["line"] as? String }
        }
        func header(_ uid: UInt32, asks: [String]?, flags: [String] = [], report: String?, category: String?) -> MessageHeaderDTO {
            MessageHeaderDTO(uid: uid, from: "ann@example.test", subject: "Plan", dateMs: 1, flags: flags, category: category, asksReceipt: asks, report: report)
        }
        await session.setReplyHeaders([
            header(1, asks: ["a@x", "b@x"], report: "", category: ""), header(2, asks: [], flags: ["$mdnsent"], report: "receipt", category: "notification"),
            header(3, asks: nil, report: nil, category: nil),
            // Exchange's list knows a report by its class, and has no categories.
            header(4, asks: nil, report: "delivery", category: nil),
        ])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try rows() == ["a@x+b@x|0||", "|1|receipt|notification", "NULL|0|NULL|NULL", "NULL|0|delivery|notification"])

        // The body has said of the first that it is a receipt, and of the third what it asks. Another program answered the first.
        try db.execute(sql: """
            UPDATE messages SET (report, category) = ('receipt', 'notification') WHERE uid = 1;
            UPDATE messages SET (report, asks_receipt) = ('', 'c@x') WHERE uid = 3;
            """)
        await session.setReplyHeaders([
            header(1, asks: ["a@x", "b@x"], flags: [MessageHeaderDTO.receiptSentFlag], report: "", category: ""), header(2, asks: [], report: "receipt", category: "notification"),
            header(3, asks: nil, report: nil, category: nil), header(4, asks: nil, report: "delivery", category: nil),
        ])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try rows() == ["a@x+b@x|1|receipt|notification", "|1|receipt|notification", "c@x|0||NULL", "NULL|0|delivery|notification"])

        let sent = header(1, asks: ["a@x"], flags: [MessageHeaderDTO.receiptSentFlag], report: "receipt", category: "")
        let back = try JSONDecoder().decode(MessageHeaderDTO.self, from: JSONEncoder().encode(sent))
        #expect(back == sent && back.isReceipt && back.isReceiptSent && back.asksReceipt == ["a@x"])
        let old = try JSONDecoder().decode(MessageHeaderDTO.self, from: Data(#"{"uid":1,"from":"a","subject":"s","dateMs":1,"flags":[],"sizeBytes":0}"#.utf8))
        #expect(old.asksReceipt == nil && old.report == nil && !old.isReceipt && !old.isReceiptSent)
    }

    /// The engine's category is kept with the row. A header without one (an older MailCore) leaves NULL, and a later
    /// refresh without one keeps what a refresh with one wrote.
    @Test func categoryIsKeptAndNotErasedByAnEngineWithoutOne() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        await session.setReplyHeaders([
            MessageHeaderDTO(uid: 1, from: "ann@example.test", subject: "Plan", dateMs: 1, category: ""),
            MessageHeaderDTO(uid: 2, from: "news@example.test", subject: "Weekly", dateMs: 2, isBulk: true, category: "subscription"),
            MessageHeaderDTO(uid: 3, from: "old@example.test", subject: "Old engine", dateMs: 3),
        ])
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func category(_ uid: Int64) throws -> String? {
            try #require(db.query(sql: "SELECT category FROM messages WHERE uid = ?;", bindings: [uid]).first)["category"] as? String
        }
        #expect(try category(1) == "")
        #expect(try category(2) == "subscription")
        #expect(try category(3) == nil)

        await session.setReplyHeaders([
            MessageHeaderDTO(uid: 1, from: "ann@example.test", subject: "Plan", dateMs: 1, category: ""),
            MessageHeaderDTO(uid: 2, from: "news@example.test", subject: "Weekly", dateMs: 2, isBulk: true),
            MessageHeaderDTO(uid: 3, from: "old@example.test", subject: "Old engine", dateMs: 3, category: "notification"),
        ])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try category(2) == "subscription")
        #expect(try category(3) == "notification")
    }

    @Test func headerCategoryDecodesWhenPresentOnly() throws {
        let withCategory = try JSONDecoder().decode(MessageHeaderDTO.self, from: Data(#"{"uid":1,"from":"a","subject":"s","dateMs":1,"flags":[],"sizeBytes":0,"category":""}"#.utf8))
        let without = try JSONDecoder().decode(MessageHeaderDTO.self, from: Data(#"{"uid":1,"from":"a","subject":"s","dateMs":1,"flags":[],"sizeBytes":0}"#.utf8))
        #expect(withCategory.category == "")
        #expect(without.category == nil)
        let reencoded = try JSONDecoder().decode(MessageHeaderDTO.self, from: JSONEncoder().encode(MessageHeaderDTO(uid: 1, from: "a", subject: "s", dateMs: 1, category: "notification")))
        #expect(reencoded.category == "notification")
    }
}
