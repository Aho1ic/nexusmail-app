import Foundation

/// The folder a mail was in before it went to the Trash (`mail_origins`). No server says: it is known for mail this device had in its
/// folder when it left, by this app or by another one, and found again in the Trash by its Message-ID. Of mail that was in the inbox
/// nothing is kept, since the inbox is where mail goes back to anyway.
public enum MailOrigins {
    /// Longer than any provider keeps its Trash.
    public static let keptDays: Int64 = 90
    /// Folders nothing came from that it could go back to: they show what is elsewhere, or hold what was thrown away or is not sent.
    private static let noPlace = "'trash', 'junk', 'drafts', 'all', 'flagged', 'important', 'vanished'"

    /// Run in the transaction that takes these rows out of the cache, before it does. `ids` is a JSON list. `isDiscarded`: they go to the
    /// Trash, or nobody knows where to; otherwise they are somewhere else from now on, and where they were before is no place to go back to.
    public static func note(leaving ids: String, isDiscarded: Bool, nowMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000), db: SQLiteDatabase) throws {
        let leaving = "SELECT m.account_id, m.header_message_id FROM messages m JOIN folders f ON f.id = m.folder_id WHERE m.id IN (SELECT value FROM json_each(?))"
        try db.executeStatement(sql: """
            DELETE FROM mail_origins WHERE left_at_ms < ? OR (account_id, header_message_id) IN (\(leaving)\(isDiscarded ? " AND f.remote_folder = 'INBOX' COLLATE NOCASE" : ""));
            """, bindings: [nowMs - keptDays * 86_400_000, ids])
        guard isDiscarded else { return }
        try db.executeStatement(sql: """
            INSERT OR REPLACE INTO mail_origins(account_id, header_message_id, folder_id, left_at_ms)
            SELECT m.account_id, m.header_message_id, m.folder_id, ? FROM messages m JOIN folders f ON f.id = m.folder_id
            WHERE m.id IN (SELECT value FROM json_each(?)) AND m.header_message_id != '' AND f.remote_folder != 'INBOX' COLLATE NOCASE
              AND f.special_use NOT IN (\(noPlace));
            """, bindings: [nowMs, ids])
    }

    /// By message id, the folder each of these came from; empty where that one is gone. Nothing for those of which nothing is known.
    public static func folders(of ids: String, db: SQLiteDatabase) throws -> [String: String] {
        guard !(try db.query(sql: "SELECT 1 FROM mail_origins LIMIT 1;")).isEmpty else { return [:] }
        let rows = try db.query(sql: """
            SELECT m.id AS id, COALESCE(f.id, '') AS folder FROM messages m
            JOIN mail_origins o ON o.account_id = m.account_id AND o.header_message_id = m.header_message_id
            LEFT JOIN folders f ON f.id = o.folder_id AND f.special_use NOT IN (\(noPlace))
            WHERE m.id IN (SELECT value FROM json_each(?)) AND o.folder_id IS NOT m.folder_id;
            """, bindings: [ids], complete: true)
        return Dictionary(rows.compactMap { row in (row["id"] as? String).map { ($0, row["folder"] as? String ?? "") } }, uniquingKeysWith: { first, _ in first })
    }
}
