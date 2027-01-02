import Foundation

/// "稍后提醒", to-dos and the person's own folders hang on the cached row of their message, and that row goes when the message gets a new
/// one elsewhere: the app moved it, or the server renumbered its folder. Until the new row is cached a snooze waits in
/// `mail_snoozes_waiting`, a to-do in `mail_todos` itself (`waiting_tries` set) and a place in a folder in `mail_collections_waiting`
/// (after a move alone), each with the Message-ID to find the message by, the time it came and the folder it went to.
public enum MailReminderLinks {
    /// How often the server is asked for the copy of one message.
    public static let maximumTries: Int64 = 5
    /// The most messages one round asks for; the rest wait for the next.
    static let batchLimit: Int64 = 50
    /// One server gives a mail the same second in every folder and under every number.
    public static let sameSecondMs: Int64 = 999

    /// Lets go of the rows about to be deleted, of the messages `condition` names (on the `messages` table), whose
    /// messages are in `folderID` from now on: nil when this device does not know that folder yet, which only the
    /// archive can be. Run in the transaction that deletes the rows. Returns whether there were any.
    @discardableResult
    public static func detach(
        db: SQLiteDatabase, messagesWhere condition: String, bindings: [Any], to folderID: String?
    ) throws -> Bool {
        let leaving = "SELECT id FROM messages WHERE \(condition)"
        func isTied(_ table: String) throws -> Bool {
            try !db.query(sql: "SELECT 1 FROM \(table) WHERE message_id IN (\(leaving)) LIMIT 1;", bindings: bindings).isEmpty
        }
        // `accepts_inbox`: any copy will do. Not when one with the Message-ID of `m` is in the inbox or that folder already: it is mail of
        // its own, such as another scan of the same scanner, not this message turning up there.
        let isAlone = """
            NOT EXISTS (SELECT 1 FROM messages c JOIN folders f ON f.id = c.folder_id
                        WHERE c.account_id = m.account_id AND c.header_message_id = m.header_message_id AND c.id NOT IN (\(leaving))
                            AND (f.remote_folder = 'INBOX' COLLATE NOCASE OR f.id = ?))
            """
        var found = false
        if try isTied("mail_snoozes") {
            found = true
            // Under the id the snooze had, so its pending notification stays the same one.
            try db.executeStatement(sql: """
                INSERT OR REPLACE INTO mail_snoozes_waiting (
                    id, account_id, folder_id, header_message_id, accepts_inbox, sender, subject, until_ms, created_at_ms,
                    returned_at_ms, waiting_ms)
                SELECT s.message_id, s.account_id, ?, m.header_message_id, \(isAlone),
                       m.from_addr, m.subject, s.until_ms, s.created_at_ms, s.returned_at_ms, m.received_at_ms
                FROM mail_snoozes s JOIN messages m ON m.id = s.message_id
                WHERE s.message_id IN (\(leaving));
                """, bindings: [folderID as Any] + bindings + [folderID as Any] + bindings)
            try db.executeStatement(
                sql: "DELETE FROM mail_snoozes WHERE message_id IN (\(leaving));", bindings: bindings
            )
        }
        if try isTied("mail_todos") {
            found = true
            try db.executeStatement(sql: """
                UPDATE mail_todos SET message_id = NULL, waiting_folder_id = ?, waiting_tries = 0,
                    (accepts_inbox, waiting_ms) = (SELECT \(isAlone), m.received_at_ms FROM messages m WHERE m.id = mail_todos.message_id),
                    header_message_id = COALESCE((SELECT NULLIF(m.header_message_id, '') FROM messages m
                                                  WHERE m.id = mail_todos.message_id), header_message_id)
                WHERE message_id IN (\(leaving));
                """, bindings: [folderID as Any] + bindings + [folderID as Any] + bindings)
        }
        return found
    }

    /// The person's own folders a mail is in, before its row goes because the mail was archived or moved to `folderID`: it is still theirs
    /// there. Not for mail that is thrown away. Mail without a Message-ID cannot be found again and leaves them. Run in the transaction
    /// that deletes the row. Returns whether it was in any.
    @discardableResult
    public static func detachFiled(db: SQLiteDatabase, messageID: String, to folderID: String?) throws -> Bool {
        guard !(try db.query(sql: """
            SELECT 1 FROM mail_collection_items i JOIN messages m ON m.id = i.message_id
            WHERE i.message_id = ? AND m.header_message_id != '' LIMIT 1;
            """, bindings: [messageID])).isEmpty else { return false }
        try db.executeStatement(sql: """
            INSERT OR REPLACE INTO mail_collections_waiting (collection_id, account_id, folder_id, header_message_id, received_at_ms, added_at_ms, accepts_inbox)
            SELECT i.collection_id, m.account_id, ?, m.header_message_id, m.received_at_ms, i.added_at_ms,
                -- As for a snooze: another mail with its Message-ID in the inbox is not this one turning up there.
                NOT EXISTS (SELECT 1 FROM messages c JOIN folders f ON f.id = c.folder_id
                    WHERE c.account_id = m.account_id AND c.header_message_id = m.header_message_id AND c.id != m.id AND f.remote_folder = 'INBOX' COLLATE NOCASE)
            FROM mail_collection_items i JOIN messages m ON m.id = i.message_id WHERE i.message_id = ?;
            """, bindings: [folderID as Any, messageID])
        return true
    }

    /// Puts what waits back into the person's folders, once its copy is cached: the one from the same second, in the folder it went to or
    /// in the inbox again.
    private static func linkFiled(db: SQLiteDatabase) throws {
        guard !(try db.query(sql: "SELECT 1 FROM mail_collections_waiting LIMIT 1;")).isEmpty else { return }
        let found = """
            FROM mail_collections_waiting w JOIN messages m ON m.account_id = w.account_id AND m.header_message_id = w.header_message_id
                AND abs(m.received_at_ms - w.received_at_ms) <= \(sameSecondMs)
            JOIN folders f ON f.id = m.folder_id AND (f.id = w.folder_id OR w.accepts_inbox AND f.remote_folder = 'INBOX' COLLATE NOCASE)
            """
        guard !(try db.query(sql: "SELECT 1 \(found) LIMIT 1;")).isEmpty else { return }
        try db.transaction {
            try db.executeStatement(sql: """
                INSERT OR IGNORE INTO mail_collection_items (collection_id, message_id, added_at_ms) SELECT w.collection_id, m.id, w.added_at_ms \(found);
                """)
            try db.executeStatement(sql: """
                DELETE FROM mail_collections_waiting WHERE rowid IN (SELECT w.rowid \(found));
                """)
        }
    }

    /// What a mail is told from another by that came under the same Message-ID, as the header has it.
    public struct Mail: Sendable, Equatable {
        public let from: String
        public let subject: String

        public init(from: String, subject: String) { (self.from, self.subject) = (from, subject) }
    }

    /// The cached copies a row of `table` that waits can belong to: in the folder its message went to, or in the inbox, should it
    /// have turned up there again; the likelier first. A copy anywhere else (Trash, Junk, Sent) is an older one and says nothing.
    ///
    /// The copy from the same second goes first. Where other mail had the Message-ID as the row was let go (`accepts_inbox`), no other
    /// will do, and none in the inbox.
    private static func copies(for table: String, sender: String, folder: String, where waits: String) -> String {
        let isOfItsTime = "(w.waiting_ms IS NULL OR abs(m.received_at_ms - w.waiting_ms) <= \(sameSecondMs))"
        return """
        SELECT w.id AS id, w.\(sender) AS wanted_from, w.subject AS wanted_subject, m.id AS copy_id, m.from_addr AS from_addr, m.subject AS subject
        FROM \(table) w JOIN messages m ON m.account_id = w.account_id AND m.header_message_id = w.header_message_id
            JOIN folders f ON f.id = m.folder_id
        WHERE \(waits) AND w.header_message_id != ''
            AND (m.folder_id = w.\(folder) AND \(isOfItsTime)
                OR w.accepts_inbox AND (m.folder_id = w.\(folder) OR f.remote_folder = 'INBOX' COLLATE NOCASE))
        ORDER BY w.id, \(isOfItsTime) DESC, f.remote_folder = 'INBOX' COLLATE NOCASE DESC, m.uid DESC;
        """
    }

    /// Ties what waits to its message's copy, once that is cached. A to-do that lost its message some other way is tied
    /// to one that is back in the inbox. Run before each read of the cache; two small reads when nothing waits.
    ///
    /// Whoever has seen a mail can send another under its Message-ID. `choosing` says which of the copies is the mail that is
    /// wanted, if any: what is tied to another's mail would be answered to them.
    public static func link(db: SQLiteDatabase, choosing: (_ wanted: Mail, _ copies: [Mail]) -> Int?) throws {
        try linkFiled(db: db)
        func tied(_ sql: String) throws -> [(id: String, message: String)] {
            let rows = try db.query(sql: sql)
            func text(_ row: [String: Any], _ name: String) -> String { row[name] as? String ?? "" }
            return Dictionary(grouping: rows) { text($0, "id") }.sorted { $0.key < $1.key }.compactMap { id, copies in
                let wanted = Mail(from: text(copies[0], "wanted_from"), subject: text(copies[0], "wanted_subject"))
                guard let chosen = choosing(wanted, copies.map { Mail(from: text($0, "from_addr"), subject: text($0, "subject")) }) else { return nil }
                return (id, text(copies[chosen], "copy_id"))
            }
        }
        let snoozes = try tied(copies(for: "mail_snoozes_waiting", sender: "sender", folder: "folder_id", where: "1"))
        let todos = try tied(copies(for: "mail_todos", sender: "from_addr", folder: "waiting_folder_id", where: "w.message_id IS NULL"))
        guard !snoozes.isEmpty || !todos.isEmpty else { return }
        try db.transaction {
            for snooze in snoozes {
                // A copy put away by itself meanwhile has the person's newer word.
                try db.executeStatement(sql: """
                    INSERT INTO mail_snoozes (message_id, account_id, until_ms, created_at_ms, returned_at_ms)
                    SELECT ?, account_id, until_ms, created_at_ms, returned_at_ms FROM mail_snoozes_waiting WHERE id = ?
                    ON CONFLICT(message_id) DO NOTHING;
                    """, bindings: [snooze.message, snooze.id])
                try db.executeStatement(sql: "DELETE FROM mail_snoozes_waiting WHERE id = ?;", bindings: [snooze.id])
            }
            for todo in todos {
                try db.executeStatement(sql: """
                    UPDATE mail_todos SET message_id = ?, waiting_folder_id = NULL, waiting_tries = NULL, waiting_ms = NULL, accepts_inbox = 1
                    WHERE id = ? AND message_id IS NULL;
                    """, bindings: [todo.message, todo.id])
            }
        }
    }

    /// A message the server is still to be asked for, and the name of the folder it went to (nil: not known yet).
    public struct Waiting: Sendable, Equatable {
        public let folder: String?
        public let headerMessageID: String
    }

    public static func waiting(db: SQLiteDatabase, accountID: String) throws -> [Waiting] {
        try db.query(sql: """
            SELECT f.remote_folder AS folder, w.header_message_id AS header_message_id FROM (
                SELECT folder_id, header_message_id FROM mail_snoozes_waiting WHERE account_id = ?1 AND tries < ?2
                UNION
                SELECT waiting_folder_id, header_message_id FROM mail_todos
                WHERE account_id = ?1 AND waiting_tries < ?2 AND message_id IS NULL AND done_at_ms IS NULL
                UNION
                SELECT folder_id, header_message_id FROM mail_collections_waiting WHERE account_id = ?1 AND tries < ?2
            ) w LEFT JOIN folders f ON f.id = w.folder_id
            WHERE w.header_message_id != '' LIMIT ?3;
            """, bindings: [accountID, maximumTries, batchLimit]).compactMap { row in
            (row["header_message_id"] as? String).map { Waiting(folder: row["folder"] as? String, headerMessageID: $0) }
        }
    }

    /// Names the folder of what waits for one this device did not know at the move.
    public static func setFolder(db: SQLiteDatabase, accountID: String, folderID: String) throws {
        for table in ["mail_snoozes_waiting", "mail_collections_waiting"] {
            try db.executeStatement(
                sql: "UPDATE \(table) SET folder_id = ? WHERE account_id = ? AND folder_id IS NULL;",
                bindings: [folderID, accountID]
            )
        }
        try db.executeStatement(sql: """
            UPDATE mail_todos SET waiting_folder_id = ?
            WHERE account_id = ? AND waiting_folder_id IS NULL AND waiting_tries IS NOT NULL;
            """, bindings: [folderID, accountID])
    }

    /// Counts one question to the server, before it is asked: one that never gets an answer counts too.
    public static func countTry(db: SQLiteDatabase, accountID: String, headerMessageID: String) throws {
        for (table, column) in [("mail_snoozes_waiting", "tries"), ("mail_todos", "waiting_tries"), ("mail_collections_waiting", "tries")] {
            try db.executeStatement(
                sql: "UPDATE \(table) SET \(column) = \(column) + 1 WHERE account_id = ? AND header_message_id = ?;",
                bindings: [accountID, headerMessageID]
            )
        }
    }
}
