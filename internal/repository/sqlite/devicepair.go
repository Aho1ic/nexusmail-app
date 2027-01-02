//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func (s *Store) GetNodeIdentity(ctx context.Context) (domain.NodeIdentity, error) {
	var ni domain.NodeIdentity
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT public_key, private_key_ciphertext, created_at FROM node_identity WHERE id = 1`,
	).Scan(&ni.PublicKey, &ni.PrivateKeyCiphertext, &ni.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NodeIdentity{}, ports.NotFoundf("node identity not initialized")
	}
	if err != nil {
		return domain.NodeIdentity{}, err
	}
	return ni, nil
}

func (s *Store) CreateNodeIdentity(ctx context.Context, identity domain.NodeIdentity) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// INSERT OR IGNORE: a concurrent bootstrap that already wrote row 1 wins, and
	// this call becomes a no-op rather than a second identity or an error.
	_, err := s.sqlDB.ExecContext(ctx,
		`INSERT OR IGNORE INTO node_identity (id, public_key, private_key_ciphertext, created_at)
		 VALUES (1, ?, ?, ?)`,
		identity.PublicKey, identity.PrivateKeyCiphertext, identity.CreatedAt,
	)
	return err
}

func (s *Store) CreateDeviceInvite(ctx context.Context, invite domain.DeviceInvite) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx,
		`INSERT INTO device_pair_invites (id, secret_hash, scopes, created_at, expires_at, consumed_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, 0, 0)`,
		invite.ID, invite.SecretHash, invite.Scopes, invite.CreatedAt, invite.ExpiresAt,
	)
	return err
}

func (s *Store) ConsumeDeviceInvite(ctx context.Context, secretHash []byte, now int64) (domain.DeviceInvite, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// The UPDATE is the whole guard: it matches only a spendable invite, so the
	// row count distinguishes a successful spend from every unspendable state
	// (absent, expired, already consumed, revoked) without a prior SELECT that two
	// redemptions could both pass.
	res, err := s.sqlDB.ExecContext(ctx,
		`UPDATE device_pair_invites SET consumed_at = ?
		 WHERE secret_hash = ? AND consumed_at = 0 AND revoked_at = 0 AND expires_at > ?`,
		now, secretHash, now,
	)
	if err != nil {
		return domain.DeviceInvite{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.DeviceInvite{}, err
	}
	if affected == 0 {
		return domain.DeviceInvite{}, ports.NotFoundf("pairing invite is invalid or expired")
	}
	var inv domain.DeviceInvite
	err = s.sqlDB.QueryRowContext(ctx,
		`SELECT id, secret_hash, scopes, created_at, expires_at, consumed_at, revoked_at
		 FROM device_pair_invites WHERE secret_hash = ?`,
		secretHash,
	).Scan(&inv.ID, &inv.SecretHash, &inv.Scopes, &inv.CreatedAt, &inv.ExpiresAt, &inv.ConsumedAt, &inv.RevokedAt)
	if err != nil {
		return domain.DeviceInvite{}, err
	}
	return inv, nil
}

func (s *Store) RevokeDeviceInvite(ctx context.Context, id string, now int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx,
		`UPDATE device_pair_invites SET revoked_at = ?
		 WHERE id = ? AND consumed_at = 0 AND revoked_at = 0 AND expires_at > ?`,
		now, id, now,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ports.NotFoundf("no open pairing invite with this id")
	}
	return nil
}

func (s *Store) CreatePairedDevice(ctx context.Context, device domain.PairedDevice) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx,
		`INSERT INTO paired_devices
		 (id, device_name, public_key, scopes, created_at, last_seen_at, revoked_at,
		  refresh_token_hash, refresh_expires_at, refresh_rotated_at)
		 VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		device.ID, device.DeviceName, device.PublicKey, device.Scopes,
		device.CreatedAt, device.LastSeenAt,
		device.RefreshTokenHash, device.RefreshExpiresAt, device.RefreshRotatedAt,
	)
	return err
}

func (s *Store) ListPairedDevices(ctx context.Context) ([]domain.PairedDevice, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT id, device_name, public_key, scopes, created_at, last_seen_at, revoked_at,
		        refresh_token_hash, refresh_expires_at, refresh_rotated_at
		 FROM paired_devices WHERE revoked_at = 0 ORDER BY created_at, id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var devices []domain.PairedDevice
	for rows.Next() {
		var d domain.PairedDevice
		if err := rows.Scan(&d.ID, &d.DeviceName, &d.PublicKey, &d.Scopes, &d.CreatedAt,
			&d.LastSeenAt, &d.RevokedAt, &d.RefreshTokenHash, &d.RefreshExpiresAt, &d.RefreshRotatedAt); err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

func (s *Store) RevokeDevice(ctx context.Context, id string, now int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE paired_devices SET revoked_at = ?, refresh_token_hash = NULL WHERE id = ?`,
		now, id,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ports.NotFoundf("device not found")
	}
	// Delete the device's access tokens so an already-issued bearer stops
	// validating immediately rather than at its own expiry.
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_access_tokens WHERE device_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) InsertDeviceAccessToken(ctx context.Context, token domain.DeviceAccessToken) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx,
		`INSERT INTO device_access_tokens (token_hash, device_id, scopes, issued_at, expires_at)
		 VALUES (?, ?, ?, ?, ?)`,
		token.TokenHash, token.DeviceID, token.Scopes, token.IssuedAt, token.ExpiresAt,
	)
	return err
}

func (s *Store) LookupDeviceAccessToken(ctx context.Context, tokenHash []byte, now int64) (domain.DeviceAccessToken, error) {
	var t domain.DeviceAccessToken
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT t.token_hash, t.device_id, t.scopes, t.issued_at, t.expires_at
		 FROM device_access_tokens t
		 JOIN paired_devices d ON d.id = t.device_id
		 WHERE t.token_hash = ? AND t.expires_at > ? AND d.revoked_at = 0`,
		tokenHash, now,
	).Scan(&t.TokenHash, &t.DeviceID, &t.Scopes, &t.IssuedAt, &t.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DeviceAccessToken{}, ports.NotFoundf("access token is invalid or expired")
	}
	if err != nil {
		return domain.DeviceAccessToken{}, err
	}
	return t, nil
}

func (s *Store) DeviceByRefreshHash(ctx context.Context, refreshHash []byte, now int64) (domain.PairedDevice, error) {
	var d domain.PairedDevice
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT id, device_name, public_key, scopes, created_at, last_seen_at, revoked_at,
		        refresh_token_hash, refresh_expires_at, refresh_rotated_at
		 FROM paired_devices
		 WHERE refresh_token_hash = ? AND revoked_at = 0 AND refresh_expires_at > ?`,
		refreshHash, now,
	).Scan(&d.ID, &d.DeviceName, &d.PublicKey, &d.Scopes, &d.CreatedAt, &d.LastSeenAt,
		&d.RevokedAt, &d.RefreshTokenHash, &d.RefreshExpiresAt, &d.RefreshRotatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PairedDevice{}, ports.NotFoundf("refresh token is invalid or expired")
	}
	if err != nil {
		return domain.PairedDevice{}, err
	}
	return d, nil
}

func (s *Store) RotateDeviceRefresh(ctx context.Context, deviceID string, oldHash, newHash []byte, now, newExpiry int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.sqlDB.ExecContext(ctx,
		`UPDATE paired_devices SET refresh_token_hash = ?, refresh_expires_at = ?, refresh_rotated_at = ?
		 WHERE id = ? AND refresh_token_hash = ? AND revoked_at = 0`,
		newHash, newExpiry, now, deviceID, oldHash,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		// The presented hash no longer matches: the token was already rotated
		// (replay) or the device was revoked.
		return ports.Conflictf("refresh token has already been rotated")
	}
	return nil
}

func (s *Store) TouchDevice(ctx context.Context, id string, now int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx,
		`UPDATE paired_devices SET last_seen_at = ? WHERE id = ? AND revoked_at = 0`, now, id)
	return err
}
