//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

var _ ports.GatewayTenantStore = (*Store)(nil)

const gwMailboxColumns = `id, owner_id, domain_id, address, status, accepted_message_count, max_messages,
	created_at_ms, accept_until_ms, read_until_ms, offline_read_lease_until_ms, policy_version,
	entitlement_source, revision, reserved_bytes, allow_extension,
	max_message_bytes, max_attachment_bytes`

func scanTenantMailbox(scan func(dest ...any) error, m *domain.TenantMailbox) error {
	return scan(
		&m.ID, &m.OwnerID, &m.DomainID, &m.Address, &m.Status, &m.AcceptedMessageCount, &m.MaxMessages,
		&m.CreatedAtMs, &m.AcceptUntilMs, &m.ReadUntilMs, &m.OfflineReadLeaseUntilMs, &m.PolicyVersion,
		&m.EntitlementSource, &m.Revision, &m.ReservedBytes, &m.AllowExtension,
		&m.MaxMessageBytes, &m.MaxAttachmentBytes,
	)
}

func (s *Store) EnsureTenant(ctx context.Context, ownerID, deployment string, nowMs int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx,
		`INSERT OR IGNORE INTO gw_tenants (owner_id, deployment, created_at_ms) VALUES (?, ?, ?)`,
		ownerID, deployment, nowMs,
	)
	return err
}

func (s *Store) CreateTenantMailbox(ctx context.Context, m domain.TenantMailbox) (domain.TenantMailbox, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err := s.sqlDB.QueryRowContext(ctx,
		`INSERT INTO gw_mailboxes
		 (owner_id, domain_id, address, status, accepted_message_count, max_messages,
		  created_at_ms, accept_until_ms, read_until_ms, offline_read_lease_until_ms,
		  policy_version, entitlement_source, revision, reserved_bytes, allow_extension,
		  max_message_bytes, max_attachment_bytes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 RETURNING id`,
		m.OwnerID, m.DomainID, m.Address, m.Status, m.AcceptedMessageCount, m.MaxMessages,
		m.CreatedAtMs, m.AcceptUntilMs, m.ReadUntilMs, m.OfflineReadLeaseUntilMs,
		m.PolicyVersion, m.EntitlementSource, m.Revision, m.ReservedBytes, m.AllowExtension,
		m.MaxMessageBytes, m.MaxAttachmentBytes,
	).Scan(&m.ID)
	if err != nil {
		return domain.TenantMailbox{}, err
	}
	return m, nil
}

func (s *Store) GetTenantMailbox(ctx context.Context, ownerID string, id int64) (domain.TenantMailbox, error) {
	var m domain.TenantMailbox
	err := scanTenantMailbox(
		s.sqlDB.QueryRowContext(ctx,
			`SELECT `+gwMailboxColumns+` FROM gw_mailboxes WHERE id = ? AND owner_id = ?`, id, ownerID,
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

func (s *Store) ListTenantMailboxes(ctx context.Context, ownerID string) ([]domain.TenantMailbox, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT `+gwMailboxColumns+` FROM gw_mailboxes WHERE owner_id = ? ORDER BY created_at_ms DESC, id DESC`,
		ownerID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.TenantMailbox
	for rows.Next() {
		var m domain.TenantMailbox
		if err := scanTenantMailbox(rows.Scan, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
