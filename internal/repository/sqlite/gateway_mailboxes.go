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

func (s *Store) CreateTempMailbox(ctx context.Context, m *domain.TempMailbox) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	if m.CreatedAt == 0 {
		m.CreatedAt = now
	}
	m.UpdatedAt = now
	if m.Source == "" {
		m.Source = "manual"
	}
	err := s.sqlDB.QueryRowContext(ctx, `INSERT INTO temp_mailboxes
		(domain_id, local_part, address, source, label, expires_at, extend_count, last_message_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		m.DomainID, m.LocalPart, m.Address, m.Source, m.Label,
		m.ExpiresAt, m.ExtendCount, m.LastMessageAt, m.CreatedAt, m.UpdatedAt,
	).Scan(&m.ID)

	if err != nil {
		if isUniqueConstraintViolation(err) {
			return ports.Conflictf("address_taken: %w", err)
		}
		if isForeignKeyConstraintViolation(err) {
			return ports.Conflictf("domain_not_found: %w", err)
		}
		return err
	}
	return nil
}

func (s *Store) ListTempMailboxes(ctx context.Context, now int64) ([]ports.TempMailboxSummary, error) {
	query := `SELECT
		m.id, m.domain_id, m.local_part, m.address, m.source, m.label,
		m.expires_at, m.extend_count, m.last_message_at, m.created_at, m.updated_at,
		COUNT(msg.id) AS message_count,
		COALESCE(SUM(CASE WHEN msg.is_read = 0 THEN 1 ELSE 0 END), 0) AS unread_count,
		(SELECT otp_code FROM temp_messages WHERE mailbox_id = m.id AND otp_code IS NOT NULL AND otp_code != '' ORDER BY received_at DESC, id DESC LIMIT 1) AS latest_otp
		FROM temp_mailboxes m
		LEFT JOIN temp_messages msg ON msg.mailbox_id = m.id
		WHERE (? <= 0 OR m.expires_at IS NULL OR m.expires_at > ?)
		GROUP BY m.id
		ORDER BY m.created_at DESC`

	rows, err := s.sqlDB.QueryContext(ctx, query, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []ports.TempMailboxSummary
	for rows.Next() {
		var sum ports.TempMailboxSummary
		var m = &sum.Mailbox
		err := rows.Scan(
			&m.ID, &m.DomainID, &m.LocalPart, &m.Address, &m.Source, &m.Label,
			&m.ExpiresAt, &m.ExtendCount, &m.LastMessageAt, &m.CreatedAt, &m.UpdatedAt,
			&sum.MessageCount, &sum.UnreadCount, &sum.LatestOTP,
		)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, sum)
	}
	return summaries, rows.Err()
}

func (s *Store) GetTempMailbox(ctx context.Context, id int64) (domain.TempMailbox, error) {
	row := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, domain_id, local_part, address, source, label, expires_at,
		extend_count, last_message_at, created_at, updated_at
		FROM temp_mailboxes WHERE id = ?`, id)

	var m domain.TempMailbox
	err := scanTempMailboxRow(row, &m)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TempMailbox{}, ports.NotFoundf("mailbox_not_found")
	}
	return m, err
}

func (s *Store) GetTempMailboxByAddress(ctx context.Context, address string) (domain.TempMailbox, error) {
	row := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, domain_id, local_part, address, source, label, expires_at,
		extend_count, last_message_at, created_at, updated_at
		FROM temp_mailboxes WHERE address = ? COLLATE NOCASE`, strings.TrimSpace(address))

	var m domain.TempMailbox
	err := scanTempMailboxRow(row, &m)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TempMailbox{}, ports.NotFoundf("mailbox_not_found")
	}
	return m, err
}

func (s *Store) LookupLiveTempMailboxes(ctx context.Context, addresses []string, now int64) (map[string]domain.TempMailbox, error) {
	result := make(map[string]domain.TempMailbox)
	if len(addresses) == 0 {
		return result, nil
	}

	placeholders := make([]string, len(addresses))
	args := make([]any, 0, len(addresses)+1)
	for i, addr := range addresses {
		placeholders[i] = "?"
		args = append(args, strings.TrimSpace(addr))
	}
	args = append(args, now)

	query := `SELECT
		id, domain_id, local_part, address, source, label, expires_at,
		extend_count, last_message_at, created_at, updated_at
		FROM temp_mailboxes
		WHERE address IN (` + strings.Join(placeholders, ",") + `) COLLATE NOCASE
		  AND (expires_at IS NULL OR expires_at > ?)`

	rows, err := s.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var m domain.TempMailbox
		if err := scanTempMailbox(rows, &m); err != nil {
			return nil, err
		}
		result[strings.ToLower(m.Address)] = m
	}
	return result, rows.Err()
}

func (s *Store) ExtendTempMailbox(ctx context.Context, id int64, step time.Duration, maxLifetime time.Duration, now int64) (domain.TempMailbox, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	stepMs := step.Milliseconds()
	maxMs := maxLifetime.Milliseconds()

	// Atomic update matching §6.2
	query := `UPDATE temp_mailboxes
		SET expires_at = CASE WHEN ? > 0 THEN MIN(expires_at + ?, created_at + ?)
		                      ELSE expires_at + ? END,
		    extend_count = extend_count + 1, updated_at = ?
		WHERE id = ? AND expires_at IS NOT NULL AND expires_at > ?
		  AND (? <= 0 OR expires_at < created_at + ?)
		RETURNING id, domain_id, local_part, address, source, label, expires_at, extend_count, last_message_at, created_at, updated_at`

	row := s.sqlDB.QueryRowContext(ctx, query,
		maxMs, stepMs, maxMs,
		stepMs, now,
		id, now,
		maxMs, maxMs,
	)

	var m domain.TempMailbox
	err := scanTempMailboxRow(row, &m)
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.TempMailbox{}, err
	}

	// 0 rows updated: re-read to distinguish why it failed
	var existing domain.TempMailbox
	checkRow := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, domain_id, local_part, address, source, label, expires_at,
		extend_count, last_message_at, created_at, updated_at
		FROM temp_mailboxes WHERE id = ?`, id)
	checkErr := scanTempMailboxRow(checkRow, &existing)
	if errors.Is(checkErr, sql.ErrNoRows) {
		return domain.TempMailbox{}, ports.NotFoundf("mailbox_not_found")
	}
	if checkErr != nil {
		return domain.TempMailbox{}, checkErr
	}

	if existing.ExpiresAt == nil {
		return domain.TempMailbox{}, ports.Conflictf("mailbox_pinned")
	}
	if *existing.ExpiresAt <= now {
		return domain.TempMailbox{}, ports.NotFoundf("mailbox_not_found")
	}
	if maxMs > 0 && *existing.ExpiresAt >= existing.CreatedAt+maxMs {
		return domain.TempMailbox{}, ports.Conflictf("extend_limit_reached")
	}

	return domain.TempMailbox{}, ports.Conflictf("extend_failed")
}

func (s *Store) UpdateTempMailbox(ctx context.Context, id int64, patch ports.TempMailboxPatch) (domain.TempMailbox, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	var setClauses []string
	var args []any

	if patch.Label != nil {
		setClauses = append(setClauses, "label = ?")
		args = append(args, *patch.Label)
	}
	if patch.Pinned != nil {
		if *patch.Pinned {
			setClauses = append(setClauses, "expires_at = NULL")
		} else if patch.ExpiresAt != nil {
			setClauses = append(setClauses, "expires_at = ?")
			args = append(args, *patch.ExpiresAt)
		}
	} else if patch.ExpiresAt != nil {
		setClauses = append(setClauses, "expires_at = ?")
		args = append(args, *patch.ExpiresAt)
	}

	if len(setClauses) == 0 {
		return s.GetTempMailbox(ctx, id)
	}

	setClauses = append(setClauses, "updated_at = ?")
	args = append(args, now, id)

	query := `UPDATE temp_mailboxes SET ` + strings.Join(setClauses, ", ") + `
		WHERE id = ?
		RETURNING id, domain_id, local_part, address, source, label, expires_at, extend_count, last_message_at, created_at, updated_at`

	row := s.sqlDB.QueryRowContext(ctx, query, args...)
	var m domain.TempMailbox
	err := scanTempMailboxRow(row, &m)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TempMailbox{}, ports.NotFoundf("mailbox_not_found")
	}
	return m, err
}

func (s *Store) DeleteTempMailbox(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "DELETE FROM temp_mailboxes WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("mailbox_not_found")
	}
	return nil
}

func (s *Store) DeleteExpiredTempMailboxes(ctx context.Context, now int64, limit int) ([]int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if limit <= 0 {
		limit = 200
	}

	rows, err := s.sqlDB.QueryContext(ctx, `SELECT id FROM temp_mailboxes
		WHERE expires_at IS NOT NULL AND expires_at <= ?
		ORDER BY expires_at ASC LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return ids, err
	}

	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}

	_, err = s.sqlDB.ExecContext(ctx,
		"DELETE FROM temp_mailboxes WHERE id IN ("+strings.Join(placeholders, ",")+")",
		args...)
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func scanTempMailbox(rows *sql.Rows, m *domain.TempMailbox) error {
	return rows.Scan(
		&m.ID, &m.DomainID, &m.LocalPart, &m.Address, &m.Source, &m.Label,
		&m.ExpiresAt, &m.ExtendCount, &m.LastMessageAt, &m.CreatedAt, &m.UpdatedAt,
	)
}

func scanTempMailboxRow(row *sql.Row, m *domain.TempMailbox) error {
	return row.Scan(
		&m.ID, &m.DomainID, &m.LocalPart, &m.Address, &m.Source, &m.Label,
		&m.ExpiresAt, &m.ExtendCount, &m.LastMessageAt, &m.CreatedAt, &m.UpdatedAt,
	)
}
