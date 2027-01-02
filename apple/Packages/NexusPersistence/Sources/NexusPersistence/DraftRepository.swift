import Foundation
import NexusCore

public struct DraftEntity: Sendable, Hashable, Identifiable {
    public let id: DraftID
    public let profileId: ProfileID
    public var accountId: AccountID?
    public var revision: Int
    public var baseRevision: Int
    public var state: OutboxState
    public var toRecipients: String
    public var subject: String
    public var bodyText: String
    public var updatedAtMs: Int64
    public var ccRecipients: String
    public var bccRecipients: String
    public var inReplyTo: String
    public var references: [String]
    public var outgoingMessageId: String
    public var sentArchiveFailed: Bool
    /// Formatting and inline-image positions over `bodyText`, as the composer stores them; empty for plain text.
    public var bodyRich: String
    /// The alias the draft is sent from; empty for the mailbox's own address.
    public var fromAddress: String
    /// A reply to a meeting invitation: the iCalendar REPLY sent beside the text; empty for any other mail.
    public var calendarReply: String
    /// The original under an answer or in a forward, apart from the person's own words (the app's `DraftQuote`); empty for none, and
    /// for a draft that has it in `bodyText`.
    public var quote: String
    /// Marked as one that should not wait.
    public var isImportant: Bool

    public init(
        id: DraftID = DraftID(),
        profileId: ProfileID,
        accountId: AccountID? = nil,
        revision: Int = 1,
        baseRevision: Int = 0,
        state: OutboxState = .draftSaved,
        toRecipients: String = "",
        subject: String = "",
        bodyText: String = "",
        updatedAtMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000),
        ccRecipients: String = "",
        bccRecipients: String = "",
        inReplyTo: String = "",
        references: [String] = [],
        outgoingMessageId: String? = nil,
        sentArchiveFailed: Bool = false,
        bodyRich: String = "",
        fromAddress: String = "",
        calendarReply: String = "",
        quote: String = "",
        isImportant: Bool = false
    ) {
        self.id = id
        self.profileId = profileId
        self.accountId = accountId
        self.revision = revision
        self.baseRevision = baseRevision
        self.state = state
        self.toRecipients = toRecipients
        self.subject = subject
        self.bodyText = bodyText
        self.updatedAtMs = updatedAtMs
        self.ccRecipients = ccRecipients
        self.bccRecipients = bccRecipients
        self.inReplyTo = inReplyTo
        self.references = references
        self.outgoingMessageId = outgoingMessageId ?? "<\(id.rawValue)@nexusmail.local>"
        self.sentArchiveFailed = sentArchiveFailed
        self.bodyRich = bodyRich
        self.fromAddress = fromAddress
        self.calendarReply = calendarReply
        self.quote = quote
        self.isImportant = isImportant
    }
}

public final class DraftRepository: Sendable {
    let db: SQLiteDatabase
    public let profileId: ProfileID

    public init(db: SQLiteDatabase, profileId: ProfileID) {
        self.db = db
        self.profileId = profileId
    }

    public func saveDraft(_ draft: DraftEntity) throws {
        guard draft.profileId == profileId, draft.revision > 0, draft.baseRevision >= 0 else {
            throw PlatformError(code: .invalidRequest, message: "Invalid draft ownership or revision")
        }
        let stateString = stateToString(draft.state)
        _ = try stringToState(stateString)
        let referencesJSON = String(decoding: try JSONEncoder().encode(draft.references), as: UTF8.self)
        let sql = """
            INSERT INTO drafts (
                id, profile_id, account_id, revision, base_revision, state, to_recipients, subject, body_text, updated_at_ms,
                cc_recipients, bcc_recipients, in_reply_to, references_json, outgoing_message_id, sent_archive_failed, body_rich,
                from_address, calendar_reply, quote, is_important
            )
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(id) DO UPDATE SET
                account_id = excluded.account_id,
                revision = drafts.revision + 1,
                base_revision = excluded.base_revision,
                state = excluded.state,
                to_recipients = excluded.to_recipients,
                subject = excluded.subject,
                body_text = excluded.body_text,
                updated_at_ms = excluded.updated_at_ms,
                cc_recipients = excluded.cc_recipients,
                bcc_recipients = excluded.bcc_recipients,
                in_reply_to = excluded.in_reply_to,
                references_json = excluded.references_json,
                outgoing_message_id = excluded.outgoing_message_id,
                sent_archive_failed = excluded.sent_archive_failed,
                body_rich = excluded.body_rich,
                from_address = excluded.from_address,
                calendar_reply = excluded.calendar_reply,
                quote = excluded.quote,
                is_important = excluded.is_important
            WHERE drafts.profile_id = excluded.profile_id AND drafts.revision = excluded.revision
            RETURNING id;
        """
        let rows = try db.query(
            sql: sql,
            bindings: [
                draft.id.rawValue,
                profileId.rawValue,
                draft.accountId?.rawValue ?? "",
                Int64(draft.revision),
                Int64(draft.baseRevision),
                stateString,
                draft.toRecipients,
                draft.subject,
                draft.bodyText,
                draft.updatedAtMs,
                draft.ccRecipients,
                draft.bccRecipients,
                draft.inReplyTo,
                referencesJSON,
                draft.outgoingMessageId,
                Int64(draft.sentArchiveFailed ? 1 : 0),
                draft.bodyRich,
                draft.fromAddress,
                draft.calendarReply,
                draft.quote,
                Int64(draft.isImportant ? 1 : 0)
            ]
        )
        guard !rows.isEmpty else { throw revisionConflict() }
    }

    public func fetchDraft(id: DraftID) throws -> DraftEntity? {
        let sql = "SELECT * FROM drafts WHERE id = ? AND profile_id = ?;"
        let rows = try db.query(sql: sql, bindings: [id.rawValue, profileId.rawValue])
        guard let row = rows.first else { return nil }
        return try rowToDraft(row)
    }

    public func listDrafts() throws -> [DraftEntity] {
        let sql = "SELECT * FROM drafts WHERE profile_id = ? ORDER BY updated_at_ms DESC;"
        let rows = try db.query(sql: sql, bindings: [profileId.rawValue])
        return try rows.map { try rowToDraft($0) }
    }

    public func updateState(
        id: DraftID,
        to targetState: OutboxState,
        sentArchiveFailed: Bool? = nil,
        expectedRevision: Int? = nil
    ) throws {
        guard let existing = try fetchDraft(id: id) else {
            throw PlatformError(code: .resourceNotFound, message: "Draft not found", httpStatus: 404)
        }
        guard expectedRevision == nil || expectedRevision == existing.revision else {
            throw revisionConflict()
        }
        _ = try existing.state.transition(to: targetState)

        let stateString = stateToString(targetState)
        _ = try stringToState(stateString)
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let sql = """
            UPDATE drafts SET state = ?, updated_at_ms = ?, sent_archive_failed = ?, revision = revision + 1
            WHERE id = ? AND profile_id = ? AND revision = ? AND state = ?
            RETURNING id;
        """
        let rows = try db.query(sql: sql, bindings: [
            stateString, nowMs, Int64((sentArchiveFailed ?? existing.sentArchiveFailed) ? 1 : 0),
            id.rawValue, profileId.rawValue, Int64(existing.revision), stateToString(existing.state)
        ])
        guard !rows.isEmpty else { throw revisionConflict() }
    }

    public func deleteDraft(id: DraftID, expectedRevision: Int? = nil) throws {
        guard let existing = try fetchDraft(id: id) else {
            if expectedRevision != nil { throw revisionConflict() }
            return
        }
        guard existing.state != .sending,
              expectedRevision == nil || expectedRevision == existing.revision else {
            throw revisionConflict()
        }
        let rows = try db.query(sql: """
            DELETE FROM drafts WHERE id = ? AND profile_id = ? AND revision = ? AND state = ?
            RETURNING id;
        """, bindings: [id.rawValue, profileId.rawValue, Int64(existing.revision), stateToString(existing.state)])
        guard !rows.isEmpty else { throw revisionConflict() }
    }

    /// An interrupted SMTP attempt may already have reached the recipient. Recovery must never requeue it.
    public func recoverInterruptedSends(nowMs: Int64) throws {
        let unknownState = stateToString(.resultUnknown(lastAttemptMs: nowMs))
        _ = try stringToState(unknownState)
        try db.executeStatement(sql: """
            UPDATE drafts SET state = ?, revision = revision + 1, updated_at_ms = ?
            WHERE profile_id = ? AND state = 'sending';
        """, bindings: [unknownState, nowMs, profileId.rawValue])
    }

    /// Takes mail out of the sender's hands: what `reason` gives one for, by the state it is in, waits as `failed` for the person.
    /// Returns which it was.
    public func holdOutbox(accountId: AccountID, nowMs: Int64, reason: (OutboxState) -> String?) throws -> [DraftID] {
        try db.transaction {
            try db.query(
                sql: "SELECT id, state FROM drafts WHERE profile_id = ? AND account_id = ? ORDER BY updated_at_ms, id;",
                bindings: [profileId.rawValue, accountId.rawValue]
            ).compactMap { row in
                guard let id = row["id"] as? String, let stored = row["state"] as? String,
                      let state = try? stringToState(stored), let why = reason(state) else { return nil }
                try db.executeStatement(
                    sql: "UPDATE drafts SET state = ?, revision = revision + 1, updated_at_ms = ? WHERE id = ? AND profile_id = ? AND state = ?;",
                    bindings: [stateToString(.failed(reason: why)), nowMs, id, profileId.rawValue, stored]
                )
                return DraftID(rawValue: id)
            }
        }
    }

    private func stateToString(_ state: OutboxState) -> String {
        switch state {
        case .draftSaved: return "draftSaved"
        case .syncPending: return "syncPending"
        case .conflictCopy: return "conflictCopy"
        case .queued: return "queued"
        case .scheduled(let sendAt): return "scheduled:\(sendAt)"
        case .sending: return "sending"
        case .retryWaiting(let attempt, let nextAt): return "retryWaiting:\(attempt):\(nextAt)"
        case .failed(let reason): return "failed:\(reason)"
        case .resultUnknown(let lastAt): return "resultUnknown:\(lastAt)"
        case .sent(let sentAt): return "sent:\(sentAt)"
        }
    }

    private func stringToState(_ str: String) throws -> OutboxState {
        if str == "draftSaved" { return .draftSaved }
        if str == "syncPending" { return .syncPending }
        if str == "conflictCopy" { return .conflictCopy }
        if str == "queued" { return .queued }
        if str == "sending" { return .sending }
        if str.hasPrefix("scheduled:") {
            guard let sendAt = Int64(str.dropFirst("scheduled:".count)), sendAt >= 0 else { throw corruptDraft() }
            return .scheduled(sendAtMs: sendAt)
        }
        if str.hasPrefix("retryWaiting:") {
            let parts = str.components(separatedBy: ":")
            guard parts.count == 3, let attempt = Int(parts[1]), attempt > 0,
                  let nextAt = Int64(parts[2]), nextAt >= 0 else { throw corruptDraft() }
            return .retryWaiting(attempt: attempt, nextRetryAtMs: nextAt)
        }
        if str.hasPrefix("failed:") {
            let reason = String(str.dropFirst(7))
            return .failed(reason: reason)
        }
        if str.hasPrefix("resultUnknown:") {
            guard let lastAt = Int64(str.dropFirst("resultUnknown:".count)), lastAt >= 0 else { throw corruptDraft() }
            return .resultUnknown(lastAttemptMs: lastAt)
        }
        if str.hasPrefix("sent:") {
            guard let sentAt = Int64(str.dropFirst("sent:".count)), sentAt >= 0 else { throw corruptDraft() }
            return .sent(sentAtMs: sentAt)
        }
        throw corruptDraft()
    }

    private func rowToDraft(_ row: [String: Any]) throws -> DraftEntity {
        guard
            let idStr = row["id"] as? String,
            let profileIdStr = row["profile_id"] as? String,
            let stateStr = row["state"] as? String,
            let updatedAt = row["updated_at_ms"] as? Int64,
            let revision = row["revision"] as? Int64, revision > 0, let revisionValue = Int(exactly: revision),
            let baseRevision = row["base_revision"] as? Int64, baseRevision >= 0, let baseRevisionValue = Int(exactly: baseRevision),
            let toRecipients = row["to_recipients"] as? String,
            let subject = row["subject"] as? String,
            let bodyText = row["body_text"] as? String,
            let ccRecipients = row["cc_recipients"] as? String,
            let bccRecipients = row["bcc_recipients"] as? String,
            let inReplyTo = row["in_reply_to"] as? String,
            let referencesJSON = row["references_json"] as? String,
            let outgoingMessageId = row["outgoing_message_id"] as? String,
            let sentArchiveFailed = row["sent_archive_failed"] as? Int64,
            sentArchiveFailed == 0 || sentArchiveFailed == 1
        else {
            throw corruptDraft()
        }

        if row["account_id"] != nil && !(row["account_id"] is String) { throw corruptDraft() }
        let accountIdStr = row["account_id"] as? String
        let references: [String]
        do {
            references = try JSONDecoder().decode([String].self, from: Data(referencesJSON.utf8))
        } catch {
            throw corruptDraft()
        }

        return DraftEntity(
            id: DraftID(rawValue: idStr),
            profileId: ProfileID(rawValue: profileIdStr),
            accountId: (accountIdStr != nil && !accountIdStr!.isEmpty) ? AccountID(rawValue: accountIdStr!) : nil,
            revision: revisionValue,
            baseRevision: baseRevisionValue,
            state: try stringToState(stateStr),
            toRecipients: toRecipients,
            subject: subject,
            bodyText: bodyText,
            updatedAtMs: updatedAt,
            ccRecipients: ccRecipients,
            bccRecipients: bccRecipients,
            inReplyTo: inReplyTo,
            references: references,
            outgoingMessageId: outgoingMessageId.isEmpty ? nil : outgoingMessageId,
            sentArchiveFailed: sentArchiveFailed == 1,
            bodyRich: row["body_rich"] as? String ?? "",
            fromAddress: row["from_address"] as? String ?? "",
            calendarReply: row["calendar_reply"] as? String ?? "",
            quote: row["quote"] as? String ?? "",
            isImportant: (row["is_important"] as? Int64 ?? 0) == 1
        )
    }

    private func revisionConflict() -> PlatformError {
        PlatformError(code: .revisionConflict, message: "Draft changed in another operation", httpStatus: 409)
    }

    private func corruptDraft() -> PlatformError {
        PlatformError(code: .unknown, message: "Stored draft cannot be decoded", httpStatus: 500)
    }
}
