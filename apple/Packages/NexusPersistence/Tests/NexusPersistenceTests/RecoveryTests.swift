import Testing
import Foundation
import NexusCore
@testable import NexusPersistence

@Suite("Migration & Database Tests")
struct MigrationTests {
    @Test func migrationsApplyIdempotently() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }

        // First application
        try MigrationRunner.apply(db: db)
        let tables1 = try db.query(sql: "SELECT name FROM sqlite_master WHERE type='table';")
        let names1 = Set(tables1.compactMap { $0["name"] as? String })
        #expect(names1.contains("profiles"))
        #expect(names1.contains("drafts"))
        #expect(names1.contains("messages"))

        // Second application (idempotency check)
        try MigrationRunner.apply(db: db)
        let tables2 = try db.query(sql: "SELECT name FROM sqlite_master WHERE type='table';")
        let names2 = Set(tables2.compactMap { $0["name"] as? String })
        #expect(names1 == names2)
    }
}

@Suite("Profile Isolation Tests")
struct ProfilePersistenceIsolationTests {
    @Test func crossProfileDraftsCannotBeQueried() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try MigrationRunner.apply(db: db)

        let profileA = ProfileID()
        let profileB = ProfileID()

        try db.executeStatement(
            sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, ?, ?, ?);",
            bindings: [profileA.rawValue, "Personal A", ProfileKind.localA.rawValue, Int64(1000)]
        )
        try db.executeStatement(
            sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, ?, ?, ?);",
            bindings: [profileB.rawValue, "Official B", ProfileKind.officialB.rawValue, Int64(1000)]
        )

        let repoA = DraftRepository(db: db, profileId: profileA)
        let repoB = DraftRepository(db: db, profileId: profileB)

        let draftA = DraftEntity(
            profileId: profileA,
            toRecipients: "secret@example.com",
            subject: "Confidential A",
            bodyText: "Only for A"
        )
        try repoA.saveDraft(draftA)

        // Query from Repo A: must find
        let fetchedA = try repoA.fetchDraft(id: draftA.id)
        #expect(fetchedA != nil)
        #expect(fetchedA?.subject == "Confidential A")

        // Query from Repo B: MUST NOT find
        let fetchedB = try repoB.fetchDraft(id: draftA.id)
        #expect(fetchedB == nil)

        let listB = try repoB.listDrafts()
        #expect(listB.isEmpty)
    }
}

@Suite("Draft Durability & Outbox Recovery Tests")
struct DraftRecoveryTests {
    @Test func draftAndUnknownOutcomeSurvivesRestart() throws {
        let tempDir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let dbPath = tempDir.appendingPathComponent("nexusmail_test.sqlite").path
        let profileID = ProfileID()
        let draftID = DraftID()

        // 1. First session: create draft and move to resultUnknown
        do {
            let db = try SQLiteDatabase(path: dbPath)
            try MigrationRunner.apply(db: db)

            try db.executeStatement(
                sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, ?, ?, ?);",
                bindings: [profileID.rawValue, "Work", ProfileKind.localA.rawValue, Int64(1000)]
            )

            let repo = DraftRepository(db: db, profileId: profileID)
            let draft = DraftEntity(
                id: draftID,
                profileId: profileID,
                state: .queued,
                toRecipients: "client@example.com",
                subject: "Invoice #123",
                bodyText: "Please see attached"
            )
            try repo.saveDraft(draft)
            try repo.updateState(id: draftID, to: .sending)
            try repo.updateState(id: draftID, to: .resultUnknown(lastAttemptMs: 5000))

            db.close()
        }

        // 2. Second session (simulated restart): re-open database file
        do {
            let db = try SQLiteDatabase(path: dbPath)
            defer { db.close() }

            let repo = DraftRepository(db: db, profileId: profileID)
            let recovered = try repo.fetchDraft(id: draftID)

            #expect(recovered != nil)
            #expect(recovered?.subject == "Invoice #123")
            #expect(recovered?.state == .resultUnknown(lastAttemptMs: 5000))

            // Invariant: Unsent draft with unknown state is NOT lost and NOT auto-dispatched
            #expect(!recovered!.state.canAutoDispatch)
        }
    }
}

@Suite("BlobStore Durability & LRU Eviction Tests")
struct BlobStoreTests {
    @Test func lruEvictionPurgesCacheItemsButProtectsDurableItems() throws {
        let tempDir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let store = try BlobStore(rootDirectory: tempDir, maxCacheBytes: 100 * 1024)

        // 1. Store durable draft attachment (Must NEVER be evicted)
        let durableData = Data(repeating: 0xAA, count: 5000)
        let durableKey = "draft_attachment_001.pdf"
        _ = try store.store(data: durableData, key: durableKey, durability: .durable)

        // 2. Store multiple LRU cache items (total 40 KB)
        for i in 1...4 {
            let cacheData = Data(repeating: UInt8(i), count: 10_000)
            _ = try store.store(data: cacheData, key: "cached_img_\(i).png", durability: .lruCache)
        }

        // 3. Evict cache to target 15 KB (should free ~25 KB of LRU files)
        let freed = try store.evictCacheToTarget(targetBytes: 15_000)
        #expect(freed >= 20_000)

        // 4. Verify Durable draft attachment is 100% INTACT!
        let retrievedDurable = store.retrieve(key: durableKey, durability: .durable)
        #expect(retrievedDurable != nil)
        #expect(retrievedDurable?.count == 5000)
    }
}

@Suite("FTS Full-Text Search Tests")
struct FTSSearchTests {
    @Test func ftsIndexesAndSearchesMessages() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try MigrationRunner.apply(db: db)

        let profileID = ProfileID()
        try db.executeStatement(
            sql: "INSERT INTO messages_fts (message_id, profile_id, subject, snippet) VALUES (?, ?, ?, ?);",
            bindings: ["msg_01", profileID.rawValue, "Your Security Verification Code", "Code is 123456"]
        )
        try db.executeStatement(
            sql: "INSERT INTO messages_fts (message_id, profile_id, subject, snippet) VALUES (?, ?, ?, ?);",
            bindings: ["msg_02", profileID.rawValue, "Weekly Newsletter", "Top news this week"]
        )

        // Search for "Verification"
        let rows = try db.query(
            sql: "SELECT message_id FROM messages_fts WHERE messages_fts MATCH 'Verification';"
        )
        #expect(rows.count == 1)
        #expect((rows.first?["message_id"] as? String) == "msg_01")

        // Search for "Newsletter"
        let rows2 = try db.query(
            sql: "SELECT message_id FROM messages_fts WHERE messages_fts MATCH 'Newsletter';"
        )
        #expect(rows2.count == 1)
        #expect((rows2.first?["message_id"] as? String) == "msg_02")
    }
}
