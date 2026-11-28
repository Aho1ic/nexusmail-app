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

func (s *Store) CreatePublicShare(ctx context.Context, ps *domain.PublicShare) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	if ps.CreatedAt == 0 {
		ps.CreatedAt = now
	}
	ps.UpdatedAt = now

	err := s.sqlDB.QueryRowContext(ctx, `INSERT INTO public_shares
		(kind, token_hash, token_prefix, temp_message_id, temp_mailbox_id, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		ps.Kind, ps.TokenHash, ps.TokenPrefix, ps.TempMessageID,
		ps.TempMailboxID, ps.ExpiresAt, ps.CreatedAt, ps.UpdatedAt,
	).Scan(&ps.ID)

	return err
}

func (s *Store) ListPublicShares(ctx context.Context) ([]domain.PublicShare, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT
		id, kind, token_hash, token_prefix, temp_message_id, temp_mailbox_id,
		expires_at, created_at, updated_at
		FROM public_shares ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var shares []domain.PublicShare
	for rows.Next() {
		var ps domain.PublicShare
		if err := scanPublicShare(rows, &ps); err != nil {
			return nil, err
		}
		shares = append(shares, ps)
	}
	return shares, rows.Err()
}

func (s *Store) GetPublicShareByTokenHash(ctx context.Context, tokenHash []byte, now int64) (domain.PublicShare, error) {
	row := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, kind, token_hash, token_prefix, temp_message_id, temp_mailbox_id,
		expires_at, created_at, updated_at
		FROM public_shares
		WHERE token_hash = ? AND (expires_at IS NULL OR expires_at > ?)`, tokenHash, now)

	var ps domain.PublicShare
	err := scanPublicShareRow(row, &ps)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PublicShare{}, ports.NotFoundf("not_found")
	}
	return ps, err
}

func (s *Store) UpdatePublicShareExpiry(ctx context.Context, id int64, expiresAt *int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	res, err := s.sqlDB.ExecContext(ctx, "UPDATE public_shares SET expires_at = ?, updated_at = ? WHERE id = ?", expiresAt, now, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("share_not_found")
	}
	return nil
}

func (s *Store) RotatePublicShareToken(ctx context.Context, id int64, tokenHash []byte, prefix string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	res, err := s.sqlDB.ExecContext(ctx, `UPDATE public_shares
		SET token_hash = ?, token_prefix = ?, updated_at = ?
		WHERE id = ?`, tokenHash, prefix, now, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("share_not_found")
	}
	return nil
}

func (s *Store) DeletePublicShare(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "DELETE FROM public_shares WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("share_not_found")
	}
	return nil
}

func (s *Store) DeleteExpiredPublicShares(ctx context.Context, now int64) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "DELETE FROM public_shares WHERE expires_at IS NOT NULL AND expires_at <= ?", now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanPublicShare(rows *sql.Rows, ps *domain.PublicShare) error {
	return rows.Scan(
		&ps.ID, &ps.Kind, &ps.TokenHash, &ps.TokenPrefix,
		&ps.TempMessageID, &ps.TempMailboxID, &ps.ExpiresAt,
		&ps.CreatedAt, &ps.UpdatedAt,
	)
}

func scanPublicShareRow(row *sql.Row, ps *domain.PublicShare) error {
	return row.Scan(
		&ps.ID, &ps.Kind, &ps.TokenHash, &ps.TokenPrefix,
		&ps.TempMessageID, &ps.TempMailboxID, &ps.ExpiresAt,
		&ps.CreatedAt, &ps.UpdatedAt,
	)
}
