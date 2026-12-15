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
    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) { selections += 1; return (42, 10) }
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
        #expect(summary.messagesRemoved == 2)
        #expect(try cached() == [5, 7])
        #expect(try db.query(sql: "SELECT message_id FROM messages_fts;").count == 2)

        // A short window is not the whole folder until the server confirms it: a SEARCH that answered with only part
        // of the range (here just 7) leaves the rest, which the server still returns by UID.
        await session.setHeaders(uids: [7])
        await session.setServer([5, 7])
        let partial = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(partial.messagesRemoved == 0)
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

        // A sync that does not know the address keeps the mark; \Answered set here stays set.
        try db.executeStatement(sql: "UPDATE messages SET is_answered = 1 WHERE uid = 2;")
        let unknowing = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session)
        _ = try await unknowing.syncFolder(folderName: "INBOX")
        #expect(try row(1)["to_me"] as? Int64 == 1)
        #expect(try row(2)["is_answered"] as? Int64 == 1)
    }
}
