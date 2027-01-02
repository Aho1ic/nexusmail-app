import Foundation

/// The words of the mail this device has, for a search over all of it: `mail_search`, an FTS5 table that names each message by its
/// rowid in `messages` (nothing in the app runs VACUUM on that database, which could change those).
///
/// - It lies in a file of its own (`file`), which a connection takes in beside the mail (`open`). A device's backup has the mail
///   database, for the drafts and to-dos that are nowhere else, and is not to have the texts too. Where the file is missing, on a
///   device set up from a backup, all mail is read again.
/// - Chinese, Japanese, Korean and the other scripts written without spaces are cut into every two neighbouring characters, and the
///   last of a run also stands alone. That finds a word of any length, one character too; the tokenizers SQLite brings find none of
///   fewer than three. Other text is cut into its words, found whole or by how they begin.
/// - It keeps the words and their places (`content=''`), so that a phrase or an address is found as it was typed. A text can be put
///   together from them again: what is said of the texts on this device goes for the index as well.
/// - It is never written in the transaction that stores or removes mail: whatever is wrong with it, mail comes in and goes. New
///   mail stands in `messages.search_state` as not read yet, and a search looks through such rows themselves (`plainMatch`).
/// - A search goes through `messages`, so mail that left it is found no more from that moment on. A trigger writes down its number,
///   and its words leave the table with the next step (`forgetRemoved`).
/// - The names of a mail's attachments come with its text and are kept beside the words, in `mail_attachments`: as they are, since a
///   part of a name is looked for (`names`), and with their sizes.
///
/// See .agents/notes/implemented/feature/2026-12-29-search-all-mail-on-this-device.md.
public enum MailSearchIndex {
    /// `messages.search_state`: what the index has of a message. It is 0 or less while the index is to read it, for the first time or
    /// again: a trigger sets one less than before when what it says changes, or when its original comes.
    public enum State: Int64, Sendable {
        /// Who, whom, the subject and the preview.
        case header = 1
        /// The text too.
        case body = 2
    }

    /// An attachment, as the text of its mail names it.
    public struct File: Sendable, Equatable {
        /// Which of the mail's attachments it is (`AttachmentInfoDTO.index`).
        public let place: Int
        public let name: String
        public let type: String
        public let size: Int64
        let folded: String

        public init(place: Int, name: String, type: String, size: Int64) {
            self.place = place
            self.name = name
            self.type = type
            self.size = size
            folded = MailSearchIndex.folded(name)
        }
    }

    /// One message as the index takes it, as plain text.
    public struct Entry: Sendable {
        public let row: Int64
        public let messageID: String
        public let sender: String
        public let recipients: String
        public let subject: String
        /// The text, or the preview while the text is not here (`State.header`).
        public let body: String
        /// Its attachments; nil while the text is not here, since only that names them. What is known of them already stays then.
        public let files: [File]?
        public let state: State
        /// The message's `search_state` when all this was read from it. Another one by now: it has changed since.
        public let was: Int64

        /// The words are cut here, before a transaction holds up anybody else who writes.
        public init(
            row: Int64, messageID: String, sender: String, recipients: String, subject: String, body: String, files: [File]? = [], state: State,
            was: Int64
        ) {
            self.row = row
            self.messageID = messageID
            self.sender = MailSearchIndex.terms(sender)
            self.recipients = MailSearchIndex.terms(recipients)
            self.subject = MailSearchIndex.terms(subject)
            self.body = MailSearchIndex.terms(String(body.prefix(maximumBodyCharacters)))
            self.files = files
            self.state = state
            self.was = was
        }

        /// How much there is to write.
        public var bytes: Int { sender.utf8.count + recipients.utf8.count + subject.utf8.count + body.utf8.count }
    }

    /// How much of a message's text is read; what comes after it in a very long one is not found.
    public static let maximumBodyCharacters = 20_000
    /// Longer words (a tracking link, an encoded blob) are cut there, in the mail and in the search alike.
    private static let maximumWordLength = 64
    /// Of a whole paragraph pasted into the search so many words are asked for, and so much of each: SQLite takes no condition of
    /// any size.
    private static let maximumWords = 32
    private static let maximumSearchedLength = 500

    // MARK: Words

    /// Case, width and diacritics left aside, in the mail and in what is searched for.
    public static func folded(_ text: String) -> String {
        text.folding(options: [.caseInsensitive, .diacriticInsensitive, .widthInsensitive], locale: Locale(identifier: "en_US_POSIX"))
    }

    /// The text as the index has it: its terms with spaces between them.
    static func terms(_ text: String) -> String { terms(text, open: false) }

    /// `open`: more may follow, as after a word that is being typed, so the last character of a longer run does not stand alone.
    private static func terms(_ text: String, open: Bool) -> String {
        var terms = String.UnicodeScalarView()
        var last: Unicode.Scalar?, run = 0, word = 0
        func space() { if !terms.isEmpty { terms.append(" ") } }
        func endRun(open: Bool = false) {
            if let last, !(open && run > 1) { space(); terms.append(last) }
            (last, run) = (nil, 0)
        }
        for scalar in folded(text).unicodeScalars {
            if isUnspaced(scalar) {
                if let last { space(); terms.append(last); terms.append(scalar) }
                (last, run, word) = (scalar, run + 1, 0)
            } else if isInWord(scalar) {
                endRun()
                if word == 0 { space() }
                if word < maximumWordLength { terms.append(scalar) }
                word += 1
            } else if isSign(scalar) {
                endRun()
                space()
                terms.append(scalar)
                word = 0
            } else if scalar.isASCII || !scalar.properties.isDefaultIgnorableCodePoint {
                // A soft hyphen or a zero-width space, which newsletters are full of, does not part a word.
                endRun()
                word = 0
            }
        }
        endRun(open: open)
        return String(terms)
    }

    private static func isInWord(_ scalar: Unicode.Scalar) -> Bool {
        if scalar.isASCII { return ("a"..."z").contains(scalar) || ("0"..."9").contains(scalar) || ("A"..."Z").contains(scalar) }
        return scalar.properties.isAlphabetic || scalar.properties.numericType != nil
    }

    /// A sign that says something of the word beside it ("C++", "$50", "100%", "#1024"): a term by itself, so that the word alone is
    /// found as well.
    private static func isSign(_ scalar: Unicode.Scalar) -> Bool {
        scalar.isASCII ? "$#+%&".unicodeScalars.contains(scalar) : scalar.properties.generalCategory == .currencySymbol
    }

    /// Whether the script puts no spaces between its words (Korean does, but joins particles to them).
    private static func isUnspaced(_ scalar: Unicode.Scalar) -> Bool {
        switch scalar.value {
        case ..<0x0E01: false
        case 0x0E01...0x0E4E, 0x0E81...0x0ECD, 0x1000...0x103F, 0x1780...0x17D3: true
        case 0x3005...0x3007, 0x3041...0x309F, 0x30A1...0x30FA, 0x30FC...0x30FF, 0x31F0...0x31FF: true
        case 0x3400...0x4DBF, 0x4E00...0x9FFF, 0xAC00...0xD7A3, 0xF900...0xFAFF, 0x20000...0x3FFFF: true
        default: false
        }
    }

    // MARK: Searching

    /// Whether the index has anything to say of a word, folded as `folded` does: not of a "_", a dash or an emoji by itself.
    public static func knows(_ word: String) -> Bool { word.unicodeScalars.contains { isUnspaced($0) || isInWord($0) || isSign($0) } }

    /// The condition for `mail_search MATCH` that asks for each of these words, anywhere in a message. Nil when one of them has
    /// nothing the index `knows`.
    public static func match(_ words: [String]) -> String? {
        let phrases = words.prefix(maximumWords).map { terms(String($0.prefix(maximumSearchedLength)), open: true) }
        guard !phrases.isEmpty, !phrases.contains(where: \.isEmpty) else { return nil }
        // No quotation mark is left in them, so nothing is taken for syntax. The star lets the last word go on.
        return phrases.map { "\"\($0)\"*" }.joined(separator: " AND ")
    }

    /// The messages (`m`) the index finds for a `match`, bound once.
    public static let indexedMatch = """
        m.search_state > 0 AND m.rowid IN (SELECT rowid FROM search.mail_search WHERE mail_search MATCH ?)
        """

    /// The same looked up in the rows themselves (`m`), for mail the index has not read or cannot answer for. Letters without an
    /// accent match in either case; nothing of a text beyond its preview is there. `sentFolders` (a JSON list) are those whose
    /// recipients count: in any other each message names its own mailbox.
    public static func plainMatch(_ words: [String], sentFolders: String) -> (sql: String, bindings: [Any]) {
        let one = """
            (m.from_addr LIKE ? ESCAPE '\\' OR m.subject LIKE ? ESCAPE '\\' OR m.snippet LIKE ? ESCAPE '\\'
             OR (m.recipients LIKE ? ESCAPE '\\' AND m.folder_id IN (SELECT value FROM json_each(?))))
            """
        let words = words.prefix(maximumWords)
        return (words.map { _ in one }.joined(separator: " AND "), words.flatMap { word -> [Any] in
            [Any](repeating: anywhere(word), count: 4) + [sentFolders]
        })
    }

    /// The word anywhere in a text, for `LIKE … ESCAPE '\'`: nothing in it is taken for syntax.
    private static func anywhere(_ word: String) -> String {
        let literal = word.prefix(maximumSearchedLength).replacingOccurrences(of: "\\", with: "\\\\")
            .replacingOccurrences(of: "%", with: "\\%").replacingOccurrences(of: "_", with: "\\_")
        return "%\(literal)%"
    }

    /// The messages (`m`) the index knows somebody's address in, among who sent them and whom they went to. Whether it is really theirs
    /// is for the row to say: a name can be written like an address.
    public static func addressMatch(_ address: String) -> String? { match([address]).map { "{sender recipients} : \($0)" } }

    /// The numbers of the messages one of whose attachments has these words in its name, all of them or one of them. Whatever is asked
    /// this way goes for messages with `search_state > 0` alone, as `indexedMatch` does: the number may be that of mail that left.
    public static func names(having words: [String], all: Bool = true) -> (sql: String, bindings: [Any]) {
        let words = words.prefix(maximumWords)
        guard !words.isEmpty else { return ("SELECT row FROM search.mail_attachments WHERE 0 = 1", []) }
        let each = words.map { _ in "folded LIKE ? ESCAPE '\\'" }.joined(separator: all ? " AND " : " OR ")
        return ("SELECT row FROM search.mail_attachments WHERE \(each)", words.map(anywhere))
    }

    /// The messages (`m`) that have each of these words, in the name of an attachment or in the index, and one of them at least in a
    /// name: what `indexedMatch` does not find.
    public static func namedMatch(_ words: [String]) -> (sql: String, bindings: [Any])? {
        let words = Array(words.prefix(maximumWords)), some = names(having: words, all: false)
        var sql = "m.search_state > 0 AND m.rowid IN (\(some.sql))", bindings = some.bindings
        guard !words.isEmpty else { return nil }
        for word in words where words.count > 1 {
            guard let match = match([word]) else { return nil }
            let name = names(having: [word])
            sql += " AND (m.rowid IN (\(name.sql)) OR m.rowid IN (SELECT rowid FROM search.mail_search WHERE mail_search MATCH ?))"
            bindings += name.bindings + [match]
        }
        return (sql, bindings)
    }

    // MARK: Its file

    /// Where the index of the database at `path` is; nil for one that is in memory, whose index is too.
    static func file(beside path: String) -> URL? {
        path == ":memory:" ? nil : URL(fileURLWithPath: path + ".search", isDirectory: true).appendingPathComponent("index.sqlite", isDirectory: false)
    }

    /// The folder of the index. A backup leaves it out, so what is about the person's mail and is to stay on this device can lie in it as
    /// well. Nil for a database in memory. `making`: it is there after this, and marked so.
    @discardableResult
    public static func folder(beside path: String, making: Bool = false) throws -> URL? {
        guard var folder = file(beside: path)?.deletingLastPathComponent() else { return nil }
        guard making else { return folder }
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try folder.setResourceValues(values)
        return folder
    }

    /// Takes the index in on this connection. False where there is none, unless it is to be made (`making`, by the one that writes it).
    @discardableResult
    public static func open(_ db: SQLiteDatabase, making: Bool = false) throws -> Bool {
        if try isOpen(db) { return true }
        let file = file(beside: db.path)
        if let file {
            if making {
                try folder(beside: db.path, making: true)
            } else if !FileManager.default.fileExists(atPath: file.path) {
                return false
            }
        }
        do { try db.executeStatement(sql: "ATTACH ? AS search;", bindings: [file?.path ?? ":memory:"]) } catch {
            // On a connection several share, another one may just have done it.
            guard try isOpen(db) else { throw error }
        }
        if making, file != nil {
            try db.execute(sql: "PRAGMA search.journal_mode = WAL;")
            // What `store` counts on: what it has written here is there before the mail says so, also after a power cut.
            try db.execute(sql: "PRAGMA search.synchronous = FULL;")
        }
        return true
    }

    private static func isOpen(_ db: SQLiteDatabase) throws -> Bool {
        try db.query(sql: "PRAGMA database_list;").contains { $0["name"] as? String == "search" }
    }

    // MARK: Keeping it

    /// `PRAGMA search.user_version` of an index that has the names of attachments with every text it has. One made before they were kept
    /// has 0 until they are filled in (`lacksFiles`).
    private static let version: Int64 = 2

    /// Makes the tables if they are not there, and has all mail read for them. Not in a migration: a system whose SQLite cannot make
    /// them still opens its mail.
    public static func prepare(_ db: SQLiteDatabase) throws {
        try open(db, making: true)
        guard try !isThere(db) else {
            // Made by a version that kept no names. Its words stay as they are: a text that is no longer here could not be read again.
            if try !hasFiles(db) { try makeFiles(db) }
            try makeWaiting(db)
            return
        }
        // Before there is a table: were it the other way round and the app ended in between, this mail would never be read for it.
        try db.execute(sql: "UPDATE messages SET search_state = 0 WHERE search_state > 0;")
        try makeFiles(db)
        try makeWaiting(db)
        try filesAreComplete(db)
        try db.execute(sql: """
            CREATE VIRTUAL TABLE IF NOT EXISTS search.mail_search USING fts5(
                sender, recipients, subject, body, content='', contentless_delete=1, tokenize="ascii tokenchars '$#+%&'"
            );
            """)
    }

    private static func makeFiles(_ db: SQLiteDatabase) throws {
        try db.execute(sql: """
            CREATE TABLE IF NOT EXISTS search.mail_attachments (
                row INTEGER NOT NULL, place INTEGER NOT NULL, name TEXT NOT NULL, folded TEXT NOT NULL, type TEXT NOT NULL,
                size INTEGER NOT NULL, PRIMARY KEY (row, place)
            ) WITHOUT ROWID;
            """)
    }

    /// The names of the attachments of mail that left its folder, until the mail is cached in another: its text is not fetched again only for
    /// them, and an archived mail would have none.
    private static func makeWaiting(_ db: SQLiteDatabase) throws {
        try db.execute(sql: """
            CREATE TABLE IF NOT EXISTS search.mail_attachments_waiting (
                account TEXT NOT NULL, mail TEXT NOT NULL, received_ms INTEGER NOT NULL, place INTEGER NOT NULL, name TEXT NOT NULL,
                folded TEXT NOT NULL, type TEXT NOT NULL, size INTEGER NOT NULL, since_ms INTEGER NOT NULL,
                PRIMARY KEY (account, mail, received_ms, place)
            ) WITHOUT ROWID;
            """)
    }

    /// Those that waited since before this, and those of mailboxes that are gone, are for nobody any more.
    public static func dropWaiting(before ms: Int64, _ db: SQLiteDatabase) throws {
        try db.executeStatement(
            sql: "DELETE FROM search.mail_attachments_waiting WHERE since_ms < ? OR account NOT IN (SELECT id FROM mail_accounts);", bindings: [ms]
        )
    }

    /// Puts the names of a mail that has left aside, or on the copy of it that is here already and has none.
    private static func letGo(of row: Int64, account: String, mail: String, receivedMs: Int64, nowMs: Int64, _ db: SQLiteDatabase) throws {
        guard !mail.isEmpty, try !db.query(sql: "SELECT 1 FROM search.mail_attachments WHERE row = ? LIMIT 1;", bindings: [row]).isEmpty else { return }
        let copy = try db.query(sql: """
            SELECT m.rowid AS row FROM messages m WHERE m.account_id = ? AND m.header_message_id = ? AND abs(m.received_at_ms - ?) <= ?
                AND m.rowid != ? AND m.search_state > 0 AND NOT EXISTS (SELECT 1 FROM search.mail_attachments a WHERE a.row = m.rowid) LIMIT 1;
            """, bindings: [account, mail, receivedMs, MailReminderLinks.sameSecondMs, row]).first?["row"] as? Int64
        if let copy {
            try db.executeStatement(sql: "UPDATE OR IGNORE search.mail_attachments SET row = ? WHERE row = ?;", bindings: [copy, row])
        } else {
            try db.executeStatement(sql: """
                INSERT OR REPLACE INTO search.mail_attachments_waiting (account, mail, received_ms, place, name, folded, type, size, since_ms)
                SELECT ?, ?, ?, place, name, folded, type, size, ? FROM search.mail_attachments
                WHERE row = ? AND EXISTS (SELECT 1 FROM mail_accounts WHERE id = ?);
                """, bindings: [account, mail, receivedMs, nowMs, row, account])
        }
    }

    /// Gives a message that came without its text the names that wait for it.
    private static func takeWaiting(for entry: Entry, _ db: SQLiteDatabase) throws {
        // The number was that of mail that left, whose words are still to go: its names are not this message's.
        if let gone = try db.query(sql: "SELECT account_id, header_message_id, received_at_ms FROM mail_search_removed WHERE row = ?;", bindings: [entry.row]).first {
            try letGo(
                of: entry.row, account: gone["account_id"] as? String ?? "", mail: gone["header_message_id"] as? String ?? "",
                receivedMs: gone["received_at_ms"] as? Int64 ?? 0, nowMs: nowMs(), db
            )
            try db.executeStatement(sql: "DELETE FROM search.mail_attachments WHERE row = ?;", bindings: [entry.row])
        }
        guard let own = try db.query(sql: "SELECT account_id, header_message_id, received_at_ms FROM messages WHERE rowid = ?;", bindings: [entry.row]).first,
              let mail = own["header_message_id"] as? String, !mail.isEmpty else { return }
        let which = "account = ? AND mail = ? AND abs(received_ms - ?) <= \(MailReminderLinks.sameSecondMs)"
        let bindings: [Any] = [own["account_id"] as? String ?? "", mail, own["received_at_ms"] as? Int64 ?? 0]
        guard try !db.query(sql: "SELECT 1 FROM search.mail_attachments_waiting WHERE \(which) LIMIT 1;", bindings: bindings).isEmpty else { return }
        try db.executeStatement(sql: """
            INSERT OR IGNORE INTO search.mail_attachments (row, place, name, folded, type, size)
            SELECT ?, place, name, folded, type, size FROM search.mail_attachments_waiting WHERE \(which);
            """, bindings: [entry.row] + bindings)
        try db.executeStatement(sql: "DELETE FROM search.mail_attachments_waiting WHERE \(which);", bindings: bindings)
    }

    private static func nowMs() -> Int64 { Int64(Date().timeIntervalSince1970 * 1000) }

    /// Whether this connection has the names of attachments to ask.
    public static func hasFiles(_ db: SQLiteDatabase) throws -> Bool {
        try isOpen(db) && !db.query(sql: "SELECT 1 FROM search.sqlite_master WHERE name = 'mail_attachments';").isEmpty
    }

    /// Whether mail the index has read is still without the names of its attachments (`storeFiles`), since it was read by a version
    /// that kept none.
    public static func lacksFiles(_ db: SQLiteDatabase) throws -> Bool {
        guard try isThere(db) else { return false }
        return try db.query(sql: "PRAGMA search.user_version;").first?["user_version"] as? Int64 ?? 0 < version
    }

    public static func filesAreComplete(_ db: SQLiteDatabase) throws { try db.execute(sql: "PRAGMA search.user_version = \(version);") }

    /// Whether this connection has the index to ask.
    public static func isThere(_ db: SQLiteDatabase) throws -> Bool {
        try isOpen(db) && !db.query(sql: "SELECT 1 FROM search.sqlite_master WHERE name = 'mail_search';").isEmpty
    }

    /// Whether there is mail the index has not read yet. This and the next are looks into a small table or index, for every load.
    public static func hasUnread(_ db: SQLiteDatabase) throws -> Bool {
        try !db.query(sql: "SELECT 1 FROM messages WHERE search_state <= 0 LIMIT 1;").isEmpty
    }

    /// Whether there is anything to do: mail not read yet, or gone since, or no index at all, or one without the names of attachments.
    public static func isBehind(_ db: SQLiteDatabase) throws -> Bool {
        if try hasUnread(db) || !db.query(sql: "SELECT 1 FROM mail_search_removed LIMIT 1;").isEmpty { return true }
        if let file = file(beside: db.path), !FileManager.default.fileExists(atPath: file.path) { return true }
        // One that cannot be read is for the search that finds it so to report.
        return (try? open(db) && lacksFiles(db)) ?? false
    }

    /// Whether a search on this connection cannot know all the mail yet: it was not read, or was read for an index that is not here, or
    /// by a version that kept no names of attachments.
    public static func isIncomplete(_ db: SQLiteDatabase) throws -> Bool {
        try hasUnread(db) || !isThere(db) && !db.query(sql: "SELECT 1 FROM messages LIMIT 1;").isEmpty || lacksFiles(db)
    }

    /// Writes these, each in place of what the index had under its number. One that has left or changed since it was read is passed by.
    ///
    /// In two short transactions, since SQLite does not commit two files as one: the words first, then that they are there. If the app
    /// ends in between, the message still stands as not read, which only costs reading it again.
    public static func store(_ entries: [Entry], _ db: SQLiteDatabase) throws {
        let entries = try entries.filter { entry in
            try !db.query(sql: "SELECT 1 FROM messages WHERE rowid = ? AND id = ? AND search_state = ?;",
                          bindings: [entry.row, entry.messageID, entry.was]).isEmpty
        }
        guard !entries.isEmpty else { return }
        try db.transaction(immediate: false) {
            for entry in entries {
                try db.executeStatement(
                    sql: "INSERT OR REPLACE INTO search.mail_search (rowid, sender, recipients, subject, body) VALUES (?, ?, ?, ?, ?);",
                    bindings: [entry.row, entry.sender, entry.recipients, entry.subject, entry.body]
                )
                if let files = entry.files { try write(files, row: entry.row, db) } else { try takeWaiting(for: entry, db) }
            }
        }
        try db.transaction {
            for entry in entries {
                // The number may have been that of mail that left. If this message has left meanwhile, its words are still to go.
                try db.executeStatement(sql: """
                    DELETE FROM mail_search_removed WHERE row = ?1 AND EXISTS (SELECT 1 FROM messages WHERE rowid = ?1 AND id = ?2);
                    """, bindings: [entry.row, entry.messageID])
                try db.executeStatement(sql: "UPDATE messages SET search_state = ? WHERE rowid = ? AND id = ? AND search_state = ?;",
                                        bindings: [entry.state.rawValue, entry.row, entry.messageID, entry.was])
            }
        }
    }

    /// The names of messages' attachments, where the index has the words already (`lacksFiles`). A message it is yet to read, or to read
    /// again, gets them then.
    public static func storeFiles(_ entries: [(row: Int64, messageID: String, files: [File])], _ db: SQLiteDatabase) throws {
        let entries = try entries.filter { entry in
            try !db.query(sql: "SELECT 1 FROM messages WHERE rowid = ? AND id = ? AND search_state > 0;", bindings: [entry.row, entry.messageID]).isEmpty
        }
        guard !entries.isEmpty else { return }
        try db.transaction(immediate: false) { for entry in entries { try write(entry.files, row: entry.row, db) } }
    }

    private static func write(_ files: [File], row: Int64, _ db: SQLiteDatabase) throws {
        try db.executeStatement(sql: "DELETE FROM search.mail_attachments WHERE row = ?;", bindings: [row])
        for file in files {
            try db.executeStatement(
                sql: "INSERT OR REPLACE INTO search.mail_attachments (row, place, name, folded, type, size) VALUES (?, ?, ?, ?, ?, ?);",
                bindings: [row, Int64(file.place), file.name, file.folded, file.type, file.size]
            )
        }
    }

    /// Takes the words of up to `limit` messages that left out of the index. Returns whether there were any.
    public static func forgetRemoved(limit: Int, _ db: SQLiteDatabase) throws -> Bool {
        let gone = try db.query(
            sql: "SELECT row, account_id, header_message_id, received_at_ms FROM mail_search_removed LIMIT ?;", bindings: [Int64(limit)]
        )
        let rows = gone.compactMap { $0["row"] as? Int64 }
        guard !rows.isEmpty else { return false }
        // The number is struck off once its words are out, for the same reason as in `store`.
        try db.transaction(immediate: false) {
            for mail in gone {
                guard let row = mail["row"] as? Int64 else { continue }
                try letGo(
                    of: row, account: mail["account_id"] as? String ?? "", mail: mail["header_message_id"] as? String ?? "",
                    receivedMs: mail["received_at_ms"] as? Int64 ?? 0, nowMs: nowMs(), db
                )
                try db.executeStatement(sql: "DELETE FROM search.mail_search WHERE rowid = ?;", bindings: [row])
                try db.executeStatement(sql: "DELETE FROM search.mail_attachments WHERE row = ?;", bindings: [row])
            }
        }
        try db.transaction {
            for row in rows { try db.executeStatement(sql: "DELETE FROM mail_search_removed WHERE row = ?;", bindings: [row]) }
        }
        return true
    }

    /// FTS5 only marks what is taken out; the words themselves go when their part of the index is written anew. One step of that,
    /// with true while there is more to do.
    public static func tidy(_ db: SQLiteDatabase) throws -> Bool {
        func written() throws -> Int64 { try db.query(sql: "SELECT total_changes() AS n;").first?["n"] as? Int64 ?? 0 }
        let before = try written()
        try db.executeStatement(sql: "INSERT INTO search.mail_search (mail_search, rank) VALUES ('merge', 200);")
        return try written() - before >= 2
    }

    /// Whether the index itself is broken, rather than the disk full or somebody else writing.
    public static func isDefect(_ error: any Error) -> Bool {
        let text = String(describing: error).lowercased()
        return ["malformed", "corrupt", "not a database", "vtable constructor failed"].contains(where: text.contains)
    }

    /// Throws the index away, with every word that was in its file, whether it can still be read or not. All mail waits to be read
    /// again, also when the app ends before `prepare` has made another; what was read of it until now is not stored any more.
    public static func startOver(_ db: SQLiteDatabase) throws {
        // A broken file would keep the transaction from beginning.
        if try isOpen(db) { try db.execute(sql: "DETACH search;") }
        try db.transaction {
            try db.execute(sql: "UPDATE messages SET search_state = MIN(search_state, 0) - 1;")
            try db.execute(sql: "DELETE FROM mail_search_removed;")
        }
        do {
            try open(db, making: true)
            try db.execute(sql: "DROP TABLE IF EXISTS search.mail_search;")
            try db.execute(sql: "DROP TABLE IF EXISTS search.mail_attachments;")
            try db.execute(sql: "DROP TABLE IF EXISTS search.mail_attachments_waiting;")
            // The pages that held it go as well; until then the texts could be read from the file.
            try db.execute(sql: "VACUUM search;")
            try db.execute(sql: "PRAGMA search.wal_checkpoint(TRUNCATE);")
        } catch {
            // Only when it cannot be emptied: a search that is at work may have the file open.
            guard let file = file(beside: db.path) else { throw error }
            if try isOpen(db) { try db.execute(sql: "DETACH search;") }
            // Not the folder: what was searched for is kept in it too (`folder`).
            let folder = file.deletingLastPathComponent()
            for name in try FileManager.default.contentsOfDirectory(atPath: folder.path) where name.hasPrefix(file.lastPathComponent) {
                try FileManager.default.removeItem(at: folder.appendingPathComponent(name, isDirectory: false))
            }
        }
    }

    /// Empties `messages_fts`, which every message was written into until version 63 and nothing read. Not in the migration: one that is
    /// damaged cannot be dropped, and would keep the mailbox from opening. The empty table stays, since an older version of the app,
    /// put back on this device, stores no mail without it.
    public static func emptyFormerIndex(_ db: SQLiteDatabase) throws {
        guard try !db.query(sql: "SELECT 1 FROM messages_fts LIMIT 1;").isEmpty else { return }
        try db.transaction {
            try db.execute(sql: "DROP TABLE messages_fts;")
            try db.execute(sql: "CREATE VIRTUAL TABLE messages_fts USING fts5(message_id UNINDEXED, profile_id UNINDEXED, subject, snippet);")
        }
    }
}
