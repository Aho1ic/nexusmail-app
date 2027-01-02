package sqlite

import (
	"context"

	"nexusmail/internal/domain"
)

const policyRetryColumns = `id, message_id, policy_id, action_id, target, attempts, next_at, started_at, created_at`

func (s *Store) AddPolicyRetry(ctx context.Context, r domain.PolicyRetry, limit int) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, `INSERT INTO policy_retries (message_id, policy_id, action_id, target, attempts, next_at, created_at)
		SELECT ?, ?, ?, ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM policy_retries) < ?
		ON CONFLICT (message_id, policy_id, action_id, target) DO NOTHING`,
		r.MessageID, r.PolicyID, r.ActionID, r.Target, r.Attempts, r.NextAt, r.CreatedAt, limit)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) DuePolicyRetries(ctx context.Context, now int64, limit int) ([]domain.PolicyRetry, error) {
	return s.policyRetries(ctx, `WHERE next_at <= ? AND started_at = 0 ORDER BY next_at, id LIMIT ?`, now, limit)
}

func (s *Store) InterruptedPolicyRetries(ctx context.Context) ([]domain.PolicyRetry, error) {
	return s.policyRetries(ctx, `WHERE started_at != 0 ORDER BY id`)
}

func (s *Store) policyRetries(ctx context.Context, where string, args ...any) ([]domain.PolicyRetry, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT `+policyRetryColumns+` FROM policy_retries `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var retries []domain.PolicyRetry
	for rows.Next() {
		var r domain.PolicyRetry
		if err := rows.Scan(&r.ID, &r.MessageID, &r.PolicyID, &r.ActionID, &r.Target, &r.Attempts, &r.NextAt, &r.StartedAt, &r.CreatedAt); err != nil {
			return nil, err
		}
		retries = append(retries, r)
	}
	return retries, rows.Err()
}

func (s *Store) StartPolicyRetry(ctx context.Context, id, at int64) error {
	return s.writePolicyRetry(ctx, `UPDATE policy_retries SET started_at = ? WHERE id = ?`, at, id)
}

func (s *Store) EndPolicyRetry(ctx context.Context, id int64, attempts int, nextAt int64) error {
	return s.writePolicyRetry(ctx, `UPDATE policy_retries SET started_at = 0, attempts = ?, next_at = ? WHERE id = ?`, attempts, nextAt, id)
}

func (s *Store) DeletePolicyRetry(ctx context.Context, id int64) error {
	return s.writePolicyRetry(ctx, `DELETE FROM policy_retries WHERE id = ?`, id)
}

func (s *Store) writePolicyRetry(ctx context.Context, statement string, args ...any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx, statement, args...)
	return err
}
