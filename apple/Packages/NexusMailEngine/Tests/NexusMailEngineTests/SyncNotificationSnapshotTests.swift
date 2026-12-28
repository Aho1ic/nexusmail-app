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
    func setState(uidnext: UInt32, messages: UInt32) { state = (uidnext, messages) }
    func folderState(name: String) async throws -> FolderStateDTO {
        guard let state else {
            let selected = try await selectFolder(name: name)
            return FolderStateDTO(uidvalidity: selected.uidvalidity, uidnext: selected.uidnext, messages: nil)
        }
        selections += 1
        return FolderStateDTO(uidvalidity: 42, uidnext: state.uidnext, messages: state.messages)
    }
    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] { headerReads += 1; return headers }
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

    /// Two ways into a mailbox need not write a header alike.
    @Test func theSameMailIsKnownAgain() {
        func same(_ header: MessageHeaderDTO, _ subject: String, from: String = "Ann <ann@x.test>", at ms: Int64 = 1_000_000) -> Bool {
            SyncCoordinator.isSameMail(header, subject: subject, from: from, receivedAtMs: ms)
        }
        let header = MessageHeaderDTO(uid: 1, messageId: "<1>", from: "\"Ann B\" <Ann@x.test>", subject: "Re: a  long subject", dateMs: 1_060_000)
        #expect(same(header, "Re: a long\r\n subject", at: 0))
        #expect(same(header, "=?utf-8?q?undecoded?="))
        #expect(!same(header, "Another", at: 0) && !same(header, "Another", from: "ben@x.test"))
        #expect(LeftBehindFolder.formerName(LeftBehindFolder.prefix(atMs: 5) + "Sent Items") == "Sent Items")
        #expect(LeftBehindFolder.parse(LeftBehindFolder.prefix(atMs: 5) + "INBOX")?.atMs == 5 && LeftBehindFolder.parse("INBOX") == nil)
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
        #expect(try db.query(sql: "SELECT message_id FROM messages_fts;").count == 1)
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
        #expect(try db.query(sql: "SELECT message_id FROM messages_fts;").count == 2)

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

    /// A folder the server renumbered is read again from the start: a snooze and a to-do on its mail wait for the new
    /// copy instead of going with the old one.
    @Test func aRenumberedFolderKeepsWhatWasSetOnItsMail() async throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID()
        let account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health) VALUES (?, ?, 'qq', 'synthetic-ref', 'healthy');", bindings: [account.rawValue, profile.rawValue])
        let session = SnapshotSession()
        await session.setReplyHeaders([MessageHeaderDTO(uid: 9, messageId: "<a@x>", from: "ann@example.test", subject: "Plan", dateMs: 1)])
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let old = try #require(db.query(sql: "SELECT id FROM messages;").first?["id"] as? String)
        try db.executeStatement(sql: "INSERT INTO mail_snoozes (message_id, account_id, until_ms, created_at_ms) VALUES (?, ?, 5, 1);", bindings: [old, account.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_todos (id, account_id, message_id, title, created_at_ms) VALUES ('t', ?, ?, 'Pay', 1);", bindings: [account.rawValue, old])
        await session.setValidity(43)
        #expect(try await coordinator.syncFolder(folderName: "INBOX").uidvalidityReset)
        for table in ["mail_snoozes_waiting", "mail_todos"] {
            let row = try #require(db.query(sql: "SELECT header_message_id FROM \(table);").first)
            #expect(row["header_message_id"] as? String == "<a@x>")
        }
        let new = try #require(db.query(sql: "SELECT id FROM messages;").first?["id"] as? String)
        #expect(new != old)
        try MailReminderLinks.link(db: db) { _, copies in copies.indices.first }
        #expect(try db.query(sql: "SELECT message_id FROM mail_snoozes;").first?["message_id"] as? String == new)
        #expect(try db.query(sql: "SELECT message_id FROM mail_todos;").first?["message_id"] as? String == new)
        #expect(try db.query(sql: "SELECT id FROM mail_snoozes_waiting;").isEmpty)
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
        func cached() throws -> [Int64] { try db.query(sql: "SELECT uid FROM messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 } }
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
