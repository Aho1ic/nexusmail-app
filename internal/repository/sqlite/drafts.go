package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) CreateDraft(ctx context.Context, draft *domain.Draft) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if draft.SourceMessageID != nil {
		// Moved or deleted while its answer was being written: the answer is kept without
		// the link, as one written before is (ON DELETE SET NULL).
		var known int64
		if err := s.db.WithContext(ctx).Model(&domain.Message{}).Where("id = ?", *draft.SourceMessageID).Count(&known).Error; err != nil {
			return err
		}
		if known == 0 {
			draft.SourceMessageID = nil
		}
	}
	return s.db.WithContext(ctx).Create(draft).Error
}

func (s *Store) ListDrafts(ctx context.Context, status string) ([]domain.Draft, error) {
	var drafts []domain.Draft
	query := s.db.WithContext(ctx).Model(&domain.Draft{})
	if status != "" {
		query = query.Where("status = ?", status)
	}
	err := query.Order("updated_at DESC, id DESC").Find(&drafts).Error
	return drafts, err
}

func (s *Store) GetDraft(ctx context.Context, id int64) (domain.Draft, []domain.DraftAttachment, error) {
	var draft domain.Draft
	if err := s.db.WithContext(ctx).First(&draft, id).Error; err != nil {
		return draft, nil, classifyRead(err)
	}
	var attachments []domain.DraftAttachment
	err := s.db.WithContext(ctx).Where("draft_id = ?", id).Order("position, id").Find(&attachments).Error
	return draft, attachments, err
}

func (s *Store) UpdateDraft(ctx context.Context, draft *domain.Draft, expectedRevision int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	result := s.db.WithContext(ctx).Model(&domain.Draft{}).
		Where("id = ? AND revision = ? AND status IN ('draft', 'failed', 'unknown')", draft.ID, expectedRevision).
		Updates(map[string]any{
			"to_json": draft.ToJSON, "cc_json": draft.CCJSON, "bcc_json": draft.BCCJSON,
			"subject": draft.Subject, "body_text": draft.BodyText,
			"revision": expectedRevision + 1, "remote_sync_state": "dirty",
			"updated_at": draft.UpdatedAt,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	draft.Revision = expectedRevision + 1
	return nil
}

// ReconcileRemoteDraft applies last-writer-wins using IMAP INTERNALDATE. A tie
// inside the five-second clock-skew window is preserved as a conflict copy.
func (s *Store) ReconcileRemoteDraft(ctx context.Context, remote *domain.Draft) (domain.Draft, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var result domain.Draft
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var local domain.Draft
		// A row imported before 2026-12-28 has the bare id. Where such a duplicate of our own draft exists already,
		// the row that holds this very copy is the one meant: the other cannot take its place in the folder.
		err := tx.Where("account_id = ? AND rfc_message_id IN (?, ?)", remote.AccountID, remote.RFCMessageID, strings.Trim(remote.RFCMessageID, "<>")).
			Order(clause.OrderBy{Expression: clause.Expr{SQL: "remote_mailbox_id IS ? AND remote_uid_validity IS ? AND remote_uid IS ? DESC, rfc_message_id = ? DESC, id",
				Vars: []any{remote.RemoteMailboxID, remote.RemoteUIDValidity, remote.RemoteUID, remote.RFCMessageID}}}).
			Take(&local).Error
		if errors.Is(err, gorm.ErrRecordNotFound) && remote.RemoteMailboxID != nil && remote.RemoteUID != nil && remote.RemoteUIDValidity != nil {
			// Some providers drop or rewrite Message-Id on APPEND, so a draft we
			// uploaded comes back under a different RFC id and looks new. The
			// remote UID still identifies the row and carries a unique index, so
			// match on it before inserting a duplicate that cannot be stored.
			//
			// Only within the same UIDVALIDITY: after the folder is rebuilt a UID
			// names a different message, and matching on it alone let a new draft
			// overwrite an unrelated one's recipients and text while that row kept
			// its own identity and attachments (2026-12-01 R10).
			err = tx.Where("remote_mailbox_id = ? AND remote_uid_validity = ? AND remote_uid = ?",
				*remote.RemoteMailboxID, *remote.RemoteUIDValidity, *remote.RemoteUID).First(&local).Error
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if err := tx.Create(remote).Error; err != nil {
				return err
			}
			result, changed = *remote, true
			return nil
		}
		if err != nil {
			return err
		}
		remoteTime := remote.UpdatedAt
		if remote.RemoteUpdatedAt != nil {
			remoteTime = *remote.RemoteUpdatedAt
		}
		if local.RemoteUID != nil && remote.RemoteUID != nil && *local.RemoteUID == *remote.RemoteUID && local.RemoteUIDValidity != nil && remote.RemoteUIDValidity != nil && *local.RemoteUIDValidity == *remote.RemoteUIDValidity {
			result = local
			return nil
		}
		delta := local.UpdatedAt - remoteTime
		if delta < 0 {
			delta = -delta
		}
		// A draft the outbox holds (queued, scheduled, waiting to retry, sending,
		// sent) is the content the user sent; another client's newer copy must not
		// change its recipients or text under the worker, or a retry delivers the
		// local attachments to whoever that copy names (2026-12-18 R03). The copy
		// is kept beside it as a conflict copy, as a same-moment edit is.
		inOutbox := !editableDraftStatus(local.Status)
		ownCopy := inOutbox && sameDraftContent(local, *remote)
		if !ownCopy && local.RemoteSyncState == "synced" && local.RemoteUID == nil && !local.RemoteIncomplete && sameDraftText(local, *remote) {
			// So is that of a draft that lost its place: its folder was renamed, or the push
			// was not told the UID. A copy that is incomplete because it has files is ours if
			// the draft has files too.
			ownCopy = !remote.RemoteIncomplete
			if !ownCopy {
				var files int64
				if err := tx.Model(&domain.DraftAttachment{}).Where("draft_id = ?", local.ID).Count(&files).Error; err != nil {
					return err
				}
				ownCopy = files > 0
			}
		}
		if ownCopy {
			// Our own copy coming back under a UID the push could not learn: only
			// where it lives is news.
			location := map[string]any{
				"remote_mailbox_id": remote.RemoteMailboxID, "remote_uid_validity": remote.RemoteUIDValidity,
				"remote_uid": remote.RemoteUID, "remote_updated_at": remote.RemoteUpdatedAt,
			}
			if err := tx.Model(&local).UpdateColumns(location).Error; err != nil {
				return err
			}
			return tx.First(&result, local.ID).Error
		}
		if inOutbox || (local.RemoteSyncState == "dirty" && delta <= 5_000) {
			conflictOf := local.ID
			copy := *remote
			copy.ID = 0
			copy.ConflictOfID = &conflictOf
			copy.RFCMessageID = fmt.Sprintf("<conflict-%d-%d@nexusmail.local>", local.ID, time.Now().UnixNano())
			copy.RemoteSyncState = "conflict"
			copy.Subject = "[冲突副本] " + copy.Subject
			// The remote UID maps to exactly one row and the dirty local draft keeps
			// it, so the copy is stored as a local-only snapshot instead.
			copy.RemoteMailboxID, copy.RemoteUIDValidity, copy.RemoteUID = nil, nil, nil
			if err := tx.Create(&copy).Error; err != nil {
				return err
			}
			result, changed = copy, true
			return nil
		}
		if local.RemoteSyncState == "dirty" && local.UpdatedAt > remoteTime {
			result = local
			return nil
		}
		updates := map[string]any{
			"to_json": remote.ToJSON, "cc_json": remote.CCJSON, "bcc_json": remote.BCCJSON,
			"subject": remote.Subject, "body_text": remote.BodyText,
			"remote_mailbox_id": remote.RemoteMailboxID, "remote_uid_validity": remote.RemoteUIDValidity,
			"remote_uid": remote.RemoteUID, "remote_updated_at": remote.RemoteUpdatedAt,
			"remote_incomplete": remote.RemoteIncomplete,
			"remote_sync_state": "synced", "revision": local.Revision + 1, "updated_at": remoteTime,
		}
		if err := tx.Model(&local).Updates(updates).Error; err != nil {
			return err
		}
		if err := tx.First(&result, local.ID).Error; err != nil {
			return err
		}
		changed = true
		return nil
	})
	return result, changed, err
}

// sameDraftContent reports whether a remote copy says what the row says.
func sameDraftContent(local, remote domain.Draft) bool {
	return !remote.RemoteIncomplete && sameDraftText(local, remote)
}

// sameDraftText leaves out whether the remote copy could be read whole.
func sameDraftText(local, remote domain.Draft) bool {
	return local.ToJSON == remote.ToJSON && local.CCJSON == remote.CCJSON && local.BCCJSON == remote.BCCJSON &&
		local.Subject == remote.Subject && local.BodyText == remote.BodyText
}

// editableDraftStatus is the states UpdateDraft accepts: the user may still
// change the draft, and nothing is delivering it.
func editableDraftStatus(status string) bool {
	return status == "draft" || status == "failed" || status == "unknown"
}

// RecordDraftPush records where a push put the draft's copy, as UpdateDraftRemote
// does (a uid of 0 is stored as no UID). The draft is synced only if nothing
// changed it since the push read it: an attachment added while the APPEND ran is
// not in that copy, and calling it synced would leave the provider's copy
// without it until the next text edit (2026-12-18 R15).
func (s *Store) RecordDraftPush(ctx context.Context, id, readUpdatedAt, mailboxID int64, uidValidity, uid uint32, remoteUpdatedAt int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var remoteUID, remoteValidity any = uid, uidValidity
	if uid == 0 {
		remoteUID, remoteValidity = nil, nil
	}
	// UpdateColumns, here and below: where the copy is changes nothing the user wrote, so
	// updated_at stays. Updates would also set it by itself, in seconds.
	return s.db.WithContext(ctx).Model(&domain.Draft{}).Where("id = ?", id).UpdateColumns(map[string]any{
		"remote_mailbox_id": mailboxID, "remote_uid_validity": remoteValidity, "remote_uid": remoteUID,
		"remote_updated_at": remoteUpdatedAt, "last_error": nil,
		"remote_sync_state": gorm.Expr("CASE WHEN updated_at = ? THEN 'synced' ELSE 'dirty' END", readUpdatedAt),
	}).Error
}

// UpdateDraftRemote records where a draft's remote copy lives.
//
// A uid of 0 means the provider did not say: IMAP UIDs start at 1, and a server
// without UIDPLUS answers APPEND with no UID at all. Both columns are stored NULL
// then. Stored as a real UID, the zero named no message, and the second draft
// recorded that way collided with the first on idx_drafts_remote_uid.
func (s *Store) UpdateDraftRemote(ctx context.Context, id, mailboxID int64, uidValidity, uid uint32, remoteUpdatedAt int64, state string, lastError *string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var remoteUID, remoteValidity any = uid, uidValidity
	if uid == 0 {
		remoteUID, remoteValidity = nil, nil
	}
	return s.db.WithContext(ctx).Model(&domain.Draft{}).Where("id = ?", id).UpdateColumns(map[string]any{
		"remote_mailbox_id": mailboxID, "remote_uid_validity": remoteValidity, "remote_uid": remoteUID,
		"remote_updated_at": remoteUpdatedAt, "remote_sync_state": state, "last_error": lastError,
	}).Error
}

func (s *Store) DeleteDraft(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var draft domain.Draft
		if err := tx.First(&draft, id).Error; err != nil {
			return classifyRead(err)
		}
		if draft.Status == "sending" || draft.Status == "queued" {
			return ErrConflict
		}
		return tx.Delete(&draft).Error
	})
}

// DeleteSyncedDraft tests everything in the deleting statement: the caller decided from
// a listing, and an edit or a send may have come in since.
func (s *Store) DeleteSyncedDraft(ctx context.Context, id, mailboxID int64, uidValidity, uid uint32) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	result := s.db.WithContext(ctx).
		Where(`id = ? AND status = 'draft' AND remote_sync_state = 'synced'
			AND remote_mailbox_id = ? AND remote_uid_validity = ? AND remote_uid = ?`, id, mailboxID, uidValidity, uid).
		Delete(&domain.Draft{})
	return result.RowsAffected > 0, result.Error
}

func (s *Store) CreateBlob(ctx context.Context, blob *domain.BlobObject) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var existing domain.BlobObject
	err := s.db.WithContext(ctx).Where("sha256 = ?", blob.SHA256).First(&existing).Error
	if err == nil {
		blob.ID = existing.ID
		blob.StorageKey = existing.StorageKey
		if blob.Durability == "durable" && existing.Durability != "durable" {
			return s.db.WithContext(ctx).Model(&existing).Updates(map[string]any{"durability": "durable", "last_accessed_at": blob.LastAccessedAt}).Error
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return s.db.WithContext(ctx).Create(blob).Error
}

func (s *Store) GetBlob(ctx context.Context, id int64) (domain.BlobObject, error) {
	var blob domain.BlobObject
	err := s.db.WithContext(ctx).First(&blob, id).Error
	if err != nil {
		return blob, classifyRead(err)
	}
	// Hold writeMu for the LRU bookkeeping: every other write path does, and
	// the row is the input to the eviction decision. Without the lock, a
	// concurrent delete or upsert of the same blob can race the read and the
	// WAL+8 connection pool can return SQLITE_BUSY. The lookup itself does
	// not need the lock, but the touch does.
	//
	// The closure exists so the release is a defer like everywhere else in the
	// package: unlocking by hand meant a panic inside the Update — the driver's,
	// or a future edit's — left writeMu held for the life of the process and
	// deadlocked every write method behind it.
	var touchErr error
	func() {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		touchErr = s.db.WithContext(ctx).Model(&blob).Update("last_accessed_at", time.Now().UnixMilli()).Error
	}()
	if touchErr != nil {
		// The read succeeded; surfacing a write-only error would force callers
		// to retry a fetch that already has the data they need. Log and return
		// the blob as-is: the next read will re-touch the row.
		slog.Warn("touch blob last_accessed_at", "blob_id", id, "error", touchErr)
	}
	return blob, nil
}

// PeekBlob reads a blob row without the LRU touch GetBlob makes, for paths that
// must not write: a public share download is an anonymous request, and the touch
// took writeMu for it.
func (s *Store) PeekBlob(ctx context.Context, id int64) (domain.BlobObject, error) {
	var blob domain.BlobObject
	err := s.db.WithContext(ctx).First(&blob, id).Error
	return blob, classifyRead(err)
}

func (s *Store) DeleteBlob(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.db.WithContext(ctx).Delete(&domain.BlobObject{}, id).Error
}

// DeleteCachedBlob drops a blob row only while it is still in the cache tier, and
// reports whether it did. Eviction decides from a listing that is stale by the time
// it acts: a draft storing the same bytes upgrades the row to durable in place, and
// an unconditional delete then took a draft attachment's bytes with it. Testing the
// tier in the deleting statement, under writeMu, is what makes that a skip.
func (s *Store) DeleteCachedBlob(ctx context.Context, id int64) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, `DELETE FROM blob_objects WHERE id = ? AND durability = 'cache'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) CachedBlobs(ctx context.Context) ([]domain.BlobObject, error) {
	var blobs []domain.BlobObject
	err := s.db.WithContext(ctx).Where("durability = 'cache'").Order("last_accessed_at ASC").Find(&blobs).Error
	return blobs, err
}

// CachedBlobBytes totals the cache tier without materialising it. Eviction runs
// after every cached write, and loading every row just to add up sizes turned a
// body prefetch over a large backlog into a full scan per message.
func (s *Store) CachedBlobBytes(ctx context.Context) (int64, error) {
	var total *int64
	err := s.db.WithContext(ctx).Model(&domain.BlobObject{}).Where("durability = 'cache'").
		Select("sum(size_bytes)").Scan(&total).Error
	if err != nil || total == nil {
		return 0, err
	}
	return *total, nil
}

// UnreferencedDurableBlobs lists durable blobs no row points at any more, oldest
// first, so the maintenance pass can reclaim the disk they hold.
//
// Durable blobs had no reclamation path at all: draft attachments are stored as
// 'durable' (transport/http/handlers_draft.go), DeleteDraft and
// DeleteDraftAttachment only remove the database rows, and Evict only ever
// considers durability='cache'. Every attachment a user ever uploaded therefore
// stayed on disk for the life of the deployment, invisible to every query.
//
// Reclamation has to be by reference count, not by "the draft is gone": storage
// is content-addressed, so one row is shared by every draft, attachment and raw
// message that holds the same bytes, and Put upgrades an existing cache row to
// durable in place rather than writing a second one. All three referencing
// columns are therefore checked. attachments.blob_id and messages.raw_blob_id are
// ON DELETE SET NULL, so missing one of them would not fail loudly — it would
// quietly turn a fetched attachment back into an unfetchable one.
//
// The draft_attachments check subsumes the rule that a draft or an 'unknown' send
// result must keep its bytes (AGENTS.md): those rows live exactly as long as their
// draft does, and 'unknown' is terminal, so nothing deletes them on the app's own
// initiative.
//
// createdBefore is a grace period. An upload becomes a blob before the
// draft_attachments row that references it exists — Put and AddDraftAttachment are
// two statements of one request — so a sweep that ignored age could delete the
// bytes of an upload still in flight.
func (s *Store) UnreferencedDurableBlobs(ctx context.Context, createdBefore int64, limit int) ([]domain.BlobObject, error) {
	var blobs []domain.BlobObject
	// The gw_messages clause is not optional: the unified tenant gateway stores its
	// raw MIME blob id there, and omitting it would let this sweep delete the bytes
	// of a live gateway message — the message row survives, the download 404s.
	err := s.db.WithContext(ctx).Raw(`SELECT * FROM blob_objects b
		WHERE b.durability = 'durable' AND b.created_at < ?
		  AND NOT EXISTS (SELECT 1 FROM draft_attachments da WHERE da.blob_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM attachments a WHERE a.blob_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.raw_blob_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM temp_messages t WHERE t.raw_blob_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM gw_messages g WHERE g.raw_blob_id = b.id)
		ORDER BY b.created_at, b.id LIMIT ?`, createdBefore, limit).Scan(&blobs).Error
	return blobs, err
}

// DeleteUnreferencedBlob atomically deletes a blob only if it is genuinely unreferenced
// by any draft attachment, message attachment, raw message copy, or temp message copy.
func (s *Store) DeleteUnreferencedBlob(ctx context.Context, id int64) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, `DELETE FROM blob_objects
		WHERE id = ?
		  AND NOT EXISTS (SELECT 1 FROM draft_attachments da WHERE da.blob_id = ?)
		  AND NOT EXISTS (SELECT 1 FROM attachments a WHERE a.blob_id = ?)
		  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.raw_blob_id = ?)
		  AND NOT EXISTS (SELECT 1 FROM temp_messages t WHERE t.raw_blob_id = ?)
		  AND NOT EXISTS (SELECT 1 FROM gw_messages g WHERE g.raw_blob_id = ?)`,
		id, id, id, id, id, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// touchEditableDraft marks a draft changed for an attachment edit, under the
// same status guard as UpdateDraft: what the outbox holds is what it delivers,
// so attachments of a queued or retrying draft stay as the user sent them
// (2026-12-18 R03). The change also makes the draft dirty with a newer
// updated_at, so the provider's copy is pushed again and a push already under
// way is not taken for this version (R15). The files are part of what is sent, so
// the revision moves with them: whoever looked at the draft before this did not
// see what it has now.
func touchEditableDraft(tx *gorm.DB, draftID int64) error {
	result := tx.Model(&domain.Draft{}).
		Where("id = ? AND status IN ('draft', 'failed', 'unknown')", draftID).
		Updates(map[string]any{
			"remote_sync_state": "dirty",
			"revision":          gorm.Expr("revision + 1"),
			"updated_at":        gorm.Expr("MAX(?, updated_at + 1)", time.Now().UnixMilli()),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 1 {
		return nil
	}
	var count int64
	if err := tx.Model(&domain.Draft{}).Where("id = ?", draftID).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ports.NotFoundf("draft %d not found", draftID)
	}
	return ports.Conflictf("draft cannot be changed in its current state")
}

func (s *Store) AddDraftAttachment(ctx context.Context, attachment *domain.DraftAttachment) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := touchEditableDraft(tx, attachment.DraftID); err != nil {
			return err
		}
		return tx.Create(attachment).Error
	})
}

func (s *Store) DeleteDraftAttachment(ctx context.Context, draftID, attachmentID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return deleteDraftAttachment(tx, draftID, attachmentID)
	})
}

func deleteDraftAttachment(tx *gorm.DB, draftID, attachmentID int64) error {
	var count int64
	if err := tx.Model(&domain.DraftAttachment{}).Where("id = ? AND draft_id = ?", attachmentID, draftID).Count(&count).Error; err != nil {
		return err
	}
	if count == 1 {
		if err := touchEditableDraft(tx, draftID); err != nil {
			return err
		}
	}
	result := tx.Where("id = ? AND draft_id = ?", attachmentID, draftID).Delete(&domain.DraftAttachment{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		// Classified, so the transport answers 404. A bare gorm.ErrRecordNotFound
		// is unclassified and would be reported as a redacted 500, telling the
		// client its request failed for an unknown reason rather than that the
		// attachment does not exist — or does not belong to this draft.
		return ports.NotFoundf("%w", gorm.ErrRecordNotFound)
	}
	return nil
}

func (s *Store) CreateSession(ctx context.Context, tokenHash, csrfHash []byte, expiresAt, absoluteExpiresAt int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	now := time.Now().UnixMilli()
	_, err := s.sqlDB.ExecContext(ctx, `INSERT INTO web_sessions
        (token_hash, csrf_hash, expires_at, absolute_expires_at, created_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?)`, tokenHash, csrfHash, expiresAt, absoluteExpiresAt, now, now)
	return err
}

func (s *Store) ValidateSession(ctx context.Context, tokenHash []byte, now int64) ([]byte, bool, error) {
	var row struct {
		CSRFHash          []byte `gorm:"column:csrf_hash"`
		ExpiresAt         int64  `gorm:"column:expires_at"`
		AbsoluteExpiresAt int64  `gorm:"column:absolute_expires_at"`
	}
	err := s.sqlDB.QueryRowContext(ctx, "SELECT csrf_hash, expires_at, absolute_expires_at FROM web_sessions WHERE token_hash = ?", tokenHash).
		Scan(&row.CSRFHash, &row.ExpiresAt, &row.AbsoluteExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if row.ExpiresAt == 0 || row.ExpiresAt <= now || row.AbsoluteExpiresAt <= now {
		return nil, false, nil
	}
	return row.CSRFHash, true, nil
}

// TouchSession slides the idle deadline to idleExpiresAt and records the
// activity. MIN clamps the new deadline to absolute_expires_at: without it a
// session that keeps being used just often enough to be renewed would push its
// idle deadline past the absolute cap on every request and never expire, which
// is exactly the property the cap exists to guarantee. Clamping in SQL also
// keeps it one statement, so a concurrent request cannot read a deadline
// between the load and the store.
func (s *Store) TouchSession(ctx context.Context, tokenHash []byte, idleExpiresAt int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx, `UPDATE web_sessions
        SET expires_at = MIN(?, absolute_expires_at), last_seen_at = ?
        WHERE token_hash = ?`, idleExpiresAt, time.Now().UnixMilli(), tokenHash)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx, "DELETE FROM web_sessions WHERE token_hash = ?", tokenHash)
	return err
}

func (s *Store) DeleteExpiredSessions(ctx context.Context, now int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.db.WithContext(ctx).Exec("DELETE FROM web_sessions WHERE expires_at <= ? OR absolute_expires_at <= ?", now, now).Error
}

// ClaimSendableDraft moves one draft into 'sending' and increments its attempt
// count, or reports a conflict if it is not eligible.
//
// A 'retry_wait' draft is only eligible once its backoff has elapsed. The timer
// path (ListDueDraftIDs) already filters on next_attempt_at, but worker.Queue is
// also called directly — the retry button issues one per click — and without the
// check here that second entry claimed the draft the instant the first attempt
// wrote its 5s deadline. The ladder was skipped, the attempt budget was spent on
// back-to-back sends against a server that had just asked for a pause, and the
// draft reached 'failed' early.
func (s *Store) ClaimSendableDraft(ctx context.Context, id int64) (domain.Draft, []domain.DraftAttachment, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var draft domain.Draft
	var attachments []domain.DraftAttachment
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&draft, id).Error; err != nil {
			return err
		}
		if draft.Status != "queued" && draft.Status != "retry_wait" {
			return ErrConflict
		}
		now := time.Now().UnixMilli()
		claim := tx.Model(&domain.Draft{}).Where("id = ? AND status = ?", id, draft.Status)
		if draft.Status == "retry_wait" {
			// 'queued' is deliberately untouched: it means "send now", and a queued
			// draft may still carry the next_attempt_at of an earlier retry round.
			claim = claim.Where("(next_attempt_at IS NULL OR next_attempt_at <= ?)", now)
		}
		result := claim.Updates(map[string]any{
			"status": "sending", "attempt_count": gorm.Expr("attempt_count + 1"), "updated_at": now,
		})
		if result.Error != nil || result.RowsAffected != 1 {
			if result.Error != nil {
				return result.Error
			}
			return ErrConflict
		}
		draft.Status = "sending"
		draft.AttemptCount++
		return tx.Where("draft_id = ?", id).Order("position, id").Find(&attachments).Error
	})
	return draft, attachments, err
}

func (s *Store) ListDueDraftIDs(ctx context.Context, now int64) ([]int64, error) {
	var ids []int64
	err := s.db.WithContext(ctx).Model(&domain.Draft{}).
		Where("status = 'queued' OR (status = 'retry_wait' AND next_attempt_at <= ?)", now).
		Order("COALESCE(next_attempt_at, 0), id").Limit(100).Pluck("id", &ids).Error
	return ids, err
}

// RecoverSendingDrafts turns drafts that were mid-delivery at shutdown into
// 'unknown'. attempt_count goes back to 0 for the same reason the SMTP-level
// unknown in service/send/worker.go resets it: 'unknown' is terminal and only a
// human can requeue it, so that manual retry has to be a clean restart. Left at
// its old value, a draft that crashed on attempt 5 was incremented to 6 by the
// claim, failed the AttemptCount < 5 guard in fail(), and went straight to
// 'failed' without a single retry.
func (s *Store) RecoverSendingDrafts(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	message := "process stopped while SMTP delivery was in progress; delivery result is unknown"
	return s.db.WithContext(ctx).Model(&domain.Draft{}).Where("status = 'sending'").Updates(map[string]any{
		"status": "unknown", "last_error": message, "attempt_count": 0, "updated_at": time.Now().UnixMilli(),
	}).Error
}

func (s *Store) SetDraftDelivery(ctx context.Context, id int64, status string, attemptCount int, nextAttemptAt *int64, smtpCode *int, lastError *string, sentAt *int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.db.WithContext(ctx).Model(&domain.Draft{}).Where("id = ?", id).Updates(map[string]any{
		"status": status, "attempt_count": attemptCount, "next_attempt_at": nextAttemptAt,
		"last_smtp_code": smtpCode, "last_error": lastError, "sent_at": sentAt, "updated_at": time.Now().UnixMilli(),
	}).Error
}

// QueueDraftDelivery moves a draft into the outbox only when it is still in a
// queueable status. A concurrent ClaimSendableDraft can flip the row to
// "sending" between the caller's status check and this write; without the
// predicate the queue would overwrite that claim and the ticker could send the
// same draft twice.
//
// Queueing is the user asking to send — the first time, or again after 'failed'
// or 'unknown' — so it restarts the retry budget: attempt_count back to 0 and no
// pending next_attempt_at. Left as the last run had it, a draft that failed after
// five attempts was claimed as attempt six, failed fail()'s AttemptCount < 5 guard
// and went straight back to 'failed' on its first temporary error. The reset is a
// constant written under the same status predicate, so it cannot regress a retry
// the worker is running: a row the worker owns ('queued', 'sending',
// 'retry_wait') does not match.
//
// expectedRevision is the draft the user looked at when they asked, and only that
// one is queued: another window can have changed the text or added a file since.
// Zero is a caller that does not say.
func (s *Store) QueueDraftDelivery(ctx context.Context, id, expectedRevision int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var found []domain.Draft
	if err := s.db.WithContext(ctx).Select("id", "remote_incomplete").Where("id = ?", id).Limit(1).Find(&found).Error; err != nil {
		return err
	}
	if len(found) == 0 {
		return ports.NotFoundf("draft %d not found", id)
	}
	if found[0].RemoteIncomplete {
		// Sent from here it would go without the attachments or body the provider's
		// copy holds (2026-12-01 R02).
		return ports.Conflictf("%w: this draft has content the web client cannot send; send it from the mail client it came from", ports.ErrDraftIncomplete)
	}
	result := s.db.WithContext(ctx).Model(&domain.Draft{}).
		Where("id = ? AND status IN ('draft', 'failed', 'unknown') AND remote_incomplete = 0 AND ? IN (0, revision)", id, expectedRevision).
		Updates(map[string]any{"status": "queued", "attempt_count": 0, "next_attempt_at": nil, "updated_at": time.Now().UnixMilli()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ports.Conflictf("draft cannot be queued in its current state")
	}
	return nil
}

func (s *Store) CreateSentMessage(ctx context.Context, message *domain.Message, draftID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(message).Error; err != nil {
			var existing domain.Message
			if findErr := tx.Where("account_id = ? AND dedupe_key = ?", message.AccountID, message.DedupeKey).First(&existing).Error; findErr != nil {
				return err
			}
			message.ID = existing.ID
		}
		return tx.Model(&domain.Draft{}).Where("id = ?", draftID).UpdateColumn("sent_message_id", message.ID).Error
	})
	if err == nil {
		// A new message row lands in the sent folder's view, so any memoised
		// unread total that counted it is stale.
		s.invalidateUnreadCache()
	}
	return err
}
