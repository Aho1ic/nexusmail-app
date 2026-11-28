import Foundation
import NexusCore
import NexusPersistence

public enum SearchScope: Sendable, Hashable {
    case localCache(cachedSinceDays: Int)
    case serverRemote(isSearchingServer: Bool)
}

public struct SearchResultItem: Sendable, Hashable, Identifiable {
    public let id: String
    public let uid: UInt32
    public let from: String
    public let subject: String
    public let receivedAtMs: Int64
    public let snippet: String

    public init(
        id: String,
        uid: UInt32,
        from: String,
        subject: String,
        receivedAtMs: Int64,
        snippet: String
    ) {
        self.id = id
        self.uid = uid
        self.from = from
        self.subject = subject
        self.receivedAtMs = receivedAtMs
        self.snippet = snippet
    }
}

public final class SearchCoordinator: Sendable {
    private let db: SQLiteDatabase
    public let profileId: ProfileID

    public init(db: SQLiteDatabase, profileId: ProfileID) {
        self.db = db
        self.profileId = profileId
    }

    /// Executes local full-text search against messages_fts virtual table.
    /// Sanitizes token syntax to prevent FTS5 query injection.
    public func searchLocal(query: String) throws -> [SearchResultItem] {
        let sanitized = sanitizeFTSQuery(query)
        guard !sanitized.isEmpty else { return [] }

        let sql = """
            SELECT m.id, m.uid, m.from_addr, m.subject, m.received_at_ms, f.snippet
            FROM messages_fts f
            JOIN messages m ON f.message_id = m.id
            WHERE f.profile_id = ? AND messages_fts MATCH ?
            ORDER BY m.received_at_ms DESC
            LIMIT 50;
        """

        let rows = try db.query(sql: sql, bindings: [profileId.rawValue, sanitized])

        return rows.compactMap { row in
            guard
                let id = row["id"] as? String,
                let uid = row["uid"] as? Int64,
                let from = row["from_addr"] as? String,
                let subject = row["subject"] as? String,
                let dateMs = row["received_at_ms"] as? Int64
            else {
                return nil
            }
            let snippet = (row["snippet"] as? String) ?? subject

            return SearchResultItem(
                id: id,
                uid: UInt32(uid),
                from: from,
                subject: subject,
                receivedAtMs: dateMs,
                snippet: snippet
            )
        }
    }

    /// Sanitizes arbitrary user input for safe FTS5 MATCH evaluation.
    private func sanitizeFTSQuery(_ raw: String) -> String {
        // Strip special FTS5 operators (*, ^, :, ", AND, OR, NOT) to treat as literal search tokens
        let cleaned = raw.components(separatedBy: CharacterSet.alphanumerics.inverted)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
        guard !cleaned.isEmpty else { return "" }
        return cleaned + "*" // Prefix match for responsive as-you-type search
    }
}
