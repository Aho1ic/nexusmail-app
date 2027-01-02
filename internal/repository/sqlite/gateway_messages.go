//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func (s *Store) IngestTempMessages(ctx context.Context, inputs []ports.TempMessageInput) ([]ports.TempIngestResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	results := make([]ports.TempIngestResult, 0, len(inputs))
	now := time.Now().UnixMilli()

	for _, input := range inputs {
		msg := input.Message
		if msg.ReceivedAt == 0 {
			msg.ReceivedAt = now
		}
		if msg.CreatedAt == 0 {
			msg.CreatedAt = now
		}

		// 1. Check mailbox liveness inside transaction
		var domainID int64
		var expiresAt *int64
		err := tx.QueryRowContext(ctx, "SELECT domain_id, expires_at FROM temp_mailboxes WHERE id = ?", msg.MailboxID).Scan(&domainID, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			results = append(results, ports.TempIngestResult{
				Recipient: msg.Recipients,
				Status:    "unknown",
			})
			continue
		}
		if err != nil {
			return nil, err
		}

		if expiresAt != nil && *expiresAt <= msg.ReceivedAt {
			results = append(results, ports.TempIngestResult{
				Recipient: msg.Recipients,
				Status:    "expired",
			})
			continue
		}

		// 2. Insert with ON CONFLICT DO NOTHING
		insertSQL := `INSERT INTO temp_messages
			(mailbox_id, dedupe_key, rfc_message_id, envelope_from, sender, from_json, recipients,
			 subject, snippet, body_text, body_html, otp_code, attachments_json, has_attachments,
			 raw_blob_id, size_bytes, ingress, is_read, loop_detected, received_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(mailbox_id, dedupe_key) DO NOTHING
			RETURNING id`

		var messageID int64
		err = tx.QueryRowContext(ctx, insertSQL,
			msg.MailboxID, msg.DedupeKey, msg.RFCMessageID, msg.EnvelopeFrom, msg.Sender, msg.FromJSON, msg.Recipients,
			msg.Subject, msg.Snippet, msg.BodyText, msg.BodyHTML, msg.OTPCode, msg.AttachmentsJSON, msg.HasAttachments,
			msg.RawBlobID, msg.SizeBytes, msg.Ingress, msg.IsRead, msg.LoopDetected, msg.ReceivedAt, msg.CreatedAt,
		).Scan(&messageID)

		if err == nil {
			// Delivered successfully
			_, _ = tx.ExecContext(ctx, "UPDATE temp_mailboxes SET last_message_at = ?, updated_at = ? WHERE id = ?", msg.ReceivedAt, now, msg.MailboxID)
			_, _ = tx.ExecContext(ctx, "UPDATE temp_domains SET last_inbound_at = ?, updated_at = ? WHERE id = ?", msg.ReceivedAt, now, domainID)

			results = append(results, ports.TempIngestResult{
				Recipient: msg.Recipients,
				Status:    "delivered",
				MessageID: messageID,
			})
		} else if errors.Is(err, sql.ErrNoRows) {
			// Duplicate: find existing message id
			var existingID int64
			findErr := tx.QueryRowContext(ctx, "SELECT id FROM temp_messages WHERE mailbox_id = ? AND dedupe_key = ?", msg.MailboxID, msg.DedupeKey).Scan(&existingID)
			if findErr == nil {
				results = append(results, ports.TempIngestResult{
					Recipient: msg.Recipients,
					Status:    "duplicate",
					MessageID: existingID,
				})
			} else {
				results = append(results, ports.TempIngestResult{
					Recipient: msg.Recipients,
					Status:    "duplicate",
				})
			}
		} else {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Store) ListTempMessages(ctx context.Context, filter ports.TempMessageFilter) (ports.TempMessagePage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	var whereClauses []string
	var args []any
	useFTS := false
	ftsQuery := ""

	if filter.MailboxID != nil {
		whereClauses = append(whereClauses, "temp_messages.mailbox_id = ?")
		args = append(args, *filter.MailboxID)
	}
	if filter.MailboxIDs != nil {
		whereClauses = append(whereClauses, "temp_messages.mailbox_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(filter.MailboxIDs)), ",")+")")
		for _, id := range filter.MailboxIDs {
			args = append(args, id)
		}
	}

	if filter.Query != "" {
		if ftsSearchable(filter.Query) {
			useFTS = true
			ftsQuery = ftsPrefix(filter.Query)
		} else {
			like := "%" + escapeLike(filter.Query) + "%"
			whereClauses = append(whereClauses, "(temp_messages.subject LIKE ? ESCAPE '\\' OR temp_messages.sender LIKE ? ESCAPE '\\' OR temp_messages.recipients LIKE ? ESCAPE '\\' OR temp_messages.body_text LIKE ? ESCAPE '\\')")
			args = append(args, like, like, like, like)
		}
	}

	if filter.Cursor != "" {
		cursor, err := decodeCursor(filter.Cursor)
		if err != nil {
			return ports.TempMessagePage{}, err
		}
		whereClauses = append(whereClauses, "(temp_messages.received_at < ? OR (temp_messages.received_at = ? AND temp_messages.id < ?))")
		args = append(args, cursor.ReceivedAt, cursor.ReceivedAt, cursor.ID)
	}

	query := "SELECT temp_messages.id, temp_messages.mailbox_id, temp_messages.dedupe_key, temp_messages.rfc_message_id, temp_messages.envelope_from, temp_messages.sender, temp_messages.from_json, temp_messages.recipients, temp_messages.subject, temp_messages.snippet, temp_messages.body_text, temp_messages.body_html, temp_messages.otp_code, temp_messages.attachments_json, temp_messages.has_attachments, temp_messages.raw_blob_id, temp_messages.size_bytes, temp_messages.ingress, temp_messages.is_read, temp_messages.loop_detected, temp_messages.received_at, temp_messages.created_at FROM temp_messages"

	if useFTS {
		query += " JOIN temp_message_fts ON temp_message_fts.rowid = temp_messages.id"
		whereClauses = append([]string{"temp_message_fts MATCH ?"}, whereClauses...)
		args = append([]any{ftsQuery}, args...)
	}

	if len(whereClauses) > 0 {
		query += " WHERE " + strings.Join(whereClauses, " AND ")
	}

	query += " ORDER BY temp_messages.received_at DESC, temp_messages.id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return ports.TempMessagePage{}, err
	}
	defer rows.Close()

	var items []domain.TempMessage
	for rows.Next() {
		var m domain.TempMessage
		if err := scanTempMessage(rows, &m); err != nil {
			return ports.TempMessagePage{}, err
		}
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		return ports.TempMessagePage{}, err
	}

	page := ports.TempMessagePage{Items: items}
	if len(items) > limit {
		last := items[limit-1]
		page.Items = items[:limit]
		page.NextCursor = encodeCursor(cursorValue{ReceivedAt: last.ReceivedAt, ID: last.ID})
	}
	return page, nil
}

func (s *Store) GetTempMessage(ctx context.Context, id int64) (domain.TempMessage, error) {
	query := `SELECT id, mailbox_id, dedupe_key, rfc_message_id, envelope_from, sender, from_json, recipients,
		subject, snippet, body_text, body_html, otp_code, attachments_json, has_attachments,
		raw_blob_id, size_bytes, ingress, is_read, loop_detected, received_at, created_at
		FROM temp_messages WHERE id = ?`

	row := s.sqlDB.QueryRowContext(ctx, query, id)
	var m domain.TempMessage
	err := scanTempMessageRow(row, &m)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TempMessage{}, ports.NotFoundf("message_not_found")
	}
	return m, err
}

func (s *Store) SetTempMessageRead(ctx context.Context, id int64, isRead bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "UPDATE temp_messages SET is_read = ? WHERE id = ?", isRead, id)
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

func (s *Store) DeleteTempMessage(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "DELETE FROM temp_messages WHERE id = ?", id)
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

func (s *Store) DeleteExpiredTempMessages(ctx context.Context, retentionCutoff int64, limit int) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if limit <= 0 {
		limit = 200
	}

	query := `DELETE FROM temp_messages WHERE id IN (
		SELECT tm.id FROM temp_messages tm
		JOIN temp_mailboxes mb ON mb.id = tm.mailbox_id
		WHERE mb.expires_at IS NULL AND tm.received_at < ?
		LIMIT ?
	)`

	res, err := s.sqlDB.ExecContext(ctx, query, retentionCutoff, limit)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanTempMessage(rows *sql.Rows, m *domain.TempMessage) error {
	return rows.Scan(
		&m.ID, &m.MailboxID, &m.DedupeKey, &m.RFCMessageID, &m.EnvelopeFrom, &m.Sender,
		&m.FromJSON, &m.Recipients, &m.Subject, &m.Snippet, &m.BodyText, &m.BodyHTML,
		&m.OTPCode, &m.AttachmentsJSON, &m.HasAttachments, &m.RawBlobID, &m.SizeBytes,
		&m.Ingress, &m.IsRead, &m.LoopDetected, &m.ReceivedAt, &m.CreatedAt,
	)
}

func scanTempMessageRow(row *sql.Row, m *domain.TempMessage) error {
	return row.Scan(
		&m.ID, &m.MailboxID, &m.DedupeKey, &m.RFCMessageID, &m.EnvelopeFrom, &m.Sender,
		&m.FromJSON, &m.Recipients, &m.Subject, &m.Snippet, &m.BodyText, &m.BodyHTML,
		&m.OTPCode, &m.AttachmentsJSON, &m.HasAttachments, &m.RawBlobID, &m.SizeBytes,
		&m.Ingress, &m.IsRead, &m.LoopDetected, &m.ReceivedAt, &m.CreatedAt,
	)
}
