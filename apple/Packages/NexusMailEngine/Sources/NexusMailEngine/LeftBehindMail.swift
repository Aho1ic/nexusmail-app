import Foundation
import NexusCore
import NexusPersistence

/// The names of folders from a way of receiving a mailbox that was given up (IMAP for POP3, say): hidden under a name no
/// server uses, so that the new way's folders can have theirs. The mail in them waits to come in again the new way, and then
/// takes its row along (`SyncCoordinator.vanishedUse`).
public enum LeftBehindFolder {
    private static let mark = "\u{1}"

    /// What a folder is called from the switch at `ms` on.
    public static func prefix(atMs ms: Int64) -> String { "\(mark)\(ms)\(mark)" }

    /// What a folder left behind was called, and when that was; nil for any other.
    public static func parse(_ folder: String) -> (name: String, atMs: Int64)? {
        guard folder.hasPrefix(mark) else { return nil }
        let parts = folder.dropFirst().split(separator: mark, maxSplits: 1, omittingEmptySubsequences: false)
        guard parts.count == 2, let ms = Int64(parts[0]) else { return nil }
        return (String(parts[1]), ms)
    }

    public static func formerName(_ folder: String) -> String? { parse(folder)?.name }

    /// The condition that a hidden folder `old` had the name the folder `new` has now, in the app's SQL.
    static let isFormerSQL = "lower(substr(old.remote_folder, -length(new.remote_folder) - 1)) = char(1) || lower(new.remote_folder)"

    /// Whether a mailbox's new inbox has not been read back yet as far as the hidden one went (`folders.history_reached_ms`,
    /// which `leaveFolders` sets on a hidden folder), while mail still waits there.
    public static func inboxIsShorter(accountID: String, db: SQLiteDatabase) throws -> Bool {
        try !db.query(sql: """
            SELECT 1 FROM folders old JOIN folders new ON new.account_id = old.account_id AND new.remote_folder = 'INBOX' COLLATE NOCASE
            WHERE old.account_id = ? AND old.special_use = ? AND old.history_reached_ms > 0 AND \(isFormerSQL)
              AND new.history_reached_ms >= old.history_reached_ms AND EXISTS (SELECT 1 FROM messages m WHERE m.folder_id = old.id) LIMIT 1;
            """, bindings: [accountID, SyncCoordinator.vanishedUse]).isEmpty
    }
}

extension SyncCoordinator {
    /// Whether a header is the mail of a cached row with the same Message-ID. A server can use one id for several, and two
    /// ways into a mailbox do not write a subject exactly alike: then the sender and the time say it.
    static func isSameMail(_ header: MessageHeaderDTO, subject: String, from: String, receivedAtMs: Int64) -> Bool {
        func words(_ text: String) -> [Substring] { text.split(whereSeparator: \.isWhitespace) }
        func address(_ sender: String) -> Substring {
            guard let open = sender.lastIndex(of: "<"), let close = sender.lastIndex(of: ">"), open < close else { return sender[...] }
            return sender[sender.index(after: open)..<close]
        }
        return words(header.subject) == words(subject)
            || address(header.from).caseInsensitiveCompare(String(address(from))) == .orderedSame && abs(header.dateMs - receivedAtMs) <= 120_000
    }
}
