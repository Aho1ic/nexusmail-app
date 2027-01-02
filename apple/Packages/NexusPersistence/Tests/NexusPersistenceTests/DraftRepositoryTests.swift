import Foundation
import Testing
import NexusCore
@testable import NexusPersistence

@Suite("Draft write isolation and revision safety")
struct DraftRepositoryTests {
    @Test func staleSavePreservesNewerContentAndState() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, subject: "Original")
        try fixture.repo.saveDraft(draft)
        var firstWindow = try #require(try fixture.repo.fetchDraft(id: draft.id))
        var secondWindow = firstWindow
        firstWindow.subject = "New content"
        try fixture.repo.saveDraft(firstWindow)
        try fixture.repo.updateState(id: draft.id, to: .queued)
        secondWindow.subject = "Stale content"

        expectRevisionConflict { try fixture.repo.saveDraft(secondWindow) }

        let saved = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(saved.subject == "New content")
        #expect(saved.state == .queued)
        #expect(saved.revision == 3)
    }

    @Test func accountAndBaseRevisionChangePersist() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, accountId: AccountID(rawValue: "account-before"))
        try fixture.repo.saveDraft(draft)
        var changed = try #require(try fixture.repo.fetchDraft(id: draft.id))
        changed.accountId = AccountID(rawValue: "account-after")
        changed.baseRevision = 8
        try fixture.repo.saveDraft(changed)

        let saved = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(saved.accountId == AccountID(rawValue: "account-after"))
        #expect(saved.baseRevision == 8)
        #expect(saved.revision == 2)
    }

    @Test func repositoryRejectsMismatchedProfile() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: ProfileID(), subject: "Wrong owner")

        #expect(throws: PlatformError.self) { try fixture.repo.saveDraft(draft) }
        #expect(try fixture.repo.listDrafts().isEmpty)
    }

    @Test func sameDraftIdCannotOverwriteAnotherProfile() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let otherProfileId = ProfileID()
        try fixture.insertProfile(id: otherProfileId)
        let otherRepository = DraftRepository(db: fixture.db, profileId: otherProfileId)
        let draft = DraftEntity(profileId: fixture.profileId, subject: "Private original")
        try fixture.repo.saveDraft(draft)
        let collision = DraftEntity(id: draft.id, profileId: otherProfileId, subject: "Other owner")

        expectRevisionConflict { try otherRepository.saveDraft(collision) }
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.subject == "Private original")
        #expect(try otherRepository.fetchDraft(id: draft.id) == nil)
    }

    @Test func concurrentSavesAtSameRevisionHaveOneWinner() async throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId)
        try fixture.repo.saveDraft(draft)
        let snapshot = try #require(try fixture.repo.fetchDraft(id: draft.id))

        let results = await withTaskGroup(of: SaveResult.self, returning: [SaveResult].self) { group in
            for index in 0..<8 {
                group.addTask {
                    var changed = snapshot
                    changed.subject = "Window \(index)"
                    do {
                        try fixture.repo.saveDraft(changed)
                        return .saved
                    } catch let error as PlatformError where error.code == .revisionConflict {
                        return .conflict
                    } catch {
                        return .unexpectedError
                    }
                }
            }
            var results: [SaveResult] = []
            for await result in group { results.append(result) }
            return results
        }

        #expect(results.filter { $0 == .saved }.count == 1)
        #expect(results.filter { $0 == .conflict }.count == 7)
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.revision == 2)
    }

    @Test func stateUpdatesAdvanceRevisionAndRejectIllegalTransition() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId)
        try fixture.repo.saveDraft(draft)
        try fixture.repo.updateState(id: draft.id, to: .queued)

        #expect(try fixture.repo.fetchDraft(id: draft.id)?.revision == 2)
        #expect(throws: StateTransitionError.self) {
            try fixture.repo.updateState(id: draft.id, to: .sent(sentAtMs: 3000))
        }
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.state == .queued)
    }

    @Test func concurrentStateTransitionsAcquireSendingOnce() async throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, state: .queued)
        try fixture.repo.saveDraft(draft)

        let results = await withTaskGroup(of: SaveResult.self, returning: [SaveResult].self) { group in
            for _ in 0..<8 {
                group.addTask {
                    do {
                        try fixture.repo.updateState(id: draft.id, to: .sending)
                        return .saved
                    } catch is StateTransitionError {
                        return .conflict
                    } catch let error as PlatformError where error.code == .revisionConflict {
                        return .conflict
                    } catch {
                        return .unexpectedError
                    }
                }
            }
            var results: [SaveResult] = []
            for await result in group { results.append(result) }
            return results
        }

        #expect(results.filter { $0 == .saved }.count == 1)
        #expect(results.filter { $0 == .conflict }.count == 7)
        let saved = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(saved.revision == 2)
        #expect(saved.state == .sending)
    }

    @Test func staleQueuedSnapshotCannotClaimAnEditedAndRequeuedDraft() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, state: .queued, subject: "Old subject", bodyText: "Old body")
        try fixture.repo.saveDraft(draft)
        let staleQueuedSnapshot = try #require(try fixture.repo.fetchDraft(id: draft.id))

        try fixture.repo.updateState(id: draft.id, to: .draftSaved)
        var edited = try #require(try fixture.repo.fetchDraft(id: draft.id))
        edited.subject = "Updated subject"
        edited.bodyText = "Updated body"
        try fixture.repo.saveDraft(edited)
        try fixture.repo.updateState(id: draft.id, to: .queued)

        expectRevisionConflict {
            try fixture.repo.updateState(id: draft.id, to: .sending, expectedRevision: staleQueuedSnapshot.revision)
        }
        let requeued = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(requeued.revision == 4)
        #expect(requeued.state == .queued)
        #expect(requeued.subject == "Updated subject")
        #expect(requeued.bodyText == "Updated body")

        try fixture.repo.updateState(id: draft.id, to: .sending, expectedRevision: requeued.revision)
        let claimed = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(claimed.revision == 5)
        #expect(claimed.state == .sending)
        #expect(claimed.bodyText == "Updated body")
    }

    @Test(arguments: ["unexpected", "retryWaiting:bad:100", "retryWaiting:1", "resultUnknown:bad", "sent:bad"])
    func corruptedStateCannotBecomeDispatchableDraft(state: String) throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId)
        try fixture.repo.saveDraft(draft)
        try fixture.db.executeStatement(sql: "UPDATE drafts SET state = ? WHERE id = ?;", bindings: [state, draft.id.rawValue])

        #expect(throws: PlatformError.self) { try fixture.repo.fetchDraft(id: draft.id) }
        #expect(throws: PlatformError.self) { try fixture.repo.listDrafts() }
        #expect(throws: PlatformError.self) { try fixture.repo.updateState(id: draft.id, to: .queued) }
        let rows = try fixture.db.query(sql: "SELECT state FROM drafts WHERE id = ?;", bindings: [draft.id.rawValue])
        #expect(rows.first?["state"] as? String == state)
    }

    @Test func sendingDraftCannotBeDeleted() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, state: .sending)
        try fixture.repo.saveDraft(draft)

        expectRevisionConflict { try fixture.repo.deleteDraft(id: draft.id) }
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.state == .sending)
    }

    @Test func envelopeAndStableMessageIdSurviveSaveAndRestart() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let path = directory.appendingPathComponent("draft.sqlite").path
        let profileId = ProfileID()
        let id = DraftID(rawValue: "outgoing-test")
        do {
            let db = try SQLiteDatabase(path: path)
            defer { db.close() }
            try MigrationRunner.apply(db: db)
            try db.executeStatement(
                sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, ?, ?, ?);",
                bindings: [profileId.rawValue, "Test", ProfileKind.localA.rawValue, Int64(1000)]
            )
            let repo = DraftRepository(db: db, profileId: profileId)
            let draft = DraftEntity(
                id: id, profileId: profileId, toRecipients: "to@example.com", subject: "Reply", bodyText: "Text",
                ccRecipients: "cc@example.com", bccRecipients: "bcc@example.com",
                inReplyTo: "<parent@example.com>", references: ["<root@example.com>", "<parent@example.com>"],
                sentArchiveFailed: true
            )
            try repo.saveDraft(draft)
            var changed = try #require(try repo.fetchDraft(id: id))
            changed.subject = "Edited reply"
            try repo.saveDraft(changed)
        }

        let db = try SQLiteDatabase(path: path)
        defer { db.close() }
        try MigrationRunner.apply(db: db)
        let saved = try #require(try DraftRepository(db: db, profileId: profileId).fetchDraft(id: id))
        #expect(saved.toRecipients == "to@example.com")
        #expect(saved.ccRecipients == "cc@example.com")
        #expect(saved.bccRecipients == "bcc@example.com")
        #expect(saved.inReplyTo == "<parent@example.com>")
        #expect(saved.references == ["<root@example.com>", "<parent@example.com>"])
        #expect(saved.outgoingMessageId == "<outgoing-test@nexusmail.local>")
        #expect(saved.sentArchiveFailed)
        #expect(saved.subject == "Edited reply")
        #expect(saved.revision == 2)
    }

    @Test func customMessageIdAndClearedEnvelopePersist() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(
            profileId: fixture.profileId, accountId: AccountID(),
            ccRecipients: "cc@example.com", bccRecipients: "bcc@example.com",
            inReplyTo: "<parent@example.com>", references: ["<parent@example.com>"],
            outgoingMessageId: "<stable@example.com>"
        )
        try fixture.repo.saveDraft(draft)
        var changed = try #require(try fixture.repo.fetchDraft(id: draft.id))
        changed.accountId = nil
        changed.ccRecipients = ""
        changed.bccRecipients = ""
        changed.inReplyTo = ""
        changed.references = []
        try fixture.repo.saveDraft(changed)

        let saved = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(saved.accountId == nil)
        #expect(saved.ccRecipients.isEmpty)
        #expect(saved.bccRecipients.isEmpty)
        #expect(saved.inReplyTo.isEmpty)
        #expect(saved.references.isEmpty)
        #expect(saved.outgoingMessageId == "<stable@example.com>")
    }

    @Test(arguments: [false, true])
    func archiveFailureCanBeSetByStateTransition(sentArchiveFailed: Bool) throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, state: .queued, sentArchiveFailed: true)
        try fixture.repo.saveDraft(draft)
        try fixture.repo.updateState(id: draft.id, to: .sending)
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.sentArchiveFailed == true)
        try fixture.repo.updateState(id: draft.id, to: .sent(sentAtMs: 5000), sentArchiveFailed: sentArchiveFailed)

        let saved = try #require(try fixture.repo.fetchDraft(id: draft.id))
        #expect(saved.state == .sent(sentAtMs: 5000))
        #expect(saved.sentArchiveFailed == sentArchiveFailed)
        #expect(saved.revision == 3)
    }

    @Test func staleDeleteDoesNotRemoveNewerWindowChanges() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId)
        try fixture.repo.saveDraft(draft)
        var changed = draft
        changed.subject = "New content"
        try fixture.repo.saveDraft(changed)

        expectRevisionConflict { try fixture.repo.deleteDraft(id: draft.id, expectedRevision: 1) }
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.subject == "New content")
        try fixture.repo.deleteDraft(id: draft.id, expectedRevision: 2)
        #expect(try fixture.repo.fetchDraft(id: draft.id) == nil)
        expectRevisionConflict { try fixture.repo.deleteDraft(id: draft.id, expectedRevision: 2) }
        try fixture.repo.deleteDraft(id: draft.id)
    }

    @Test func interruptedSendRecoveryIsProfileScopedAndIdempotent() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let otherProfileId = ProfileID()
        try fixture.insertProfile(id: otherProfileId)
        let otherRepo = DraftRepository(db: fixture.db, profileId: otherProfileId)
        let sending = DraftEntity(profileId: fixture.profileId, revision: 4, state: .sending, updatedAtMs: 2000)
        let queued = DraftEntity(profileId: fixture.profileId, state: .queued)
        let unknown = DraftEntity(profileId: fixture.profileId, state: .resultUnknown(lastAttemptMs: 1000))
        let otherSending = DraftEntity(profileId: otherProfileId, state: .sending)
        try fixture.repo.saveDraft(sending)
        try fixture.repo.saveDraft(queued)
        try fixture.repo.saveDraft(unknown)
        try otherRepo.saveDraft(otherSending)

        let restartedRepository = DraftRepository(db: fixture.db, profileId: fixture.profileId)
        try restartedRepository.recoverInterruptedSends(nowMs: 5000)
        try restartedRepository.recoverInterruptedSends(nowMs: 6000)

        let recovered = try #require(try restartedRepository.fetchDraft(id: sending.id))
        #expect(recovered.state == .resultUnknown(lastAttemptMs: 5000))
        #expect(!recovered.state.canAutoDispatch)
        #expect(recovered.revision == 5)
        #expect(recovered.updatedAtMs == 5000)
        #expect(try fixture.repo.fetchDraft(id: queued.id)?.state == .queued)
        #expect(try fixture.repo.fetchDraft(id: unknown.id)?.state == .resultUnknown(lastAttemptMs: 1000))
        #expect(try otherRepo.fetchDraft(id: otherSending.id)?.state == .sending)
        #expect(try otherRepo.fetchDraft(id: otherSending.id)?.revision == 1)
    }

    /// What would go by itself waits for the person; another mailbox's mail, and a record that cannot be read, are left alone.
    @Test func theOutboxOfOneAccountIsHeld() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        for account in ["a", "b"] {
            try fixture.db.executeStatement(
                sql: "INSERT INTO mail_accounts(id, profile_id, provider, credential_ref) VALUES (?, ?, 'qq', 'r');", bindings: [account, fixture.profileId.rawValue]
            )
        }
        func draft(_ account: String, _ state: OutboxState) throws -> DraftID {
            let draft = DraftEntity(profileId: fixture.profileId, accountId: AccountID(rawValue: account), revision: 4, state: state)
            try fixture.repo.saveDraft(draft)
            return draft.id
        }
        let later = try draft("a", .scheduled(sendAtMs: 9_000)), saved = try draft("a", .draftSaved), odd = try draft("a", .queued)
        let other = try draft("b", .scheduled(sendAtMs: 9_000))
        try fixture.db.executeStatement(sql: "UPDATE drafts SET state = 'from a later version' WHERE id = ?;", bindings: [odd.rawValue])
        let held = try fixture.repo.holdOutbox(accountId: AccountID(rawValue: "a"), nowMs: 5_000) { state in
            if case .scheduled(let due) = state { "held \(due)" } else { nil }
        }
        #expect(held == [later])
        let waiting = try #require(try fixture.repo.fetchDraft(id: later))
        #expect(waiting.state == .failed(reason: "held 9000") && waiting.revision == 5 && waiting.updatedAtMs == 5_000)
        #expect(try fixture.repo.fetchDraft(id: saved)?.state == .draftSaved)
        #expect(try fixture.repo.fetchDraft(id: other)?.state == .scheduled(sendAtMs: 9_000))
    }

    @Test(arguments: ["not json", "{}", "[1]", "null"])
    func corruptedReferencesFailClosed(json: String) throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId)
        try fixture.repo.saveDraft(draft)
        try fixture.db.executeStatement(
            sql: "UPDATE drafts SET references_json = ? WHERE id = ?;", bindings: [json, draft.id.rawValue]
        )

        #expect(throws: PlatformError.self) { try fixture.repo.fetchDraft(id: draft.id) }
        #expect(throws: PlatformError.self) { try fixture.repo.listDrafts() }
        #expect(throws: PlatformError.self) { try fixture.repo.updateState(id: draft.id, to: .queued) }
    }

    @Test func corruptedRequiredFieldIsNotSilentlyDefaulted() throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId)
        try fixture.repo.saveDraft(draft)
        try fixture.db.executeStatement(sql: "UPDATE drafts SET revision = ? WHERE id = ?;", bindings: ["bad", draft.id.rawValue])

        #expect(throws: PlatformError.self) { try fixture.repo.fetchDraft(id: draft.id) }
        #expect(throws: PlatformError.self) { try fixture.repo.listDrafts() }
    }

    @Test(arguments: [
        OutboxState.draftSaved, .syncPending, .conflictCopy, .queued, .sending,
        .retryWaiting(attempt: 2, nextRetryAtMs: 3000), .failed(reason: "network: unavailable"),
        .resultUnknown(lastAttemptMs: 4000), .sent(sentAtMs: 5000)
    ])
    func validStatesRoundTrip(state: OutboxState) throws {
        let fixture = try DraftFixture()
        defer { fixture.db.close() }
        let draft = DraftEntity(profileId: fixture.profileId, state: state)
        try fixture.repo.saveDraft(draft)
        #expect(try fixture.repo.fetchDraft(id: draft.id)?.state == state)
    }
}

@Suite("Draft schema upgrade")
struct DraftMigrationTests {
    @Test func versionOneDraftSurvivesAdditiveUpgradeWithStableMessageId() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        defer { db.close() }
        let baseline = try #require(MigrationRunner.allMigrations.first)
        for statement in baseline.upSQL { try db.execute(sql: statement) }
        try db.execute(sql: """
            CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ms INTEGER NOT NULL);
            INSERT INTO schema_migrations VALUES (1, 'baseline_schema_and_fts', 1000);
            INSERT INTO profiles (id, name, kind, created_at_ms) VALUES ('legacy-profile', 'Legacy', 'localA', 1000);
            INSERT INTO drafts (id, profile_id, account_id, revision, base_revision, state, to_recipients, subject, body_text, updated_at_ms)
                VALUES ('legacy-draft', 'legacy-profile', 'legacy-account', 7, 4, 'draftSaved', 'to@example.com', 'Old subject', 'Old body', 2000);
        """)

        try MigrationRunner.apply(db: db)
        try MigrationRunner.apply(db: db)

        let repo = DraftRepository(db: db, profileId: ProfileID(rawValue: "legacy-profile"))
        let saved = try #require(try repo.fetchDraft(id: DraftID(rawValue: "legacy-draft")))
        #expect(saved.subject == "Old subject")
        #expect(saved.bodyText == "Old body")
        #expect(saved.toRecipients == "to@example.com")
        #expect(saved.accountId == AccountID(rawValue: "legacy-account"))
        #expect(saved.revision == 7)
        #expect(saved.baseRevision == 4)
        #expect(saved.updatedAtMs == 2000)
        #expect(saved.ccRecipients.isEmpty)
        #expect(saved.bccRecipients.isEmpty)
        #expect(saved.inReplyTo.isEmpty)
        #expect(saved.references.isEmpty)
        #expect(saved.outgoingMessageId == "<legacy-draft@nexusmail.local>")
        #expect(!saved.sentArchiveFailed)
        try repo.saveDraft(saved)
        #expect(try repo.fetchDraft(id: saved.id)?.outgoingMessageId == "<legacy-draft@nexusmail.local>")
    }
}

private enum SaveResult: Sendable { case saved, conflict, unexpectedError }

private struct DraftFixture: Sendable {
    let db: SQLiteDatabase
    let profileId: ProfileID
    let repo: DraftRepository

    init() throws {
        db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        profileId = ProfileID()
        repo = DraftRepository(db: db, profileId: profileId)
        try insertProfile(id: profileId)
    }

    func insertProfile(id: ProfileID) throws {
        try db.executeStatement(
            sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, ?, ?, ?);",
            bindings: [id.rawValue, "Test profile", ProfileKind.localA.rawValue, Int64(1000)]
        )
    }
}

private func expectRevisionConflict(_ operation: () throws -> Void) {
    do {
        try operation()
        Issue.record("Expected revision conflict")
    } catch let error as PlatformError {
        #expect(error.code == .revisionConflict)
    } catch {
        Issue.record("Expected structured revision conflict")
    }
}
