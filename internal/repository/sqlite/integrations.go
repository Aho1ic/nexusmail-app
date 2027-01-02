//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

const pushTargetColumns = `id, name, format, url_ciphertext, url_hint, token_ciphertext, account_ids,
	include_sender, include_subject, include_code, include_link, enabled, failures, last_error,
	last_delivered_at, revision, created_at, updated_at`

type rowScanner interface{ Scan(...any) error }

func scanPushTarget(row rowScanner) (domain.PushTarget, error) {
	var t domain.PushTarget
	var accounts string
	err := row.Scan(&t.ID, &t.Name, &t.Format, &t.URLCiphertext, &t.URLHint, &t.TokenCiphertext, &accounts,
		&t.IncludeSender, &t.IncludeSubject, &t.IncludeCode, &t.IncludeLink, &t.Enabled, &t.Failures, &t.LastError,
		&t.LastDeliveredAt, &t.Revision, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return domain.PushTarget{}, err
	}
	// A list that no longer parses is read as "every account" rather than failing the whole page: the column is
	// only ever written by encodeAccountIDs.
	_ = json.Unmarshal([]byte(accounts), &t.AccountIDs)
	return t, nil
}

func encodeAccountIDs(ids []int64) string {
	if len(ids) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func (s *Store) ListPushTargets(ctx context.Context) ([]domain.PushTarget, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT `+pushTargetColumns+` FROM push_targets ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var targets []domain.PushTarget
	for rows.Next() {
		t, err := scanPushTarget(rows)
		if err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

func (s *Store) GetPushTarget(ctx context.Context, id string) (domain.PushTarget, error) {
	t, err := scanPushTarget(s.sqlDB.QueryRowContext(ctx, `SELECT `+pushTargetColumns+` FROM push_targets WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PushTarget{}, ports.NotFoundf("push target not found")
	}
	return t, err
}

func (s *Store) CreatePushTarget(ctx context.Context, t domain.PushTarget) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx, `INSERT INTO push_targets (`+pushTargetColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', 0, 1, ?, ?)`,
		t.ID, t.Name, t.Format, t.URLCiphertext, t.URLHint, t.TokenCiphertext, encodeAccountIDs(t.AccountIDs),
		t.IncludeSender, t.IncludeSubject, t.IncludeCode, t.IncludeLink, t.Enabled, t.CreatedAt, t.UpdatedAt)
	return err
}

// UpdatePushTarget writes the editable columns. Turning a target on clears its failures, so one the service paused
// starts again from a clean count.
func (s *Store) UpdatePushTarget(ctx context.Context, t domain.PushTarget) (domain.PushTarget, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, `UPDATE push_targets SET
		name = ?, format = ?, url_ciphertext = ?, url_hint = ?, token_ciphertext = ?, account_ids = ?,
		include_sender = ?, include_subject = ?, include_code = ?, include_link = ?,
		failures = CASE WHEN ? AND enabled = 0 THEN 0 ELSE failures END,
		last_error = CASE WHEN ? AND enabled = 0 THEN '' ELSE last_error END,
		enabled = ?, revision = revision + 1, updated_at = ?
		WHERE id = ?`,
		t.Name, t.Format, t.URLCiphertext, t.URLHint, t.TokenCiphertext, encodeAccountIDs(t.AccountIDs),
		t.IncludeSender, t.IncludeSubject, t.IncludeCode, t.IncludeLink,
		t.Enabled, t.Enabled, t.Enabled, t.UpdatedAt, t.ID)
	if err != nil {
		return domain.PushTarget{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return domain.PushTarget{}, err
	} else if n == 0 {
		return domain.PushTarget{}, ports.NotFoundf("push target not found")
	}
	return scanPushTarget(s.sqlDB.QueryRowContext(ctx, `SELECT `+pushTargetColumns+` FROM push_targets WHERE id = ?`, t.ID))
}

func (s *Store) DeletePushTarget(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, `DELETE FROM push_targets WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ports.NotFoundf("push target not found")
	}
	return nil
}

// RecordPushDelivery is one statement, so two deliveries finishing together each count. The revision and enabled
// guards keep a delivery that started before an edit, or after a pause, from writing over the newer state.
func (s *Store) RecordPushDelivery(ctx context.Context, id string, revision int64, errText string, at int64, pauseAfter int) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if errText == "" {
		_, err := s.sqlDB.ExecContext(ctx, `UPDATE push_targets SET failures = 0, last_error = '', last_delivered_at = ?
			WHERE id = ? AND revision = ? AND enabled = 1`, at, id, revision)
		return false, err
	}
	res, err := s.sqlDB.ExecContext(ctx, `UPDATE push_targets SET failures = failures + 1, last_error = ?,
		enabled = CASE WHEN failures + 1 >= ? THEN 0 ELSE enabled END
		WHERE id = ? AND revision = ? AND enabled = 1`, errText, pauseAfter, id, revision)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	var enabled bool
	if err := s.sqlDB.QueryRowContext(ctx, `SELECT enabled FROM push_targets WHERE id = ?`, id).Scan(&enabled); err != nil {
		return false, err
	}
	return !enabled, nil
}

const apiTokenColumns = `id, name, token_hash, scopes, account_ids, temp_mailbox_ids, created_at, expires_at, last_used_at`

func scanAPIToken(row rowScanner) (domain.APIToken, error) {
	var t domain.APIToken
	err := row.Scan(&t.ID, &t.Name, &t.TokenHash, &t.Scopes, &t.AccountIDs, &t.TempMailboxIDs, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt)
	return t, err
}

func (s *Store) CreateAPIToken(ctx context.Context, t domain.APIToken) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx, `INSERT INTO api_tokens (`+apiTokenColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		t.ID, t.Name, t.TokenHash, t.Scopes, t.AccountIDs, t.TempMailboxIDs, t.CreatedAt, t.ExpiresAt)
	return err
}

func (s *Store) ListAPITokens(ctx context.Context) ([]domain.APIToken, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tokens []domain.APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

func (s *Store) GetAPITokenByHash(ctx context.Context, hash []byte) (domain.APIToken, error) {
	t, err := scanAPIToken(s.sqlDB.QueryRowContext(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens WHERE token_hash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.APIToken{}, ports.NotFoundf("api token not found")
	}
	return t, err
}

func (s *Store) DeleteAPIToken(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, `DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ports.NotFoundf("api token not found")
	}
	return nil
}

func (s *Store) TouchAPIToken(ctx context.Context, id string, at int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ? AND last_used_at < ?`, at, id, at)
	return err
}
