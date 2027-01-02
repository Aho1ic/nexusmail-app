package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func (s *Store) SignInCode(ctx context.Context) (domain.SignInCode, error) {
	var code domain.SignInCode
	err := s.sqlDB.QueryRowContext(ctx, `SELECT secret_ciphertext, last_counter, created_at, (SELECT COUNT(*) FROM sign_in_recovery_codes) FROM sign_in_code`).
		Scan(&code.SecretCiphertext, &code.LastCounter, &code.CreatedAt, &code.RecoveryCodes)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.SignInCode{}, ports.NotFoundf("sign-in codes are off")
	}
	return code, err
}

func (s *Store) SetSignInCode(ctx context.Context, code domain.SignInCode, recovery [][]byte, keepSession []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sign_in_code (id, secret_ciphertext, last_counter, created_at) VALUES (1, ?, ?, ?)`,
		code.SecretCiphertext, code.LastCounter, code.CreatedAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sign_in_recovery_codes`); err != nil {
		return err
	}
	for _, hash := range recovery {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sign_in_recovery_codes (code_hash) VALUES (?)`, hash); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM web_sessions WHERE token_hash != ?`, keepSession); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SpendSignInCounter(ctx context.Context, counter int64) (bool, error) {
	return s.changesOne(ctx, `UPDATE sign_in_code SET last_counter = ? WHERE last_counter < ?`, counter, counter)
}

func (s *Store) SpendRecoveryCode(ctx context.Context, hash []byte) (bool, error) {
	return s.changesOne(ctx, `DELETE FROM sign_in_recovery_codes WHERE code_hash = ?`, hash)
}

func (s *Store) DeleteSignInCode(ctx context.Context) (bool, error) {
	if _, err := s.changesOne(ctx, `DELETE FROM sign_in_recovery_codes`); err != nil {
		return false, err
	}
	return s.changesOne(ctx, `DELETE FROM sign_in_code`)
}

// changesOne runs one statement and reports whether it changed anything.
func (s *Store) changesOne(ctx context.Context, statement string, args ...any) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
