import Foundation
import Testing
import NexusCore
@testable import NexusPersistence

@Suite("The index the search over all mail asks")
struct MailSearchIndexTests {
    private func database(_ path: String = ":memory:", upTo version: Int = .max) throws -> SQLiteDatabase {
        let db = try SQLiteDatabase(path: path)
        if version == .max {
            try MigrationRunner.apply(db: db)
        } else {
            try db.execute(sql: "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);")
            for migration in MigrationRunner.allMigrations where migration.version <= version {
                for sql in migration.upSQL { try db.execute(sql: sql) }
                try db.executeStatement(sql: "INSERT INTO schema_migrations VALUES (?, ?, 1);", bindings: [Int64(migration.version), migration.name])
            }
        }
        try db.execute(sql: """
            INSERT INTO profiles(id,name,kind,created_at_ms) VALUES ('p','P','local_a',1);
            INSERT INTO mail_accounts(id,profile_id,provider,credential_ref) VALUES ('a','p','qq','r'),('b','p','qq','s');
            INSERT INTO folders(id,profile_id,account_id,remote_folder) VALUES ('fa','p','a','INBOX'),('fb','p','b','INBOX');
            """)
        return db
    }

    private func insert(_ db: SQLiteDatabase, _ id: String, _ subject: String = "S", account: String = "a") throws {
        try db.executeStatement(sql: """
            INSERT INTO messages(id,profile_id,account_id,folder_id,uid,from_addr,subject,received_at_ms)
            VALUES (?,'p',?,?,(SELECT COALESCE(MAX(uid),0)+1 FROM messages),'s@example.test',?,1);
            """, bindings: [id, account, "f" + account, subject])
    }

    /// Reads all that waits, with `bodies` and the names of attachments for those that have them.
    private func index(_ db: SQLiteDatabase, bodies: [String: String] = [:], files: [String: [String]] = [:]) throws {
        try MailSearchIndex.prepare(db)
        while try MailSearchIndex.forgetRemoved(limit: 10, db) {}
        let rows = try db.query(sql: "SELECT rowid AS n, * FROM messages WHERE search_state <= 0;")
        try MailSearchIndex.store(rows.map { row in
            let id = row["id"] as! String, body = bodies[id]
            return .init(row: row["n"] as! Int64, messageID: id, sender: row["from_addr"] as! String, recipients: row["recipients"] as! String,
                         subject: row["subject"] as! String, body: body ?? row["snippet"] as! String, files: named(files[id] ?? []),
                         state: body == nil ? .header : .body, was: row["search_state"] as! Int64)
        }, db)
    }

    private func named(_ names: [String]) -> [MailSearchIndex.File] {
        names.enumerated().map { .init(place: $0, name: $1, type: "application/pdf", size: Int64($1.count)) }
    }

    /// The messages with an attachment that has all of these words in its name.
    private func having(_ db: SQLiteDatabase, _ words: String...) throws -> [String] {
        let names = MailSearchIndex.names(having: words)
        return try db.query(sql: "SELECT id FROM messages WHERE search_state > 0 AND rowid IN (\(names.sql)) ORDER BY id;", bindings: names.bindings, complete: true)
            .compactMap { $0["id"] as? String }
    }

    private func rowsOfNames(_ db: SQLiteDatabase) throws -> [Int64] {
        try db.query(sql: "SELECT DISTINCT row FROM search.mail_attachments ORDER BY row;").compactMap { $0["row"] as? Int64 }
    }

    private func found(_ db: SQLiteDatabase, _ words: String...) throws -> [String] {
        guard let match = MailSearchIndex.match(words) else { return ["no match for these words"] }
        try MailSearchIndex.open(db)
        return try db.query(sql: "SELECT m.id AS id FROM messages m WHERE \(MailSearchIndex.indexedMatch) ORDER BY m.id;", bindings: [match], complete: true)
            .compactMap { $0["id"] as? String }
    }

    /// Overwrites what FTS5 reads first of a table in the closed file, as a failing disk would: SQLite lets no statement do it.
    private func damage(_ table: String, in path: String) throws {
        var db: SQLiteDatabase? = try SQLiteDatabase(path: path)
        let record = try #require(try db?.query(sql: "SELECT block FROM \(table)_data WHERE id = 10;").first?["block"] as? Data)
        try db?.execute(sql: "PRAGMA wal_checkpoint(TRUNCATE);")
        db = nil
        var file = try Data(contentsOf: URL(fileURLWithPath: path))
        var hits = 0
        while let place = file.range(of: record) {
            file.replaceSubrange(place, with: Data(repeating: 0xFF, count: record.count))
            hits += 1
        }
        #expect(hits > 0)
        try file.write(to: URL(fileURLWithPath: path))
    }

    private func remove(_ path: String) { for end in ["", "-wal", "-shm", ".search"] { try? FileManager.default.removeItem(atPath: path + end) } }

    private func temporaryFile() -> String { FileManager.default.temporaryDirectory.appendingPathComponent("\(UUID().uuidString).sqlite").path }

    @Test func textIsCutIntoPairsAndWords() {
        #expect(MailSearchIndex.terms("发票抬头") == "发票 票抬 抬头 头")
        #expect(MailSearchIndex.terms("票") == "票")
        #expect(MailSearchIndex.terms("iPhone手机壳 v2.0") == "iphone 手机 机壳 壳 v2 0")
        #expect(MailSearchIndex.terms("Ｃａｆé <a@b.com>") == "cafe a b com")
        // A zero-width space and a soft hyphen part nothing; other marks do.
        #expect(MailSearchIndex.terms("in\u{200B}vo\u{AD}ice，发\u{200B}票。") == "invoice 发票 票")
        #expect(MailSearchIndex.terms("C++ 省￥50") == "c + + 省 ¥ 50")
        #expect(MailSearchIndex.terms("-_🎉 \n").isEmpty)
        #expect(MailSearchIndex.terms(String(repeating: "x", count: 500)).count == 64)
        #expect(MailSearchIndex.match(["发票抬", "抬头"]) == "\"发票 票抬\"* AND \"抬头\"*")
        #expect(MailSearchIndex.match(["票"]) == "\"票\"*")
        #expect(MailSearchIndex.match(["发票", "🎉"]) == nil)
        #expect(MailSearchIndex.match([]) == nil)
    }

    @Test func aWordOfAnyLengthIsFoundInAnyLanguage() throws {
        let db = try database()
        for (id, subject) in [("zh", "本月电子发票抬头已更新"), ("en", "Your Invoice INV-2024-0099 is ready"), ("ja", "請求書のお知らせ：プログラミング講座"),
                              ("ko", "주문이 완료되었습니다"), ("th", "ใบแจ้งหนี้ของคุณ"), ("ru", "Счёт за Ноябрь"), ("mix", "升级iPhone17手机壳"),
                              ("sign", "C++ course, 50% off, only $19 (order #1024)"), ("nosign", "Class C, 19 left, order 50")] {
            try insert(db, id, subject)
        }
        try index(db)
        #expect(try found(db, "发票") == ["zh"] && found(db, "发") == ["zh"] && found(db, "票") == ["zh"] && found(db, "电子发票抬头") == ["zh"])
        // The pairs are there, but not one after the other.
        #expect(try found(db, "发票已更").isEmpty)
        #expect(try found(db, "invoice") == ["en"] && found(db, "INVO") == ["en"] && found(db, "inv-2024") == ["en"] && found(db, "2024-0099") == ["en"])
        #expect(try found(db, "請求") == ["ja"] && found(db, "プログラ") == ["ja"] && found(db, "ミング講座") == ["ja"])
        #expect(try found(db, "완료") == ["ko"] && found(db, "แจ้งหนี้") == ["th"] && found(db, "ноябрь") == ["ru"])
        #expect(try found(db, "iphone17手机") == ["mix"] && found(db, "手机壳") == ["mix"] && found(db, "iphone17手") == ["mix"])
        #expect(try found(db, "s@example.test").count == 9 && found(db, "电子", "抬头") == ["zh"] && found(db, "电子", "invoice").isEmpty)
        #expect(try found(db, "c++") == ["sign"] && found(db, "$19") == ["sign"] && found(db, "50%") == ["sign"] && found(db, "#1024") == ["sign"])
        #expect(try found(db, "1024") == ["sign"] && found(db, "19") == ["nosign", "sign"])
        // Nothing typed is syntax.
        for text in ["\"", "subject:", "*", "NEAR(", "a OR b", "-", "^s"] { _ = try found(db, text) }
    }

    /// Whichever way a message leaves, no search finds it from that moment; its words follow.
    @Test func whatLeavesIsNotFoundAnyMore() throws {
        let db = try database()
        for (id, account) in [("1", "a"), ("2", "a"), ("3", "b"), ("4", "b")] { try insert(db, id, "发票", account: account) }
        try index(db)
        #expect(try found(db, "发票") == ["1", "2", "3", "4"])
        try db.execute(sql: "DELETE FROM messages WHERE id = '1';")
        #expect(try found(db, "发票") == ["2", "3", "4"])
        // With its mailbox, by the foreign key.
        try db.execute(sql: "DELETE FROM mail_accounts WHERE id = 'b';")
        #expect(try found(db, "发票") == ["2"])
        #expect(try MailSearchIndex.isBehind(db))
        while try MailSearchIndex.forgetRemoved(limit: 2, db) {}
        while try MailSearchIndex.tidy(db) {}
        #expect(try !MailSearchIndex.isBehind(db))
        #expect(try db.query(sql: "SELECT rowid FROM mail_search WHERE mail_search MATCH '\"发票\"';").count == 1)
    }

    /// The number of a message that left goes to the next one.
    @Test func aNumberGivenAgainIsAnotherMessage() throws {
        let db = try database()
        try insert(db, "old", "合同")
        try index(db)
        try db.execute(sql: "DELETE FROM messages WHERE id = 'old';")
        try insert(db, "new", "发票")
        #expect(try db.query(sql: "SELECT rowid AS n FROM messages;").first?["n"] as? Int64 == 1)
        #expect(try found(db, "合同").isEmpty)
        let row = MailSearchIndex.Entry(row: 1, messageID: "new", sender: "", recipients: "", subject: "发票", body: "", state: .header, was: 0)
        try MailSearchIndex.store([.init(row: 1, messageID: "old", sender: "", recipients: "", subject: "合同", body: "", state: .body, was: 0)], db)
        #expect(try found(db, "合同").isEmpty, "read before it left, written after")
        try MailSearchIndex.store([row], db)
        #expect(try !MailSearchIndex.forgetRemoved(limit: 10, db))
        #expect(try found(db, "发票") == ["new"] && found(db, "合同").isEmpty)
    }

    @Test func whatChangesIsReadAgain() throws {
        let db = try database()
        try insert(db, "1", "旧主题")
        try index(db, bodies: ["1": "正文里的合同"])
        #expect(try found(db, "合同") == ["1"])
        // Marks, and a write of what is there already, change nothing.
        try db.execute(sql: "UPDATE messages SET is_read = 1, subject = '旧主题', recipients = '';")
        #expect(try !MailSearchIndex.hasUnread(db))
        // A preview does not take the place of a text.
        try MailSearchIndex.store([.init(row: 1, messageID: "1", sender: "", recipients: "", subject: "", body: "", state: .header, was: 0)], db)
        #expect(try found(db, "合同") == ["1"])
        try db.execute(sql: "UPDATE messages SET recipients = ',zhang@example.test,';")
        #expect(try MailSearchIndex.hasUnread(db) && found(db, "旧主题").isEmpty)
        try index(db)
        #expect(try found(db, "zhang@example") == ["1"])
    }

    /// Mail comes in and goes whatever has become of the index, and another one can take its place.
    @Test func aBrokenIndexHoldsUpNoMail() throws {
        let path = temporaryFile()
        defer { remove(path) }
        do {
            let db = try database(path)
            for number in 1...300 { try insert(db, "\(number)", "发票 \(number)") }
            try index(db)
        }
        try damage("mail_search", in: path + ".search/index.sqlite")
        let db = try SQLiteDatabase(path: path)
        var defect: (any Error)?
        do { _ = try found(db, "发票") } catch { defect = error }
        #expect(defect.map(MailSearchIndex.isDefect) == true)
        try insert(db, "new", "发票")
        try db.execute(sql: "DELETE FROM messages WHERE id = '7';")
        #expect(try db.query(sql: "SELECT id FROM messages;").count == 300)
        try MailSearchIndex.startOver(db)
        try index(db)
        #expect(try found(db, "发票").count == 300)
        // Without its table altogether.
        try db.execute(sql: "DROP TABLE search.mail_search;")
        try insert(db, "newer", "发票")
        try index(db)
        #expect(try found(db, "发票").count == 301)
    }

    /// A file that is no database at all any more is replaced.
    @Test func aRuinedFileIsReplaced() throws {
        let path = temporaryFile()
        defer { remove(path) }
        do {
            let db = try database(path)
            try insert(db, "1", "发票")
            try index(db)
        }
        try Data(repeating: 0xFF, count: 8192).write(to: URL(fileURLWithPath: path + ".search/index.sqlite"))
        try Data("[]".utf8).write(to: URL(fileURLWithPath: path + ".search/recent.json"))
        let db = try SQLiteDatabase(path: path)
        var defect: (any Error)?
        do { _ = try found(db, "发票") } catch { defect = error }
        #expect(defect.map(MailSearchIndex.isDefect) == true)
        try insert(db, "2", "发票")
        try MailSearchIndex.startOver(db)
        #expect(try MailSearchIndex.isIncomplete(db))
        #expect(FileManager.default.fileExists(atPath: path + ".search/recent.json"))
        try index(db)
        #expect(try found(db, "发票") == ["1", "2"] && !MailSearchIndex.isIncomplete(db))
    }

    /// The index is in a folder that backups leave out, and nothing of a text is in the mail database, which they have. Without the
    /// folder, as after a backup was put back, all mail is to be read again.
    @Test func noTextIsInTheDatabaseThatIsBackedUp() throws {
        let path = temporaryFile()
        defer { remove(path) }
        let folder = URL(fileURLWithPath: path + ".search")
        func files(with word: String) throws -> [String] {
            try ([path, path + "-wal"] + FileManager.default.contentsOfDirectory(atPath: folder.path).map { folder.path + "/" + $0 }).filter {
                try FileManager.default.fileExists(atPath: $0) && Data(contentsOf: URL(fileURLWithPath: $0)).range(of: Data(word.utf8)) != nil
            }.map { $0.hasPrefix(folder.path) ? "index" : "mail" }
        }
        do {
            let db = try database(path)
            #expect(try MailSearchIndex.isBehind(db) && !MailSearchIndex.open(db), "asking for it does not make it")
            try insert(db, "1", "发票")
            try index(db, bodies: ["1": "zebracanary 合同"])
            #expect(try found(db, "合同") == ["1"] && !MailSearchIndex.isBehind(db))
            #expect(try Set(files(with: "zebracanary")) == ["index"])
        }
        #expect(try folder.resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup == true)
        #expect(try files(with: "zebracanary") == ["index"])
        // Another connection finds it there.
        do { #expect(try found(SQLiteDatabase(path: path), "合同") == ["1"]) }

        try FileManager.default.removeItem(at: folder)
        let db = try SQLiteDatabase(path: path)
        #expect(try MailSearchIndex.isBehind(db) && MailSearchIndex.isIncomplete(db) && !MailSearchIndex.open(db))
        try index(db)
        #expect(try found(db, "发票") == ["1"] && !MailSearchIndex.isBehind(db) && !MailSearchIndex.isIncomplete(db))
    }

    /// Thrown away, it leaves nothing of a text in its file, and what was read before is not stored after.
    @Test func startingOverLeavesNoWordInTheFile() throws {
        let path = temporaryFile()
        defer { remove(path) }
        let db = try database(path)
        for number in 1...200 { try insert(db, "\(number)") }
        try index(
            db, bodies: Dictionary(uniqueKeysWithValues: (1...200).map { ("\($0)", String(repeating: "zebracanary\($0) ", count: 100)) }),
            files: ["1": ["zebracanary.pdf"]]
        )
        // What was searched for lies beside it, and is not a text.
        let recent = URL(fileURLWithPath: path + ".search/recent.json")
        try Data("[]".utf8).write(to: recent)
        #expect(try found(db, "zebracanary7") == ["7"] + (70...79).map(String.init))
        try insert(db, "late")
        try MailSearchIndex.startOver(db)
        for end in ["", "-wal"] {
            let data = (try? Data(contentsOf: URL(fileURLWithPath: path + ".search/index.sqlite" + end))) ?? Data()
            #expect(data.count < 50_000 && data.range(of: Data("zebracanary".utf8)) == nil)
        }
        #expect(FileManager.default.fileExists(atPath: recent.path))
        let read = MailSearchIndex.Entry(row: 201, messageID: "late", sender: "", recipients: "", subject: "", body: "zebracanary", state: .body, was: 0)
        try MailSearchIndex.prepare(db)
        try MailSearchIndex.store([read], db)
        #expect(try found(db, "zebracanary").isEmpty)
        try index(db)
        #expect(try found(db, "example.test").count == 201 && having(db, "zebracanary").isEmpty)
    }

    /// The original of a POP3 message can come long after its header was listed and read: then it is read again, for the text.
    @Test func anOriginalThatArrivesHasItsMessageReadAgain() throws {
        let db = try database()
        for id in ["1", "2"] { try insert(db, id) }
        try insert(db, "other", account: "b")
        try db.execute(sql: """
            UPDATE messages SET uid = 7 WHERE id IN ('1', 'other');
            INSERT INTO pop3_messages(account_id,uidl,uid,first_seen_ms) VALUES ('a','x',7,1),('a','y',2,1);
            """)
        func waiting() throws -> [String] {
            try db.query(sql: "SELECT id FROM messages WHERE search_state <= 0 ORDER BY id;").compactMap { $0["id"] as? String }
        }
        try index(db)
        #expect(try waiting().isEmpty)
        try db.execute(sql: "UPDATE pop3_messages SET is_read = 1; UPDATE pop3_messages SET raw_stored = 1 WHERE uidl = 'x';")
        #expect(try waiting() == ["1"])
        // One whose text the index has stays.
        try index(db, bodies: ["1": "合同"])
        try db.execute(sql: "UPDATE pop3_messages SET raw_stored = 0; UPDATE pop3_messages SET raw_stored = 1 WHERE uidl = 'x';")
        #expect(try waiting().isEmpty && found(db, "合同") == ["1"])
    }

    /// What comes or changes between reading a message and storing it is not lost: the message waits to be read once more.
    @Test func whatChangesWhileAMessageIsReadIsReadAgain() throws {
        let db = try database()
        try insert(db, "1", "旧主题")
        try insert(db, "2", "S")
        try db.execute(sql: "INSERT INTO pop3_messages(account_id,uidl,uid,first_seen_ms) VALUES ('a','y',2,1);")
        try MailSearchIndex.prepare(db)
        let read = [("1", "旧主题"), ("2", "S")].enumerated().map { index, mail in
            MailSearchIndex.Entry(row: Int64(index + 1), messageID: mail.0, sender: "", recipients: "", subject: mail.1, body: "", state: .header, was: 0)
        }
        try db.execute(sql: "UPDATE messages SET subject = '新主题' WHERE id = '1'; UPDATE pop3_messages SET raw_stored = 1;")
        try MailSearchIndex.store(read, db)
        #expect(try db.query(sql: "SELECT id FROM messages WHERE search_state <= 0;").count == 2)
        try index(db, bodies: ["2": "合同"])
        #expect(try found(db, "新主题") == ["1"] && found(db, "旧主题").isEmpty && found(db, "合同") == ["2"])
    }

    /// The names of a mail's attachments come and go with its words, and a number that is given again is not the mail that had it.
    @Test func theNamesOfAttachmentsAreKeptWithTheWords() throws {
        let db = try database()
        for id in ["1", "2"] { try insert(db, id) }
        try index(db, bodies: ["1": "见附件"], files: ["1": ["扫描件_发票_10月.PDF", "100%_done.pdf"], "2": ["Ｉｎｖｏｉｃｅ-café.pdf"]])
        #expect(try having(db, "发票") == ["1"] && having(db, "10月.pdf", "扫描") == ["1"] && having(db, "invoice-cafe") == ["2"])
        #expect(try having(db, "发票", "done").isEmpty, "all in one name")
        // Nothing in a word is syntax.
        #expect(try having(db, "0%_d") == ["1"] && having(db, "%").count == 1 && having(db, "发_票").isEmpty && having(db).isEmpty)
        // One word in a name and the other in the text, or in another name.
        func matches(_ words: String...) throws -> [String] {
            let named = try #require(MailSearchIndex.namedMatch(words))
            return try db.query(sql: "SELECT m.id AS id FROM messages m WHERE \(named.sql) ORDER BY m.id;", bindings: named.bindings, complete: true)
                .compactMap { $0["id"] as? String }
        }
        #expect(try matches("发票") == ["1"] && matches("发票", "附件") == ["1"] && matches("发票", "done") == ["1"])
        #expect(try matches("附件").isEmpty && matches("发票", "合同").isEmpty)

        // Read again, the names are those of the text it was read from.
        try db.execute(sql: "UPDATE messages SET subject = '新主题' WHERE id = '1';")
        #expect(try having(db, "发票").isEmpty, "not while it waits to be read")
        try index(db, files: ["1": ["合同.pdf"]])
        #expect(try having(db, "合同") == ["1"] && having(db, "发票").isEmpty)
        try db.execute(sql: "DELETE FROM messages;")
        try insert(db, "new")
        #expect(try having(db, "合同").isEmpty)
        try index(db)
        #expect(try having(db, "合同").isEmpty && rowsOfNames(db).isEmpty)
    }

    /// An index of 926 or 1171: found by the words it has, and brought up without reading them again.
    @Test func anIndexWithoutNamesGetsThem() throws {
        let path = temporaryFile()
        defer { remove(path) }
        do {
            let db = try database(path)
            for id in ["1", "2"] { try insert(db, id) }
            try index(db, bodies: ["1": "合同正文"])
            #expect(try !MailSearchIndex.lacksFiles(db) && !MailSearchIndex.isBehind(db), "a new one has them from the first")
            // As those versions made it.
            try db.execute(sql: "DROP TABLE search.mail_attachments; PRAGMA search.user_version = 0;")
        }
        let db = try SQLiteDatabase(path: path)
        #expect(try MailSearchIndex.isBehind(db) && MailSearchIndex.isIncomplete(db) && !MailSearchIndex.hasFiles(db))
        #expect(try found(db, "合同") == ["1"])
        try MailSearchIndex.prepare(db)
        #expect(try MailSearchIndex.hasFiles(db) && MailSearchIndex.lacksFiles(db) && !MailSearchIndex.hasUnread(db) && found(db, "合同") == ["1"])
        try MailSearchIndex.storeFiles([(1, "1", named(["报价.pdf"])), (2, "another", named(["错.pdf"]))], db)
        #expect(try having(db, "报价") == ["1"] && having(db, "错").isEmpty)
        // One that waits to be read gets them then.
        try db.execute(sql: "UPDATE messages SET subject = '新' WHERE id = '2';")
        try MailSearchIndex.storeFiles([(2, "2", named(["错.pdf"]))], db)
        #expect(try rowsOfNames(db) == [1])
        try MailSearchIndex.filesAreComplete(db)
        try index(db)
        #expect(try !MailSearchIndex.isBehind(db) && !MailSearchIndex.isIncomplete(db))
    }

    /// The table every message was written into before is emptied, and stays for an older version of the app.
    @Test func theFormerIndexIsEmptied() throws {
        let path = temporaryFile()
        defer { remove(path) }
        var db = try database(path, upTo: 59)
        try insert(db, "1", "发票")
        try db.execute(sql: "INSERT INTO messages_fts(message_id, profile_id, subject, snippet) VALUES ('1', 'p', '发票', '');")
        try MigrationRunner.apply(db: db)
        #expect(try MailSearchIndex.hasUnread(db), "mail from before the update waits to be read")
        try MailSearchIndex.emptyFormerIndex(db)
        #expect(try db.query(sql: "SELECT * FROM messages_fts;").isEmpty)
        try db.execute(sql: "INSERT INTO messages_fts(message_id, profile_id, subject, snippet) VALUES ('1', 'p', '发票', '');")
        // A damaged one keeps nothing from working; nothing asks it.
        db.close()
        try damage("messages_fts", in: path)
        db = try SQLiteDatabase(path: path)
        try MigrationRunner.apply(db: db)
        _ = try? MailSearchIndex.emptyFormerIndex(db)
        try index(db)
        #expect(try found(db, "发票") == ["1"])
    }

    /// Somebody's address among who wrote and whom it went to, not in what was written.
    @Test func anAddressIsLookedForAmongPeople() throws {
        let db = try database()
        for id in ["from", "to", "text"] { try insert(db, id) }
        try db.execute(sql: """
            UPDATE messages SET from_addr = '"王" <wang@corp.example>' WHERE id = 'from';
            UPDATE messages SET recipients = ',wang@corp.example,' WHERE id = 'to';
            """)
        try index(db, bodies: ["text": "write to wang@corp.example"])
        let match = try #require(MailSearchIndex.addressMatch("wang@corp.example"))
        #expect(try db.query(sql: "SELECT m.id AS id FROM messages m WHERE \(MailSearchIndex.indexedMatch) ORDER BY m.id;", bindings: [match], complete: true)
            .compactMap { $0["id"] as? String } == ["from", "to"])
    }

    /// The rows themselves say the same of senders and subjects, for mail the index has not read.
    @Test func rowsCanBeLookedThroughWithoutTheIndex() throws {
        let db = try database()
        try db.execute(sql: "INSERT INTO folders(id,profile_id,account_id,remote_folder) VALUES ('sent','p','a','Sent');")
        try insert(db, "1", "100%_done\\ 发票")
        try insert(db, "2", "100 percent Invoice")
        try db.execute(sql: "UPDATE messages SET recipients = ',me@example.test,'; UPDATE messages SET folder_id = 'sent', recipients = ',zhang@example.test,' WHERE id = '2';")
        func rows(_ words: String...) throws -> [String] {
            let plain = MailSearchIndex.plainMatch(words, sentFolders: "[\"sent\"]")
            return try db.query(sql: "SELECT m.id AS id FROM messages m WHERE \(plain.sql) ORDER BY m.id;", bindings: plain.bindings).compactMap { $0["id"] as? String }
        }
        #expect(try rows("发票") == ["1"] && rows("invoice") == ["2"] && rows("%_done\\") == ["1"] && rows("%") == ["1"])
        #expect(try rows("invoice", "100") == ["2"] && rows("invoice", "发票").isEmpty)
        #expect(try rows("zhang") == ["2"] && rows("me@").isEmpty)
    }
}
