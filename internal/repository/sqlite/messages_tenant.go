//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// gwMessageColumns is the read-path projection. It matches scanTenantMessage and
// deliberately excludes owner-only bookkeeping the client never sees.
const gwMessageColumns = `id, owner_id, mailbox_id, dedup_key, from_addr, to_addr, subject, snippet,
	otp_codes, attachments_json, body_text, body_html, is_read, is_starred, raw_blob_id,
	received_at_ms, revision`

func scanTenantMessage(scan func(dest ...any) error, m *domain.TenantMessage) error {
	return scan(
		&m.ID, &m.OwnerID, &m.MailboxID, &m.DedupKey, &m.FromAddr, &m.ToAddr, &m.Subject, &m.Snippet,
		&m.OTPCodes, &m.AttachmentsJSON, &m.BodyText, &m.BodyHTML, &m.IsRead, &m.IsStarred, &m.RawBlobID,
		&m.ReceivedAtMs, &m.Revision,
	)
}

// ListTenantMessages returns one owner-scoped page, newest first.
//
// The cursor is the last id of the previous page, base64url-encoded. It is validated
// rather than trusted: a cursor is just a number, so without a check two tenants'
// pages would be interchangeable and a caller could walk another owner's mailbox by
// replaying an id. The mailbox check is what makes the cursor safe — the query is
// already scoped to (owner, mailbox), so a foreign id simply has no row.
func (s *Store) ListTenantMessages(ctx context.Context, ownerID string, mailboxID int64, cursor string, limit int) (domain.TenantMessagePage, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	// Confirm the mailbox belongs to the caller before listing anything. Without this
	// an empty foreign mailbox would return an empty page instead of not found, which
	// leaks that the id exists.
	if _, err := s.GetTenantMailbox(ctx, ownerID, mailboxID); err != nil {
		return domain.TenantMessagePage{}, err
	}

	args := []any{ownerID, mailboxID}
	query := `SELECT ` + gwMessageColumns + ` FROM gw_messages WHERE owner_id = ? AND mailbox_id = ?`
	if cursor != "" {
		after, err := decodeMessageCursor(cursor)
		if err != nil {
			return domain.TenantMessagePage{}, err
		}
		query += ` AND id < ?`
		args = append(args, after)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	// One extra row tells us whether a next page exists without a second count query.
	args = append(args, limit+1)

	rows, err := s.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return domain.TenantMessagePage{}, err
	}
	defer func() { _ = rows.Close() }()

	var items []domain.TenantMessage
	for rows.Next() {
		var m domain.TenantMessage
		if err := scanTenantMessage(rows.Scan, &m); err != nil {
			return domain.TenantMessagePage{}, err
		}
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		return domain.TenantMessagePage{}, err
	}

	page := domain.TenantMessagePage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		page.NextCursor = encodeMessageCursor(page.Items[len(page.Items)-1].ID)
	}
	if page.Items == nil {
		page.Items = []domain.TenantMessage{}
	}
	return page, nil
}

// GetTenantMessage returns one message, scoped to owner and mailbox. The composite
// predicate is the authorization: a message id from another owner matches no row and
// is reported as not found rather than filtered after the fact.
func (s *Store) GetTenantMessage(ctx context.Context, ownerID string, mailboxID, messageID int64) (domain.TenantMessage, error) {
	var m domain.TenantMessage
	err := scanTenantMessage(
		s.sqlDB.QueryRowContext(ctx,
			`SELECT `+gwMessageColumns+` FROM gw_messages WHERE id = ? AND owner_id = ? AND mailbox_id = ?`,
			messageID, ownerID, mailboxID,
		).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMessage{}, ports.NotFoundf("message_not_found")
	}
	if err != nil {
		return domain.TenantMessage{}, err
	}
	return m, nil
}

// SetTenantMessageFlags applies a flag patch under an optimistic lock. The revision
// is part of the WHERE clause, so a client holding a stale view loses the race with a
// conflict instead of overwriting a flag it never saw.
func (s *Store) SetTenantMessageFlags(ctx context.Context, ownerID string, mailboxID, messageID int64, revision int, patch ports.MessageFlagsPatch) (domain.TenantMessage, error) {
	if patch.IsRead == nil && patch.IsStarred == nil {
		return domain.TenantMessage{}, ports.Invalidf("no updatable fields supplied")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return domain.TenantMessage{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var rows int64
	if patch.IsRead != nil {
		res, err := tx.ExecContext(ctx,
			`UPDATE gw_messages SET is_read = ?, revision = revision + 1
			 WHERE id = ? AND owner_id = ? AND mailbox_id = ? AND revision = ?`,
			*patch.IsRead, messageID, ownerID, mailboxID, revision,
		)
		if err != nil {
			return domain.TenantMessage{}, err
		}
		if rows, err = res.RowsAffected(); err != nil {
			return domain.TenantMessage{}, err
		}
	}
	if patch.IsStarred != nil {
		res, err := tx.ExecContext(ctx,
			`UPDATE gw_messages SET is_starred = ?, revision = revision + 1
			 WHERE id = ? AND owner_id = ? AND mailbox_id = ? AND revision = ?`,
			*patch.IsStarred, messageID, ownerID, mailboxID, revision,
		)
		if err != nil {
			return domain.TenantMessage{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return domain.TenantMessage{}, err
		}
		rows += n
	}
	if rows == 0 {
		// Either the message does not exist for this owner or the revision is stale.
		// Distinguishing them needs a read, and the read tells the truth.
		if _, err := loadTenantMessageTx(ctx, tx, ownerID, mailboxID, messageID); err != nil {
			return domain.TenantMessage{}, err
		}
		return domain.TenantMessage{}, ports.Conflictf("revision_conflict: the message changed since it was read")
	}

	m, err := loadTenantMessageTx(ctx, tx, ownerID, mailboxID, messageID)
	if err != nil {
		return domain.TenantMessage{}, err
	}
	return m, tx.Commit()
}

// DeleteTenantMessage removes one owner-scoped message. A foreign id deletes nothing
// and reports not found, so the response cannot be used as an existence oracle.
func (s *Store) DeleteTenantMessage(ctx context.Context, ownerID string, mailboxID, messageID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx,
		`DELETE FROM gw_messages WHERE id = ? AND owner_id = ? AND mailbox_id = ?`,
		messageID, ownerID, mailboxID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("message_not_found")
	}
	return nil
}

func loadTenantMessageTx(ctx context.Context, tx *sql.Tx, ownerID string, mailboxID, messageID int64) (domain.TenantMessage, error) {
	var m domain.TenantMessage
	err := scanTenantMessage(
		tx.QueryRowContext(ctx,
			`SELECT `+gwMessageColumns+` FROM gw_messages WHERE id = ? AND owner_id = ? AND mailbox_id = ?`,
			messageID, ownerID, mailboxID,
		).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMessage{}, ports.NotFoundf("message_not_found")
	}
	return m, err
}

// GetTenantMessageByID returns a message by id, owner-scoped.
func (s *Store) GetTenantMessageByID(ctx context.Context, ownerID string, messageID int64) (domain.TenantMessage, error) {
	var m domain.TenantMessage
	err := scanTenantMessage(
		s.sqlDB.QueryRowContext(ctx,
			`SELECT `+gwMessageColumns+` FROM gw_messages WHERE id = ? AND owner_id = ?`,
			messageID, ownerID,
		).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMessage{}, ports.NotFoundf("message_not_found")
	}
	if err != nil {
		return domain.TenantMessage{}, err
	}
	return m, nil
}

// DeleteTenantMailbox removes a mailbox and everything that references it.
//
// The capacity reservation is released in the same transaction before the delete: the
// reservation row cascades away with the mailbox, so a delete that skipped this left the
// scope's counters charged for a mailbox that no longer exists, and enough deletes made
// the scope refuse every new mailbox.
func (s *Store) DeleteTenantMailbox(ctx context.Context, ownerID string, mailboxID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := releaseReservationTx(ctx, tx, ownerID, "", mailboxID, time.Now().UnixMilli()); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM gw_mailboxes WHERE id = ? AND owner_id = ?`, mailboxID, ownerID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("mailbox not found")
	}
	return tx.Commit()
}

// RenewTenantReadLease extends a mailbox's offline read lease after an authenticated online read
// (DEC-22: "授权到期必须联网续验"). The lease never shrinks and never passes the read deadline, so a
// renewal cannot widen access beyond the content's own lifetime.
func (s *Store) RenewTenantReadLease(ctx context.Context, ownerID string, mailboxID, leaseUntilMs int64) (domain.TenantMailbox, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var m domain.TenantMailbox
	err := scanTenantMailbox(
		s.sqlDB.QueryRowContext(ctx,
			`UPDATE gw_mailboxes
			 SET offline_read_lease_until_ms = MAX(offline_read_lease_until_ms, MIN(?, read_until_ms))
			 WHERE id = ? AND owner_id = ?
			 RETURNING `+gwMailboxColumns,
			leaseUntilMs, mailboxID, ownerID,
		).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMailbox{}, ports.NotFoundf("mailbox not found")
	}
	if err != nil {
		return domain.TenantMailbox{}, err
	}
	return m, nil
}

// ExtendTenantMailbox pushes both deadlines forward by the same amount, so the
// read-only window keeps its relationship to reception rather than collapsing onto
// the old accept deadline.
func (s *Store) ExtendTenantMailbox(ctx context.Context, ownerID string, mailboxID, durationMs int64) (domain.TenantMailbox, error) {
	if durationMs <= 0 {
		return domain.TenantMailbox{}, ports.Invalidf("extension duration must be positive")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var m domain.TenantMailbox
	err := scanTenantMailbox(
		s.sqlDB.QueryRowContext(ctx,
			`UPDATE gw_mailboxes
			 SET accept_until_ms = accept_until_ms + ?,
			     read_until_ms = read_until_ms + ?,
			     revision = revision + 1
			 WHERE id = ? AND owner_id = ?
			 RETURNING `+gwMailboxColumns,
			durationMs, durationMs, mailboxID, ownerID,
		).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMailbox{}, ports.NotFoundf("mailbox not found")
	}
	if err != nil {
		return domain.TenantMailbox{}, err
	}
	return m, nil
}

// encodeMessageCursor renders a page cursor. It is opaque on purpose: a client that
// parses it would start constructing its own, and the only thing that makes a cursor
// safe is that the server ignores its meaning beyond "the last id I sent".
func encodeMessageCursor(id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("m:" + strconv.FormatInt(id, 10)))
}

func decodeMessageCursor(cursor string) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, ports.Invalidf("invalid_cursor")
	}
	value, ok := stringsCutPrefix(string(raw), "m:")
	if !ok {
		return 0, ports.Invalidf("invalid_cursor")
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, ports.Invalidf("invalid_cursor")
	}
	return id, nil
}

func stringsCutPrefix(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && s[:len(prefix)] == prefix {
		return s[len(prefix):], true
	}
	return s, false
}

// defaultJSONArray guarantees a JSON array literal for a column the contract types as
// an array: an empty value must be `[]`, never an empty string or `null`.
func defaultJSONArray(value string) string {
	if value == "" {
		return "[]"
	}
	return value
}

// otpCodesJSON renders the extracted codes as the JSON array the contract requires.
// A nil slice must marshal to `[]`, not `null`, or the contract's required array type
// is violated for a message with no code.
func otpCodesJSON(codes []string) string {
	if codes == nil {
		codes = []string{}
	}
	encoded, err := json.Marshal(codes)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}
