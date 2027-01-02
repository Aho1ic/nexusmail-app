import Testing
import Foundation
import NexusCore
@testable import NexusPersistence

@Suite("Migration & Database Tests")
struct MigrationTests {
    /// Two branches bring a migration each, and the higher number may be released first: the lower one still runs on a device
    /// that has had the higher, and nothing runs twice.
    @Test func aMigrationThatComesAfterAHigherOneStillRuns() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
        // And 48 and 73, which add a column to its table.
        let late: Set<Int> = [42, 48, 73]
        for migration in MigrationRunner.allMigrations where !late.contains(migration.version) {
            for statement in migration.upSQL { try db.execute(sql: statement) }
            try db.executeStatement(
                sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name]
            )
        }
        func versions() throws -> [Int64] {
            try db.query(sql: "SELECT version FROM schema_migrations ORDER BY version;").compactMap { $0["version"] as? Int64 }
        }
        let all = MigrationRunner.allMigrations.map { Int64($0.version) }.sorted()
        #expect(try versions() == all.filter { !late.contains(Int($0)) } && all.contains { $0 > 42 && !late.contains(Int($0)) })

        try MigrationRunner.apply(db: db)
        #expect(try versions() == all)
        #expect(try db.query(sql: "SELECT name FROM sqlite_master WHERE name = 'mail_receiving_state';").count == 1)
        #expect(try db.query(sql: "SELECT version FROM schema_migrations WHERE applied_at_ms != 1;").compactMap { $0["version"] as? Int64 }.sorted() == [42, 48, 73])
        try MigrationRunner.apply(db: db)
        #expect(try versions() == all)
        #expect(Set(all).count == all.count)
    }

    /// Every look for a Message-ID, and the one for mail that several mailboxes have, reads the one index.
    @Test func messageIDsHaveOneIndexWithTheirMailbox() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try MigrationRunner.apply(db: db)
        let indexes = try db.query(sql: "SELECT name FROM sqlite_master WHERE type = 'index' AND sql LIKE '%header_message_id%' AND tbl_name = 'messages';")
        #expect(indexes.compactMap { $0["name"] as? String } == ["idx_messages_copies"])
        func plan(_ sql: String) throws -> String {
            try db.query(sql: "EXPLAIN QUERY PLAN " + sql).compactMap { $0["detail"] as? String }.joined(separator: "\n")
        }
        #expect(try plan("SELECT id FROM messages WHERE header_message_id = 'x';").contains("idx_messages_copies"))
        #expect(try plan("""
            SELECT header_message_id FROM messages WHERE header_message_id != '' GROUP BY header_message_id
            HAVING MIN(account_id) != MAX(account_id);
            """).contains("COVERING INDEX idx_messages_copies"))
    }

    /// The database of 1.0.2 (926), which had 51 of them, and those of the builds 1171 and 1183: each comes up with what is in it.
    @Test(arguments: [51, 64, 72]) func theDatabasesPeopleHaveComeUp(version: Int) throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
        for migration in MigrationRunner.allMigrations where migration.version <= version {
            for statement in migration.upSQL { try db.execute(sql: statement) }
            try db.executeStatement(
                sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name]
            )
        }
        try db.execute(sql: """
            PRAGMA foreign_keys = ON;
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES ('p','P','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES ('a','p','qq','a');
            INSERT INTO folders(id,profile_id,account_id,remote_folder,uidvalidity,paged_to_uid) VALUES ('in','p','a','INBOX',42,3),('f','p','a','展会',42,1);
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms) VALUES ('m','p','a','in',3,'s@x.test','S',5);
            """)
        if version >= 54 {
            try db.execute(sql: "INSERT INTO pending_rule_actions(message_id,account_id,action,created_at_ms) VALUES ('m','a','archive',1);")
        }

        try MigrationRunner.apply(db: db)
        // A mailbox goes on receiving, and says when its last mail came; what a rule has yet to do is still to be done, by no rule known.
        let box = try #require(try db.query(sql: "SELECT stopped_ms, last_mail_ms FROM mail_accounts;").first)
        #expect(box["stopped_ms"] as? Int64 == 0 && box["last_mail_ms"] as? Int64 == 5)
        if version >= 54 { #expect(try db.query(sql: "SELECT rule_id FROM pending_rule_actions;").first?["rule_id"] as? String == "") }
        #expect(try db.query(sql: "SELECT MAX(version) AS n, COUNT(*) AS total FROM schema_migrations;").first?["n"] as? Int64 == 77)
        let mail = try #require(try db.query(sql: """
            SELECT m.subject AS subject, m.is_found AS found, f.paged_to_uid AS paged, f.moved_to_ms AS moved
            FROM messages m JOIN folders f ON f.id = m.folder_id;
            """).first)
        #expect(mail["subject"] as? String == "S" && mail["paged"] as? Int64 == 3 && mail["moved"] as? Int64 == 0)
        // Whatever brought it, it counted until now, and does so still.
        #expect(mail["found"] as? Int64 == 0)
        // Of mail from before, nobody knows whether it asks for a receipt or is one: not that it does not.
        let old = try #require(try db.query(sql: "SELECT asks_receipt, report, receipt_sent FROM messages;").first)
        #expect(old["asks_receipt"] as? String == nil && old["report"] as? String == nil && old["receipt_sent"] as? Int64 == 0)
        try db.execute(sql: """
            INSERT INTO mail_receipts(id,account_id,mailbox,from_addr,subject,received_at_ms,state,decided_at_ms,updated_at_ms)
                VALUES ('r','a','qq:me@example.test','s@x.test','S',5,'sent',6,6);
            INSERT INTO mail_reports(account_id,message_key,from_addr,kind,at_ms) VALUES ('a','<k@x.test>','s@x.test','receipt',7);
            """)

        // What waits goes with the mail, the folder and the mailbox it is about.
        try db.execute(sql: """
            INSERT INTO pending_departures(message_id,account_id,destination,folder_id,created_at_ms) VALUES ('m','a','folder','f',1);
            INSERT INTO notice_actions(id,account_id,message_key,action,created_at_ms) VALUES ('n','a','a|42|3','archive',1);
            """)
        #expect(try db.query(sql: "SELECT stage, words, message_digest FROM notice_actions;").first?["stage"] as? String == "asked")
        #expect(try db.query(sql: "SELECT tries FROM pending_departures;").first?["tries"] as? Int64 == 0)
        try db.execute(sql: "DELETE FROM folders WHERE id = 'f';")
        #expect(try db.query(sql: "SELECT 1 FROM pending_departures;").isEmpty)
        try db.execute(sql: "INSERT INTO pending_departures(message_id,account_id,destination,created_at_ms) VALUES ('m','a','archive',1);")
        try db.execute(sql: "DELETE FROM messages WHERE id = 'm';")
        #expect(try db.query(sql: "SELECT 1 FROM pending_departures;").isEmpty)
        // A receipt that came says what it says after its mail was deleted.
        #expect(try db.query(sql: "SELECT 1 FROM mail_reports;").count == 1)
        try db.execute(sql: "DELETE FROM mail_accounts WHERE id = 'a';")
        #expect(try db.query(sql: "SELECT 1 FROM mail_receipts UNION ALL SELECT 1 FROM mail_reports;").isEmpty)
        #expect(try db.query(sql: "SELECT 1 FROM notice_actions;").isEmpty)
    }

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

    /// A read that ends on an error gives the rows before it. Whoever needs all or nothing can say so.
    @Test func aReadThatStopsHalfWaySaysSoWhenAsked() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        // The smallest integer has no absolute value.
        let sql = "SELECT abs(value) AS n FROM json_each('[1, 2, -9223372036854775808, 3]');"
        #expect(try db.query(sql: sql).compactMap { $0["n"] as? Int64 } == [1, 2])
        #expect(throws: PlatformError.self) { try db.query(sql: sql, complete: true) }
        #expect(try db.query(sql: "SELECT value FROM json_each('[1, 2]');", complete: true).count == 2)
    }

    /// Snoozes keep the table earlier versions know, and to-dos set before they had a Message-ID get their message's.
    @Test func snoozesAndToDosKeepTheirMessageAcrossTheUpgrade() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
        for migration in MigrationRunner.allMigrations where migration.version <= 36 {
            for statement in migration.upSQL { try db.execute(sql: statement) }
            try db.executeStatement(
                sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name]
            )
        }
        try db.execute(sql: """
            INSERT INTO profiles (id, name, kind, created_at_ms) VALUES ('p', 'P', 'local_a', 1);
            INSERT INTO mail_accounts (id, profile_id, provider, credential_ref) VALUES ('a', 'p', 'qq', 'r');
            INSERT INTO folders (id, profile_id, account_id, remote_folder, uidvalidity) VALUES ('f', 'p', 'a', 'INBOX', 42);
            INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, header_message_id)
                VALUES ('m', 'p', 'a', 'f', 1, 'ann@example.test', 'Plan', 1, '<m@x>');
            INSERT INTO mail_snoozes (message_id, account_id, until_ms, created_at_ms) VALUES ('m', 'a', 500, 100);
            INSERT INTO mail_todos (id, account_id, message_id, title, created_at_ms) VALUES ('t', 'a', 'm', 'Pay', 1), ('u', 'a', NULL, 'Call', 1);
            """)
        try MigrationRunner.apply(db: db)

        let snooze = try #require(db.query(sql: "SELECT * FROM mail_snoozes;").first)
        #expect(snooze["message_id"] as? String == "m" && snooze["until_ms"] as? Int64 == 500 && snooze["returned_at_ms"] == nil)
        let todos = try db.query(sql: "SELECT header_message_id FROM mail_todos ORDER BY id;").compactMap { $0["header_message_id"] as? String }
        #expect(todos == ["<m@x>", ""])

        // Let go of, both outlive the row.
        func detach() throws -> Bool { try MailReminderLinks.detach(db: db, messagesWhere: "id = ?", bindings: ["m"], to: "f") }
        #expect(try detach())
        #expect(try !detach())
        try db.execute(sql: "DELETE FROM messages;")
        let kept = try #require(db.query(sql: "SELECT * FROM mail_snoozes_waiting;").first)
        #expect(kept["id"] as? String == "m" && kept["header_message_id"] as? String == "<m@x>" && kept["folder_id"] as? String == "f")
        #expect(kept["sender"] as? String == "ann@example.test" && kept["subject"] as? String == "Plan")
        #expect(kept["until_ms"] as? Int64 == 500 && kept["created_at_ms"] as? Int64 == 100)

        // What a version before these migrations asks and writes, should the person go back to one: the inbox is not
        // empty while a snooze waits, and mail can be put away.
        try db.execute(sql: """
            INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms)
                VALUES ('n', 'p', 'a', 'f', 2, 'ann@example.test', 'New', 1), ('o', 'p', 'a', 'f', 3, 'ann@example.test', 'Old', 1);
            INSERT INTO mail_snoozes (message_id, account_id, until_ms, created_at_ms) VALUES ('o', 'a', 500, 100);
            """)
        let inbox = try db.query(sql: "SELECT m.id FROM messages m WHERE m.id NOT IN (SELECT message_id FROM mail_snoozes);")
        #expect(inbox.compactMap { $0["id"] as? String } == ["n"])
    }

    /// Nothing in the database takes a note away: not its mail, nor its mailbox, should a version that knows of no notes remove it.
    @Test func notesOutliveTheirMailAndTheirMailbox() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
        for migration in MigrationRunner.allMigrations where migration.version <= 42 {
            for statement in migration.upSQL { try db.execute(sql: statement) }
            try db.executeStatement(
                sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name]
            )
        }
        try db.execute(sql: """
            INSERT INTO profiles (id, name, kind, created_at_ms) VALUES ('p', 'P', 'local_a', 1);
            INSERT INTO mail_accounts (id, profile_id, provider, credential_ref) VALUES ('a', 'p', 'qq', 'r');
            INSERT INTO folders (id, profile_id, account_id, remote_folder) VALUES ('f', 'p', 'a', 'INBOX');
            INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, header_message_id)
                VALUES ('m', 'p', 'a', 'f', 1, 'ann@example.test', 'Plan', 1, '<m@x>');
            """)
        try MigrationRunner.apply(db: db)
        try db.execute(sql: """
            INSERT INTO mail_notes (id, account_id, mailbox, header_message_id, from_addr, subject, received_at_ms, text, created_at_ms, updated_at_ms)
                VALUES ('n', 'a', 'qq:me@x', '<m@x>', 'ann@example.test', 'Plan', 1, 'mine', 1, 1);
            DELETE FROM messages;
            """)
        #expect(try db.query(sql: "SELECT account_id FROM mail_notes;").first?["account_id"] as? String == "a")
        try db.execute(sql: "DELETE FROM mail_accounts;")
        let note = try #require(db.query(sql: "SELECT * FROM mail_notes;").first)
        #expect(note["text"] as? String == "mine" && note["account_id"] == nil && note["mailbox"] as? String == "qq:me@x")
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

@Suite("Migrations over data that is there")
struct FilledMigrationTests {
    /// To-dos keep everything across the new table, and get their message's sender and subject; one can then be of no mailbox.
    @Test func toDosKeepEverythingWhenTheyNeedNoMailbox() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
        for migration in MigrationRunner.allMigrations where migration.version <= 40 {
            for statement in migration.upSQL { try db.execute(sql: statement) }
            try db.executeStatement(
                sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name]
            )
        }
        try db.execute(sql: """
            INSERT INTO profiles (id, name, kind, created_at_ms) VALUES ('p', 'P', 'local_a', 1);
            INSERT INTO mail_accounts (id, profile_id, provider, credential_ref) VALUES ('a', 'p', 'qq', 'r');
            INSERT INTO folders (id, profile_id, account_id, remote_folder, uidvalidity) VALUES ('f', 'p', 'a', 'INBOX', 42);
            INSERT INTO messages (id, profile_id, account_id, folder_id, uid, from_addr, subject, received_at_ms, header_message_id)
                VALUES ('m', 'p', 'a', 'f', 1, 'ann@example.test', 'Plan', 1, '<m@x>');
            INSERT INTO mail_todos (id, account_id, message_id, title, due_at_ms, done_at_ms, created_at_ms, header_message_id, waiting_folder_id, waiting_tries)
                VALUES ('t', 'a', 'm', 'Pay', 5, NULL, 1, '<m@x>', NULL, NULL), ('u', 'a', NULL, 'Call', NULL, 7, 2, '<u@x>', 'f', 3);
            """)
        try MigrationRunner.apply(db: db)
        let rows = try db.query(sql: "SELECT * FROM mail_todos ORDER BY id;")
        #expect(rows.map { $0["title"] as? String } == ["Pay", "Call"] && rows.map { $0["account_id"] as? String } == ["a", "a"])
        #expect(rows[0]["from_addr"] as? String == "ann@example.test" && rows[0]["subject"] as? String == "Plan" && rows[0]["due_at_ms"] as? Int64 == 5)
        #expect(rows.map { $0["offer"] as? String } == ["Pay", "Call"])
        #expect(rows[1]["from_addr"] as? String == "" && rows[1]["done_at_ms"] as? Int64 == 7 && rows[1]["header_message_id"] as? String == "<u@x>")
        #expect(rows[1]["waiting_folder_id"] as? String == "f" && rows[1]["waiting_tries"] as? Int64 == 3)
        try db.execute(sql: "INSERT INTO mail_todos (id, title, created_at_ms) VALUES ('own', 'Book', 3);")
        // Still tied to what they are of: the mail's row and the mailbox.
        try db.execute(sql: "DELETE FROM messages;")
        #expect(try db.query(sql: "SELECT message_id FROM mail_todos WHERE id = 't';").first?["message_id"] as? String == nil)
        try db.execute(sql: "DELETE FROM mail_accounts;")
        #expect(try db.query(sql: "SELECT id FROM mail_todos;").compactMap { $0["id"] as? String } == ["own"])
    }

    /// To-dos from before several devices kept them as one get times that beat no change made since: the time that is known for
    /// what there is a sign of, and the earliest there can be for the rest. A clock that was ahead is not believed.
    @Test func toDosGetTimesThatBeatNoLaterChange() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
        for migration in MigrationRunner.allMigrations where migration.version <= 44 {
            for statement in migration.upSQL { try db.execute(sql: statement) }
            try db.executeStatement(
                sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name]
            )
        }
        let far = Int64(4_000_000_000_000)
        try db.execute(sql: """
            INSERT INTO profiles (id, name, kind, created_at_ms) VALUES ('p', 'P', 'local_a', 1);
            INSERT INTO mail_accounts (id, profile_id, provider, credential_ref) VALUES ('a', 'p', 'qq', 'r');
            INSERT INTO mail_todos (id, account_id, offer, title, due_at_ms, done_at_ms, created_at_ms) VALUES
                ('as offered', 'a', 'Pay', 'Pay', 90, NULL, 50), ('reworded', 'a', 'Pay', 'Pay Ann', NULL, 70, 50),
                ('own', NULL, '', 'Book', NULL, NULL, 60), ('ahead', NULL, '', 'Call', NULL, \(far), \(far)), ('zero', NULL, '', 'Ask', NULL, NULL, 0);
            """)
        let before = Int64(Date().timeIntervalSince1970 * 1000)
        try MigrationRunner.apply(db: db)
        let rows = try Dictionary(uniqueKeysWithValues: db.query(sql: "SELECT * FROM mail_todos;").map { ($0["id"] as? String ?? "", $0) })
        func times(_ id: String) -> [Int64?] { ["title_changed_ms", "due_changed_ms", "done_changed_ms"].map { rows[id]?[$0] as? Int64 } }
        #expect(times("as offered") == [1, 50, 1] && times("reworded") == [50, 50, 70] && times("own") == [60, 60, 1])
        #expect(times("zero") == [1, 1, 1] && times("ahead").allSatisfy { ($0 ?? 0) > before - 86_400_000 && ($0 ?? 0) < far })
        #expect(rows["reworded"]?["title"] as? String == "Pay Ann" && rows["reworded"]?["done_at_ms"] as? Int64 == 70)
        #expect(rows.values.allSatisfy { $0["mailbox"] as? String == "" })
        // What a version before this writes can still be read, should the person have gone back to one for a while.
        try db.execute(sql: "INSERT INTO mail_todos (id, title, created_at_ms) VALUES ('older', 'Book', 3);")
        #expect(try db.query(sql: "SELECT title_changed_ms AS n FROM mail_todos WHERE id = 'older';").first?["n"] as? Int64 == 1)
        // Without a row in the way: removing the mailbox leaves no sign of a deletion.
        try db.execute(sql: "DELETE FROM mail_accounts;")
        #expect(try db.query(sql: "SELECT * FROM mail_todos_deleted;").isEmpty && db.query(sql: "SELECT id FROM mail_todos;").count == 4)
    }
}
