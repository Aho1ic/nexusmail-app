import NexusCore
import NexusPersistence

/// When each mail was received that a folder of Graph or Exchange ever gave a number, what has left it since included. Those numbers do
/// not say how old a mail is, and the cache forgets what leaves, so whatever goes by time in such a folder goes by this.
struct ReceivedDates {
    enum Table: String {
        case graph = "graph", exchange = "ews"

        init?(receiving: String) {
            switch receiving {
            case GraphMailSession.receiving: self = .graph
            case EWSMailSession.receiving: self = .exchange
            default: return nil
            }
        }
    }

    let table: Table
    /// The provider's id of the folder.
    let folder: String
    let accountID: String
    let db: SQLiteDatabase

    /// When the mail of a number was received; for a number no longer recorded, the nearest one above it.
    func date(of uid: Int64) throws -> Int64? {
        try db.query(
            sql: "SELECT received_ms FROM \(table.rawValue)_messages WHERE account_id = ? AND folder = ? AND uid >= ? ORDER BY uid LIMIT 1;",
            bindings: [accountID, folder, uid]
        ).first?["received_ms"] as? Int64
    }

    /// The number of the newest mail received by then.
    func number(by ms: Int64) throws -> Int64? {
        try db.query(
            sql: "SELECT uid FROM \(table.rawValue)_messages WHERE account_id = ? AND folder = ? AND received_ms <= ? ORDER BY received_ms DESC, uid DESC LIMIT 1;",
            bindings: [accountID, folder, ms]
        ).first?["uid"] as? Int64
    }

    /// When the mail was received that the folder's pages have come to (`folders.paged_to_uid`); nil before its first page.
    func readBackMs() throws -> Int64? {
        let place = try db.query(
            sql: "SELECT paged_to_uid FROM folders WHERE account_id = ? AND uidvalidity = ? AND paged_to_uid > 0 LIMIT 1;",
            bindings: [accountID, Int64(GraphMailSession.uidValidity(folder))]
        ).first?["paged_to_uid"] as? Int64
        return try place.flatMap { try date(of: $0) }
    }
}

extension ReceivedDates {
    /// Those of a folder the app knows by its UIDVALIDITY, which is made of the provider's id; nil for any other way of receiving.
    init?(receiving: String, uidvalidity: Int64, accountID: String, db: SQLiteDatabase) throws {
        guard let table = Table(receiving: receiving), let folder = try db.query(
            sql: "SELECT folder FROM \(table.rawValue)_folders WHERE account_id = ?;", bindings: [accountID]
        ).compactMap({ $0["folder"] as? String }).first(where: { Int64(GraphMailSession.uidValidity($0)) == uidvalidity }) else { return nil }
        self.init(table: table, folder: folder, accountID: accountID, db: db)
    }
}
