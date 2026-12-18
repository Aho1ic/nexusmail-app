//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"

	"nexusmail/internal/domain"
)

// AddressTombstonePrefix is domain.AddressTombstonePrefix, kept for callers here.
const AddressTombstonePrefix = domain.AddressTombstonePrefix

// AddressDigest is the digest recorded in a tombstone (domain.AddressTombstoneDigest).
// It is a domain-separated SHA-256, not a keyed one: the reversal resistance comes
// from the address's own entropy, which §9.3 requires to be at least 128 random bits
// on the official free tier. A short, guessable custom local part would be reversible
// by enumeration — the tombstone record is only as private as the address was
// unguessable, which is why the official path does not accept short custom names.
func AddressDigest(address string) string { return domain.AddressTombstoneDigest(address) }

// ExpireMailboxes closes mailboxes whose read window has passed and returns the
// rows it transitioned. The comparison uses the caller's authoritative timestamp,
// never the database's own clock or the cleaning process's, so a delayed sweep
// cannot extend a deadline — the deadline is the data, and the sweep only reflects
// it in the status column.
//
// The update is conditional on the mailbox still being in a live state, so a second
// sweep (or a concurrent one) transitions nothing and the caller cannot see the same
// expiration twice.
func (s *Store) ExpireMailboxes(ctx context.Context, nowMs int64, limit int) ([]domain.TenantMailbox, error) {
	if limit <= 0 {
		limit = 200
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT `+gwMailboxColumns+` FROM gw_mailboxes
		 WHERE status IN ('receiving', 'closed') AND read_until_ms <= ?
		 ORDER BY read_until_ms, id LIMIT ?`,
		nowMs, limit,
	)
	if err != nil {
		return nil, err
	}
	var expired []domain.TenantMailbox
	for rows.Next() {
		var m domain.TenantMailbox
		if err := scanTenantMailbox(rows.Scan, &m); err != nil {
			_ = rows.Close()
			return nil, err
		}
		expired = append(expired, m)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(expired) == 0 {
		return nil, tx.Commit()
	}

	ids := make([]any, 0, len(expired))
	for _, m := range expired {
		ids = append(ids, m.ID)
	}
	placeholders := placeholders(len(ids))
	args := append([]any{"expired"}, ids...)
	if _, err := tx.ExecContext(ctx,
		`UPDATE gw_mailboxes SET status = ?, revision = revision + 1
		 WHERE status IN ('receiving', 'closed') AND id IN (`+placeholders+`)`,
		args...,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for i := range expired {
		expired[i].Status = "expired"
	}
	return expired, nil
}

// PurgeExpiredMailboxes deletes mailboxes that have been past their read window for
// longer than graceMs. It returns the ids so a caller can release their capacity
// reservations; the cascade removes the messages, receipts and reservation rows.
//
// Content is deleted here, but nothing depends on this running on time: the read
// path refuses expired content by deadline, not by status. A stalled sweep means
// disk is reclaimed late, never that content stays readable (§9.7).
func (s *Store) PurgeExpiredMailboxes(ctx context.Context, nowMs, graceMs int64, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 200
	}
	cutoff := nowMs - graceMs
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM gw_mailboxes WHERE read_until_ms <= ? ORDER BY read_until_ms, id LIMIT ?`,
		cutoff, limit,
	)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	// Usage counters past the quota-record retention go in the same sweep, before the early return below,, so the period the privacy policy
	// states is enforced here rather than only written down.
	cutoffDay := domain.QuotaRetentionCutoffDay(nowMs)
	for _, table := range []string{"gw_quota_ledger", "gw_free_quota", "gw_source_quota"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE day < ?`, cutoffDay); err != nil {
			return nil, err
		}
	}
	// Expired tombstones and the idempotency records of mailboxes already gone are
	// pruned on every sweep, before the early return below: a sweep with no mailbox
	// to delete used to skip them, so after the last purge they waited for the next
	// mailbox to expire, however long that took (2026-12-18 R17).
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM gw_address_tombstones WHERE expires_at_ms <= ?`, nowMs,
	); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		if err := pruneDetachedIdempotency(ctx, tx, nowMs); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}

	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	// Retire the addresses in the same transaction as the delete. The tombstone
	// stores a keyed digest, never the address, and its retention is the caller's
	// window: an address digest is a permanent record of an issued address, which is
	// a privacy cost that must not outlive the period in which a late message could
	// still arrive.
	for _, id := range ids {
		var ownerID, address string
		var domainID int64
		if err := tx.QueryRowContext(ctx,
			`SELECT owner_id, domain_id, address FROM gw_mailboxes WHERE id = ?`, id,
		).Scan(&ownerID, &domainID, &address); err != nil {
			// The row is already gone (a concurrent purge): nothing to retire.
			continue
		}
		// A reservation the expire stage did not release (it failed, or never ran for this row)
		// would cascade away with the mailbox and leave its scope charged forever.
		if err := releaseReservationTx(ctx, tx, ownerID, "", id, nowMs); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gw_address_tombstones
			 (address_digest, owner_id, domain_id, retired_at_ms, expires_at_ms)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (address_digest) DO NOTHING`,
			AddressDigest(address), ownerID, domainID, nowMs, nowMs+TombstoneRetentionMs,
		); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM gw_mailboxes WHERE id IN (`+placeholders(len(args))+`)`, args...,
	); err != nil {
		return nil, err
	}
	// The deleted mailboxes' own idempotency records are detached by the delete,
	// so they are pruned after it.
	if err := pruneDetachedIdempotency(ctx, tx, nowMs); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// pruneDetachedIdempotency drops idempotency records whose mailbox is gone once
// they are past the §9.3 window (2026-12-01 R51).
func pruneDetachedIdempotency(ctx context.Context, tx *sql.Tx, nowMs int64) error {
	_, err := tx.ExecContext(ctx,
		`DELETE FROM gw_idempotency WHERE mailbox_id IS NULL AND created_at_ms <= ?`,
		nowMs-domain.IdempotencyRetentionMs,
	)
	return err
}

// TombstoneRetentionMs is how long a retired address stays on record (§9.7 suggests
// 90 days). It only needs to cover the window in which a message could still arrive
// for the old mailbox: the ingress already refuses expired mailboxes by deadline, so
// this guards against re-issuing the address, not against delivery.
const TombstoneRetentionMs int64 = 90 * 24 * 60 * 60 * 1000

// AddressRetired reports whether the digest was retired before.
func (s *Store) AddressRetired(ctx context.Context, addressDigest string) (bool, error) {
	var count int
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT count(*) FROM gw_address_tombstones WHERE address_digest = ?`, addressDigest,
	).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// placeholders builds "?, ?, ?" for an IN clause of n values.
func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	buf := make([]byte, 0, n*3)
	for i := range n {
		if i > 0 {
			buf = append(buf, ',', ' ')
		}
		buf = append(buf, '?')
	}
	return string(buf)
}
