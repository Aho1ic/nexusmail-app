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
    func setFlags(_ flags: [String]) { headers[0] = MessageHeaderDTO(uid: 9, from: "sender@example.test", subject: "Synthetic", dateMs: 1, flags: flags) }
    func listFolders() async throws -> [FolderDTO] { [FolderDTO(name: "INBOX")] }
    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) { selections += 1; return (42, 10) }
    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] { headerReads += 1; return headers }
    func fetchBatch(folder: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] { [] }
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

        // A full window says nothing about UIDs below it.
        #expect(SyncCoordinator.expunged(cached: [1, 2, 10, 11, 12], window: [10, 12], limit: 2) == [11])
        // An empty answer never empties the cache.
        #expect(SyncCoordinator.expunged(cached: [1, 2], window: [], limit: 50).isEmpty)
        #expect(SyncCoordinator.expunged(cached: [5, 7], window: [5, 7, 8], limit: 50).isEmpty)
    }
}
