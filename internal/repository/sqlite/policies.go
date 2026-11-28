//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func (s *Store) CreateMailPolicy(ctx context.Context, p *domain.MailPolicy) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	if p.CreatedAt == 0 {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	p.Revision = 1

	err := s.sqlDB.QueryRowContext(ctx, `INSERT INTO mail_policies
		(name, enabled, position, condition_mode, conditions_json, actions_json, secrets_ciphertext, stop_on_match, revision, last_run_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		p.Name, p.Enabled, p.Position, p.ConditionMode, p.ConditionsJSON,
		p.ActionsJSON, p.SecretsCiphertext, p.StopOnMatch, p.Revision,
		p.LastRunAt, p.CreatedAt, p.UpdatedAt,
	).Scan(&p.ID)

	return err
}

func (s *Store) ListMailPolicies(ctx context.Context) ([]domain.MailPolicy, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT
		id, name, enabled, position, condition_mode, conditions_json, actions_json,
		secrets_ciphertext, stop_on_match, revision, last_run_at, created_at, updated_at
		FROM mail_policies ORDER BY position ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var policies []domain.MailPolicy
	for rows.Next() {
		var p domain.MailPolicy
		if err := scanMailPolicy(rows, &p); err != nil {
			return nil, err
		}
		policies = append(policies, p)
	}
	return policies, rows.Err()
}

func (s *Store) GetMailPolicy(ctx context.Context, id int64) (domain.MailPolicy, error) {
	row := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, name, enabled, position, condition_mode, conditions_json, actions_json,
		secrets_ciphertext, stop_on_match, revision, last_run_at, created_at, updated_at
		FROM mail_policies WHERE id = ?`, id)

	var p domain.MailPolicy
	err := scanMailPolicyRow(row, &p)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MailPolicy{}, ports.NotFoundf("policy_not_found")
	}
	return p, err
}

func (s *Store) UpdateMailPolicy(ctx context.Context, p *domain.MailPolicy, expectedRevision int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	newRevision := expectedRevision + 1

	res, err := s.sqlDB.ExecContext(ctx, `UPDATE mail_policies
		SET name = ?, enabled = ?, position = ?, condition_mode = ?, conditions_json = ?,
		    actions_json = ?, secrets_ciphertext = ?, stop_on_match = ?, revision = ?, updated_at = ?
		WHERE id = ? AND revision = ?`,
		p.Name, p.Enabled, p.Position, p.ConditionMode, p.ConditionsJSON,
		p.ActionsJSON, p.SecretsCiphertext, p.StopOnMatch, newRevision, now,
		p.ID, expectedRevision,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.Conflictf("revision_conflict")
	}
	p.Revision = newRevision
	p.UpdatedAt = now
	return nil
}

func (s *Store) ReorderMailPolicies(ctx context.Context, ids []int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for pos, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE mail_policies SET position = ? WHERE id = ?", pos, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteMailPolicy(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "DELETE FROM mail_policies WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("policy_not_found")
	}
	return nil
}

func scanMailPolicy(rows *sql.Rows, p *domain.MailPolicy) error {
	return rows.Scan(
		&p.ID, &p.Name, &p.Enabled, &p.Position, &p.ConditionMode, &p.ConditionsJSON,
		&p.ActionsJSON, &p.SecretsCiphertext, &p.StopOnMatch, &p.Revision,
		&p.LastRunAt, &p.CreatedAt, &p.UpdatedAt,
	)
}

func scanMailPolicyRow(row *sql.Row, p *domain.MailPolicy) error {
	return row.Scan(
		&p.ID, &p.Name, &p.Enabled, &p.Position, &p.ConditionMode, &p.ConditionsJSON,
		&p.ActionsJSON, &p.SecretsCiphertext, &p.StopOnMatch, &p.Revision,
		&p.LastRunAt, &p.CreatedAt, &p.UpdatedAt,
	)
}
