import Foundation
import NexusCore

/// A file the user attached to a local draft. The bytes live in the app's own durable directory (`filePath`); the
/// row is what the sender reads at submission time.
public struct DraftAttachment: Sendable, Hashable, Identifiable {
    public let id: String
    public let draftId: DraftID
    public let filename: String
    public let contentType: String
    public let sizeBytes: Int64
    public let filePath: String
    /// Set only for an image shown inside the body, which refers to it as "cid:<contentId>".
    public let contentId: String

    public var isInline: Bool { !contentId.isEmpty }

    public init(
        id: String = UUID().uuidString.lowercased(), draftId: DraftID, filename: String, contentType: String,
        sizeBytes: Int64, filePath: String, contentId: String = ""
    ) {
        self.id = id; self.draftId = draftId; self.filename = filename
        self.contentType = contentType; self.sizeBytes = sizeBytes; self.filePath = filePath; self.contentId = contentId
    }
}

extension DraftRepository {
    /// In the order they were attached.
    public func listAttachments(draftId: DraftID) throws -> [DraftAttachment] {
        try db.query(sql: """
            SELECT id, filename, content_type, size_bytes, file_path, content_id FROM attachments
            WHERE draft_id = ? AND profile_id = ? ORDER BY rowid;
            """, bindings: [draftId.rawValue, profileId.rawValue]).compactMap { row in
            guard let id = row["id"] as? String, let filename = row["filename"] as? String,
                  let type = row["content_type"] as? String, let size = row["size_bytes"] as? Int64,
                  let path = row["file_path"] as? String else { return nil }
            return DraftAttachment(
                id: id, draftId: draftId, filename: filename, contentType: type, sizeBytes: size, filePath: path,
                contentId: row["content_id"] as? String ?? ""
            )
        }
    }

    public func addAttachment(_ attachment: DraftAttachment, hash: String) throws {
        guard try fetchDraft(id: attachment.draftId) != nil else {
            throw PlatformError(code: .resourceNotFound, message: "Draft not found", httpStatus: 404)
        }
        try db.executeStatement(sql: """
            INSERT INTO attachments(id, profile_id, draft_id, filename, size_bytes, hash, durability, file_path, content_type, content_id)
            VALUES (?, ?, ?, ?, ?, ?, 'durable', ?, ?, ?);
            """, bindings: [attachment.id, profileId.rawValue, attachment.draftId.rawValue, attachment.filename,
                            attachment.sizeBytes, hash, attachment.filePath, attachment.contentType, attachment.contentId])
    }

    /// Turns images shown in the body into ordinary attachments; ids of anything else are left alone.
    public func detachInlineImages(ids: [String], draftId: DraftID) throws {
        for id in ids {
            try db.executeStatement(sql: "UPDATE attachments SET content_id = '' WHERE id = ? AND draft_id = ? AND profile_id = ?;",
                                    bindings: [id, draftId.rawValue, profileId.rawValue])
        }
    }

    /// Returns the removed row so the caller can delete its file.
    @discardableResult
    public func removeAttachment(id: String, draftId: DraftID) throws -> DraftAttachment? {
        guard let existing = try listAttachments(draftId: draftId).first(where: { $0.id == id }) else { return nil }
        try db.executeStatement(sql: "DELETE FROM attachments WHERE id = ? AND draft_id = ? AND profile_id = ?;",
                                bindings: [id, draftId.rawValue, profileId.rawValue])
        return existing
    }
}
