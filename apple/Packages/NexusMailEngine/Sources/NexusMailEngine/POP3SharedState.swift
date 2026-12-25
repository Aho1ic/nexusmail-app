import CryptoKit
import Foundation
import NexusCore
import NexusPersistence

/// What one device has done to a POP3 account's messages, for the account's other devices: a POP3 server keeps no
/// read marks, stars or folders, so each device's are its own unless the devices tell each other. The app keeps one
/// of these per device and account in iCloud Keychain; each device writes only its own and merges everyone's.
///
/// A message is named by the first 12 bytes of the SHA-256 of its UIDL, which is the same on every device (its UID is
/// not). Each mark carries the time it was set, in seconds, and the latest wins, mark by mark. The device also lists
/// the messages it sent (the same digest of their Message-ID), so the others file the copy that reaches them through
/// "Bcc yourself" in Sent. Answered is shared too, so a reply from one device clears "待回复" on all of them. No
/// subject, address or body is in it.
///
/// See .agents/notes/implemented/feature/2026-12-18-pop3-receiving-on-apple.md.
public struct POP3DeviceState: Codable, Sendable, Equatable {
    public var version = 1
    public var device: String
    public var updatedAtMs: Int64
    /// By message digest.
    public var messages: [String: Marks]
    /// Sent from this device: Message-ID digest → when, in seconds.
    public var sent: [String: Int64]
    /// Whether mail deleted on this device stays on the server. It goes with the deletions, so that no other device deletes
    /// there what the person meant to keep. Nil from a version that does not say.
    public var keepsOnServer: Bool?

    public init(device: String, updatedAtMs: Int64, messages: [String: Marks] = [:], sent: [String: Int64] = [:]) {
        self.device = device
        self.updatedAtMs = updatedAtMs
        self.messages = messages
        self.sent = sent
    }

    /// One message's marks; an absent one was never changed on this device.
    public struct Marks: Codable, Sendable, Equatable {
        /// Read.
        public var r: Mark<Bool>?
        /// Starred.
        public var s: Mark<Bool>?
        /// Folder (`POP3SharedState.folderCodes`), or "D" for removed from the device for good.
        public var f: Mark<String>?
        /// Answered: only ever true, since a reply cannot be taken back. A version without it ignores the key.
        public var a: Mark<Bool>?
        /// Beside a deletion in `f`: true when it left the message on the server on purpose, as the account was set then. The
        /// setting can change, and a month in the trash gives the deletion a new date.
        public var k: Bool?

        public init(r: Mark<Bool>? = nil, s: Mark<Bool>? = nil, f: Mark<String>? = nil, a: Mark<Bool>? = nil, k: Bool? = nil) {
            self.r = r; self.s = s; self.f = f; self.a = a; self.k = k
        }

        var latest: Int64 { max(r?.t ?? 0, s?.t ?? 0, f?.t ?? 0, a?.t ?? 0) }
    }

    /// A value and when it was set, in seconds; written as a two-element array to keep the item small.
    public struct Mark<Value: Codable & Sendable & Equatable>: Codable, Sendable, Equatable {
        public var v: Value
        public var t: Int64

        public init(_ v: Value, _ t: Int64) { self.v = v; self.t = t }

        public init(from decoder: any Decoder) throws {
            var values = try decoder.unkeyedContainer()
            v = try values.decode(Value.self)
            t = try values.decode(Int64.self)
        }

        public func encode(to encoder: any Encoder) throws {
            var values = encoder.unkeyedContainer()
            try values.encode(v)
            try values.encode(t)
        }
    }

    /// What the state says, without when it was written: unchanged means nothing to write.
    public var fingerprint: Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .sortedKeys
        struct Content: Encodable { let messages: [String: Marks]; let sent: [String: Int64]; let keepsOnServer: Bool? }
        return (try? encoder.encode(Content(messages: messages, sent: sent, keepsOnServer: keepsOnServer))) ?? Data()
    }
}

public enum POP3SharedState {
    /// The most one device's item holds: its latest changes first.
    public static let maxMessages = 3000
    public static let maxBytes = 128 * 1024
    /// How long a removal, and a sent message, is told to the other devices.
    static let removalKeepSeconds: Int64 = 60 * 24 * 3600
    static let sentKeepSeconds: Int64 = 30 * 24 * 3600
    /// A device whose item has not changed for this long is taken to be gone; any device may remove its item.
    public static let staleSeconds: TimeInterval = 90 * 24 * 3600

    static let folderCodes: [String: String] = ["INBOX": "I", "Archive": "A", "Junk": "J", "Trash": "T", "Sent": "S"]
    static let removed = "D"

    /// The first 12 bytes of the SHA-256 of `value`, base64.
    public static func digest(_ value: String) -> String {
        Data(SHA256.hash(data: Data(value.utf8)).prefix(12)).base64EncodedString()
    }

    /// This device's state for the account: every message whose marks changed here (or were merged here), latest
    /// first, within `maxMessages` and `maxBytes`, and the messages it sent in the last 30 days.
    public static func export(db: SQLiteDatabase, accountID: String, device: String, now: Date = Date()) throws -> POP3DeviceState {
        let nowSeconds = Int64(now.timeIntervalSince1970)
        let rows = try db.query(sql: """
            SELECT uidl, is_read, read_ms, is_starred, starred_ms, folder, folder_ms, purged, purged_ms, answered_ms,
                   (purged != 0 OR folder = 'Trash') AND server_gone_ms = 0 AND NOT EXISTS (
                       SELECT 1 FROM pop3_pending_deletes d WHERE d.account_id = m.account_id AND d.uidl = m.uidl) AS kept
            FROM pop3_messages m
            WHERE account_id = ? AND uidl NOT LIKE 'sent %'
                  AND (read_ms > 0 OR starred_ms > 0 OR folder_ms > 0 OR purged_ms > 0 OR answered_ms > 0);
            """, bindings: [accountID])
        var entries: [(String, POP3DeviceState.Marks)] = []
        for row in rows {
            guard let uidl = row["uidl"] as? String else { continue }
            var marks = POP3DeviceState.Marks()
            if (row["purged"] as? Int64 ?? 0) != 0 {
                let at = (row["purged_ms"] as? Int64 ?? 0) / 1000
                guard at > 0, nowSeconds - at < removalKeepSeconds else { continue }
                marks.f = .init(removed, at)
            } else {
                if let at = seconds(row["read_ms"]) { marks.r = .init((row["is_read"] as? Int64 ?? 0) != 0, at) }
                if let at = seconds(row["starred_ms"]) { marks.s = .init((row["is_starred"] as? Int64 ?? 0) != 0, at) }
                if let at = seconds(row["folder_ms"]), let code = folderCodes[row["folder"] as? String ?? ""] { marks.f = .init(code, at) }
                if let at = seconds(row["answered_ms"]) { marks.a = .init(true, at) }
            }
            if marks.f != nil, row["kept"] as? Int64 == 1 { marks.k = true }
            guard marks.latest > 0 else { continue }
            entries.append((digest(uidl), marks))
        }
        entries.sort { $0.1.latest != $1.1.latest ? $0.1.latest > $1.1.latest : $0.0 < $1.0 }
        if entries.count > maxMessages { entries.removeLast(entries.count - maxMessages) }

        var sent: [String: Int64] = [:]
        for row in try db.query(sql: """
            SELECT message_id, first_seen_ms FROM pop3_messages WHERE account_id = ? AND uidl LIKE 'sent %' AND message_id != '';
            """, bindings: [accountID]) {
            guard let id = row["message_id"] as? String, let at = seconds(row["first_seen_ms"]), nowSeconds - at < sentKeepSeconds else { continue }
            sent[digest(id)] = at
        }

        var state = POP3DeviceState(device: device, updatedAtMs: Int64(now.timeIntervalSince1970 * 1000),
                                    messages: Dictionary(entries, uniquingKeysWith: { first, _ in first }), sent: sent)
        while (try JSONEncoder().encode(state)).count > maxBytes, !entries.isEmpty {
            entries.removeLast(max(1, entries.count / 10))
            state.messages = Dictionary(entries, uniquingKeysWith: { first, _ in first })
        }
        return state
    }

    /// Applies the other devices' states to this one: each mark newer than this device's own takes its place. A
    /// message moved to Trash, or removed for good, elsewhere is deleted on the server here too (unless the account
    /// keeps mail there, or did when it was deleted), so it goes even if that device never checks again. An inbox message
    /// another device sent (its "Bcc yourself" copy) goes to Sent. Marks for a message not here yet wait: every pass applies
    /// them again. Returns whether anything changed.
    @discardableResult
    public static func apply(
        _ states: [POP3DeviceState], db: SQLiteDatabase, accountID: String, rawDirectory: URL, keepOnServer: Bool,
        now: Date = Date()
    ) throws -> Bool {
        var merged: [String: POP3DeviceState.Marks] = [:]
        var sent = Set<String>()
        for state in states {
            sent.formUnion(state.sent.keys)
            for (key, marks) in state.messages {
                var current = merged[key] ?? .init()
                if let r = marks.r, r.t > current.r?.t ?? 0 { current.r = r }
                if let s = marks.s, s.t > current.s?.t ?? 0 { current.s = s }
                if let f = marks.f {
                    if f.t > current.f?.t ?? 0 {
                        (current.f, current.k) = (f, marks.k)
                    } else if f == current.f, marks.k == true {
                        current.k = true
                    }
                }
                // The earliest answer is kept, so every device ends up with the same time and writes nothing new.
                if let a = marks.a, a.v, current.a.map({ a.t < $0.t }) ?? true { current.a = a }
                merged[key] = current
            }
        }
        guard !merged.isEmpty || !sent.isEmpty else { return false }
        let folders = Dictionary(folderCodes.map { ($0.value, $0.key) }, uniquingKeysWith: { first, _ in first })
        let nowMs = Int64(now.timeIntervalSince1970 * 1000)
        return try db.transaction {
            var changed = false
            let rows = try db.query(sql: """
                SELECT uid, uidl, folder, is_read, read_ms, is_starred, starred_ms, folder_ms, is_answered, answered_ms, message_id
                FROM pop3_messages
                WHERE account_id = ? AND purged = 0 AND uidl NOT LIKE 'sent %';
                """, bindings: [accountID])
            for row in rows {
                guard let uid = row["uid"] as? Int64, let uidl = row["uidl"] as? String else { continue }
                var folder = row["folder"] as? String ?? "INBOX"
                var folderMs = row["folder_ms"] as? Int64 ?? 0
                if let marks = merged[digest(uidl)] {
                    if let r = marks.r, r.t * 1000 > row["read_ms"] as? Int64 ?? 0 {
                        try db.executeStatement(sql: "UPDATE pop3_messages SET is_read = ?, read_ms = ? WHERE account_id = ? AND uid = ?;",
                                                bindings: [r.v ? 1 : 0, r.t * 1000, accountID, uid])
                        changed = true
                    }
                    if let s = marks.s, s.t * 1000 > row["starred_ms"] as? Int64 ?? 0 {
                        try db.executeStatement(sql: "UPDATE pop3_messages SET is_starred = ?, starred_ms = ? WHERE account_id = ? AND uid = ?;",
                                                bindings: [s.v ? 1 : 0, s.t * 1000, accountID, uid])
                        changed = true
                    }
                    if let a = marks.a, a.v, (row["is_answered"] as? Int64 ?? 0) == 0 || (row["answered_ms"] as? Int64 ?? 0) > a.t * 1000 {
                        try db.executeStatement(sql: "UPDATE pop3_messages SET is_answered = 1, answered_ms = ? WHERE account_id = ? AND uid = ?;",
                                                bindings: [a.t * 1000, accountID, uid])
                        if (row["is_answered"] as? Int64 ?? 0) == 0 { changed = true }
                    }
                    if let f = marks.f, f.t * 1000 > folderMs {
                        let isDeletedThere = !keepOnServer && marks.k != true
                        if f.v == removed {
                            if isDeletedThere { try POP3MailSession.queueDelete(db: db, accountID: accountID, uid: uid, ms: nowMs) }
                            try POP3MailSession.purge(db: db, accountID: accountID, uid: uid, rawDirectory: rawDirectory, ms: f.t * 1000)
                            changed = true
                            continue
                        }
                        if let target = folders[f.v] {
                            try db.executeStatement(sql: """
                                UPDATE pop3_messages SET folder = ?, moved_ms = ?, folder_ms = ? WHERE account_id = ? AND uid = ?;
                                """, bindings: [target, f.t * 1000, f.t * 1000, accountID, uid])
                            if target != folder {
                                if target == POP3MailSession.trash, isDeletedThere {
                                    try POP3MailSession.queueDelete(db: db, accountID: accountID, uid: uid, ms: nowMs)
                                } else if folder == POP3MailSession.trash {
                                    try db.executeStatement(sql: "DELETE FROM pop3_pending_deletes WHERE account_id = ? AND uidl = ?;",
                                                            bindings: [accountID, uidl])
                                }
                                changed = true
                            }
                            folder = target
                            folderMs = f.t * 1000
                        }
                    }
                }
                if folder == POP3MailSession.inbox, folderMs == 0, let id = row["message_id"] as? String, !id.isEmpty, sent.contains(digest(id)) {
                    // Another device sent it: its "Bcc yourself" copy. Not a move of anyone's, so it carries no time.
                    try db.executeStatement(sql: "UPDATE pop3_messages SET folder = 'Sent', is_read = 1, moved_ms = ? WHERE account_id = ? AND uid = ?;",
                                            bindings: [nowMs, accountID, uid])
                    changed = true
                }
            }
            return changed
        }
    }

    private static func seconds(_ value: Any?) -> Int64? {
        guard let ms = value as? Int64, ms > 0 else { return nil }
        return max(1, ms / 1000)
    }
}
