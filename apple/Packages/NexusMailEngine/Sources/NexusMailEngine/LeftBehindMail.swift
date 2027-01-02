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

/// A row that waits in a hidden folder, under the Message-ID of a header that has come.
struct WaitingRow: Sendable {
    let id: String
    let uid: Int64
    /// What its folder was called.
    var folder = "INBOX"
    /// How like that folder is to the header's: 0 for one of the same name.
    var place = 0
    let subject: String
    let from: String
    let receivedAtMs: Int64
    /// From another way of receiving the mailbox, not from the same server under another number.
    var isFromOtherWay = false

    /// How far from the row's time its mail can say it came.
    var slackMs: Int64 { isFromOtherWay ? SyncCoordinator.otherWayMs : SyncCoordinator.sameServerMs }
}

/// Another mail under a header's Message-ID, in the folder the header came to.
struct ArrivedMail: Sendable {
    let uid: Int64
    let subject: String
    let receivedAtMs: Int64
}

extension SyncCoordinator {
    /// Whether a header can be the mail of a cached row with the same Message-ID. That alone does not say so: a scanner or a script
    /// gives all its mail one, and one title too. The time of arrival does (`WaitingRow.slackMs`). A row taken for another mail would
    /// show the one and delete the other.
    ///
    /// Two ways into a mailbox can write a subject differently: then the sender and the time say it. One server writes it alike, so there
    /// this goes only for a row whose subject an earlier version could not read.
    static func isSameMail(_ header: MessageHeaderDTO, as row: WaitingRow) -> Bool {
        func address(_ sender: String) -> Substring {
            guard let open = sender.lastIndex(of: "<"), let close = sender.lastIndex(of: ">"), open < close else { return sender[...] }
            return sender[sender.index(after: open)..<close]
        }
        guard abs(header.arrivalMs - row.receivedAtMs) <= row.slackMs else { return false }
        if isTitled(row.subject, as: header) { return true }
        // One from before plain GBK was read may have lost its sender with the subject, which says nothing against it.
        return (row.isFromOtherWay || row.from.isEmpty || row.subject.contains("\u{FFFD}"))
            && (header.from.isEmpty || row.from.isEmpty || address(header.from).caseInsensitiveCompare(String(address(row.from))) == .orderedSame)
    }

    /// The one of these rows that is the header's mail. The folder is that of the nearest in time, and of those as near the likeliest.
    /// Other mail can have the Message-ID and come within minutes: a scanner's, or one mail that was delivered twice. If the new folder
    /// has as many of them as the old one had, each takes its row in the order they came. If not, one is gone or new, and nothing tells
    /// which: nil, since what hangs on a row is worth less than a mail deleted for another. `others` are those that came with the header
    /// or are in its folder already.
    static func row(of header: MessageHeaderDTO, among rows: [WaitingRow], beside others: [ArrivedMail]) -> WaitingRow? {
        func apart(_ ms: Int64) -> Int64 { abs(header.arrivalMs - ms) }
        // Two ways in do not round the time alike, and a Received line is written some seconds before the mail is filed: between copies
        // in two folders, as of a letter to oneself, so much says nothing.
        func rank(_ row: WaitingRow) -> (Int, Int64, Int, Int64) {
            let ms = apart(row.receivedAtMs), alike = !row.isFromOtherWay ? 0 : header.arrivedMs == nil ? 2_000 : row.slackMs
            return (isTitled(row.subject, as: header) ? 0 : 1, ms <= alike ? 0 : ms, row.place, ms)
        }
        guard let first = rows.filter({ isSameMail(header, as: $0) }).min(by: { rank($0) < rank($1) }) else { return nil }
        // The server's own time to the second leaves only mail of that second to tell apart.
        let near = apart(first.receivedAtMs) == 0 && header.arrivedMs == nil ? 0 : first.slackMs
        let hasTitle = isTitled(first.subject, as: header)
        func isAlike(_ subject: String) -> Bool { !hasTitle || isTitled(subject, as: header) }
        let new = others.filter { isAlike($0.subject) }, old = rows.filter { $0.folder == first.folder && isAlike($0.subject) }
        // All that came no more than `near` after the one before it belong together.
        let times = (new.map(\.receivedAtMs) + old.map(\.receivedAtMs)).sorted()
        let end = times.reduce(header.arrivalMs) { $1 > $0 && $1 - $0 <= near ? $1 : $0 }
        let start = times.reversed().reduce(header.arrivalMs) { $1 < $0 && $0 - $1 <= near ? $1 : $0 }
        let came = new.filter { (start...end).contains($0.receivedAtMs) }
        let waiting = old.filter { (start...end).contains($0.receivedAtMs) }.sorted { $0.uid < $1.uid }
        guard waiting.count == came.count + 1 else { return nil }
        let row = waiting[came.count { $0.uid < Int64(header.uid) }]
        return isSameMail(header, as: row) ? row : nil
    }

    private static func isTitled(_ subject: String, as header: MessageHeaderDTO) -> Bool {
        func words(_ text: String) -> [Substring] { text.split(whereSeparator: \.isWhitespace) }
        return words(subject) == words(header.subject)
    }

    static let sameServerMs = MailReminderLinks.sameSecondMs
    /// How far apart two ways into a mailbox can say that one mail came.
    static let otherWayMs: Int64 = 120_000

    /// The `messages` left in a hidden folder whose mail the server can be asked for by the Message-ID, bound to the hidden folder's id
    /// twice and that of the folder that has its name now. Where another mail of either has the same Message-ID, the answer could be
    /// that one: what the person set on such a row stays with it until its own mail comes in.
    public static let isAloneSQL = """
        folder_id = ? AND (header_message_id = '' OR NOT EXISTS (
            SELECT 1 FROM messages c WHERE c.header_message_id = messages.header_message_id AND c.id != messages.id AND c.folder_id IN (?, ?)))
        """

    /// Whether two rows of `messages` in different folders are one mail, given that they have the same Message-ID: such as the copies
    /// Gmail shows under its labels. One server gives all of them the same time and writes the subject the same way. Another of either
    /// is another mail, however close: a scanner gives all its mail one Message-ID and one title, and two scans come within seconds.
    /// Only where an earlier version lost the subject or the sender of a row does the sender say it, as in `isSameMail`.
    public static func sameMailSQL(_ a: String, _ b: String) -> String {
        func isGarbled(_ row: String) -> String { "instr(\(row).subject, char(65533)) > 0 OR \(row).from_addr = ''" }
        func address(_ row: String) -> String { "lower(rtrim(substr(\(row).from_addr, instr(\(row).from_addr, '<') + 1), '> '))" }
        return """
            (abs(\(a).received_at_ms - \(b).received_at_ms) <= \(sameServerMs) AND (\(a).subject = \(b).subject OR (\(isGarbled(a)) OR \(isGarbled(b)))
                AND (\(a).from_addr = '' OR \(b).from_addr = '' OR \(address(a)) = \(address(b)))))
            """
    }
}
