import Foundation
import NexusPersistence

/// Mail the server has and refused to hand over (`MessageHeaderDTO.isUnavailable`), written down folder by folder
/// (`refused_messages`). A sync goes past it, and with it the marks that say how far a folder was read and what the arrival
/// rules and the notices have seen, since one message refused for good must not keep the others out. So what is written here is
/// asked for again by its number, a few times over a day, wherever the listings are by then; and mail that was new when it was
/// refused is new to the rules and the notices once it comes, whatever their marks say.
public enum RefusedMail {
    /// What is still to be done with new mail that came late.
    public enum Duty: Int64, Sendable, Hashable, CaseIterable {
        case rules = 1
        case notice = 2
    }

    /// How long a refused message is left alone after each refusal, in milliseconds: `refusalWaits` of the bridge. Not asked for
    /// any more after the last, but by "重新同步".
    static let waits: [Int64] = [2, 60, 600, 3_600, 21_600, 86_400].map { $0 * 1_000 }
    /// The most asked for at once.
    static let askLimit = 50
    /// How long late mail is kept as new where nobody asks: a folder that neither the rules nor the notices look at.
    static let dutyMs: Int64 = 7 * 86_400_000

    /// That the message of a row `r` has not come yet.
    public static let isMissingSQL = "NOT EXISTS (SELECT 1 FROM messages m WHERE m.folder_id = r.folder_id AND m.uid = r.uid)"

    private static func nowMs() -> Int64 { Int64(Date().timeIntervalSince1970 * 1000) }

    /// When it is asked for next, as SQL: `tries` in it is what the row had until now, `now` a value in milliseconds.
    private static func next(after now: String) -> String {
        "CASE tries \(waits.enumerated().map { "WHEN \($0.offset) THEN \(now) + \($0.element)" }.joined(separator: " ")) ELSE NULL END"
    }

    /// Writes down a refused message; not one whose row is here from before, which stays as it is. New is what the last sync that
    /// was reported did not have in front of it: a folder's first sync, and older pages, bring no news. In the newest page the
    /// bridge asks for it again by itself, with the same waits; one that is still refused there counts as a try.
    static func note(_ uid: UInt32, folderID: String, db: SQLiteDatabase) throws {
        let duties = Duty.allCases.reduce(0) { $0 | $1.rawValue }
        try db.executeStatement(sql: """
            INSERT INTO refused_messages (folder_id, uid, duties, tries, ask_at_ms, refused_at_ms)
            SELECT f.id, ?2, CASE WHEN f.seen_uidnext > 0 AND ?2 >= f.seen_uidnext THEN ?3 ELSE 0 END, 1, ?4 + ?5, ?4 FROM folders f
            WHERE f.id = ?1 AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.folder_id = ?1 AND m.uid = ?2)
            ON CONFLICT(folder_id, uid) DO UPDATE SET ask_at_ms = \(next(after: "?4")), tries = tries + 1 WHERE ask_at_ms <= ?4;
            """, bindings: [folderID, Int64(uid), duties, nowMs(), waits[0]])
    }

    /// Forgets what is here now and has nothing left to be done with.
    static func tidy(folderID: String, db: SQLiteDatabase) throws {
        try db.executeStatement(sql: """
            DELETE FROM refused_messages WHERE folder_id = ?1 AND (duties = 0 OR refused_at_ms < ?2)
                AND EXISTS (SELECT 1 FROM messages m WHERE m.folder_id = ?1 AND m.uid = refused_messages.uid);
            """, bindings: [folderID, nowMs() - dutyMs])
    }

    /// The numbers to ask for now, newest first; with `always` all that are missing. The rest of a long list comes with the next sync.
    static func due(folderID: String, always: Bool, db: SQLiteDatabase) throws -> [(uid: UInt32, isNew: Bool)] {
        try db.query(sql: """
            SELECT uid, duties FROM refused_messages r WHERE folder_id = ?1 AND (?2 OR ask_at_ms <= ?3)
                AND \(isMissingSQL) ORDER BY uid DESC;
            """, bindings: [folderID, always, nowMs()]).compactMap { row in
            UInt32(exactly: row["uid"] as? Int64 ?? -1).map { ($0, row["duties"] as? Int64 ?? 0 != 0) }
        }
    }

    /// Counts one more try for these. Before they are asked for: one whose answer ends the connection would end it at every sync.
    static func countTry(_ uids: [UInt32], folderID: String, db: SQLiteDatabase) throws {
        try db.executeStatement(sql: """
            UPDATE refused_messages SET ask_at_ms = \(next(after: "?3")), tries = tries + 1
            WHERE folder_id = ?1 AND uid IN (SELECT value FROM json_each(?2));
            """, bindings: [folderID, try json(uids), nowMs()])
    }

    /// Counts one for all that is due in a folder which could not be read, or its mail would be asked for again at once, without end.
    public static func postpone(accountID: String, folder: String, db: SQLiteDatabase) throws {
        guard let id = try db.query(sql: "SELECT id FROM folders WHERE account_id = ? AND remote_folder = ?;", bindings: [accountID, folder])
            .first?["id"] as? String else { return }
        try countTry(due(folderID: id, always: false, db: db).map(\.uid), folderID: id, db: db)
    }

    static func forget(_ uids: [UInt32], folderID: String, db: SQLiteDatabase) throws {
        guard !uids.isEmpty else { return }
        try db.executeStatement(sql: "DELETE FROM refused_messages WHERE folder_id = ? AND uid IN (SELECT value FROM json_each(?));",
                                bindings: [folderID, try json(uids)])
    }

    /// A folder numbered anew: what is written here stands for other mail.
    static func forgetAll(folderID: String, db: SQLiteDatabase) throws {
        try db.executeStatement(sql: "DELETE FROM refused_messages WHERE folder_id = ?;", bindings: [folderID])
    }

    /// The new mail that came late and is here, by what is still to be done with it.
    static func late(folderID: String, db: SQLiteDatabase) throws -> [Duty: Set<UInt32>] {
        var late: [Duty: Set<UInt32>] = [:]
        for row in try db.query(sql: """
            SELECT r.uid AS uid, r.duties AS duties FROM refused_messages r JOIN messages m ON m.folder_id = r.folder_id AND m.uid = r.uid
            WHERE r.folder_id = ? AND r.duties != 0;
            """, bindings: [folderID]) {
            guard let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1), let duties = row["duties"] as? Int64 else { continue }
            for duty in Duty.allCases where duties & duty.rawValue != 0 { late[duty, default: []].insert(uid) }
        }
        return late
    }

    /// That is done with these. The rules have acted on them, or the notices have been given, or there was nothing to do.
    public static func settle(_ duty: Duty, _ uids: Set<UInt32>, accountID: String, folder: String, db: SQLiteDatabase) throws {
        guard !uids.isEmpty else { return }
        try db.executeStatement(sql: """
            UPDATE refused_messages SET duties = duties & ~?3
            WHERE folder_id IN (SELECT id FROM folders WHERE account_id = ?1 AND remote_folder = ?2) AND uid IN (SELECT value FROM json_each(?4));
            """, bindings: [accountID, folder, duty.rawValue, try json(uids.sorted())])
    }

    /// The mail of an account that is refused still: its folders and numbers, and nothing else is known of it.
    public static func missing(accountID: String, db: SQLiteDatabase) throws -> [(folder: String, uidValidity: UInt32, uid: UInt32)] {
        try db.query(sql: """
            SELECT f.remote_folder AS folder, f.uidvalidity AS validity, r.uid AS uid FROM refused_messages r JOIN folders f ON f.id = r.folder_id
            WHERE f.account_id = ? AND \(isMissingSQL);
            """, bindings: [accountID]).compactMap { row in
            guard let folder = row["folder"] as? String, let validity = UInt32(exactly: row["validity"] as? Int64 ?? -1),
                  let uid = UInt32(exactly: row["uid"] as? Int64 ?? -1) else { return nil }
            return (folder, validity, uid)
        }
    }

    /// The account's folders with mail to ask for now. Most are not read at every sync, and the last pages of the history fetch leave
    /// some behind there.
    public static func foldersDue(accountID: String, db: SQLiteDatabase) throws -> [String] {
        try db.query(sql: """
            SELECT DISTINCT f.remote_folder AS folder FROM refused_messages r JOIN folders f ON f.id = r.folder_id
            WHERE f.account_id = ? AND f.special_use != ? AND r.ask_at_ms <= ? AND \(isMissingSQL) ORDER BY f.remote_folder;
            """, bindings: [accountID, SyncCoordinator.vanishedUse, nowMs()]).compactMap { $0["folder"] as? String }
    }

    private static func json(_ uids: [UInt32]) throws -> String { String(decoding: try JSONEncoder().encode(uids), as: UTF8.self) }
}
