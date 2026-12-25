//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// SetGrantBalance replaces the owner's grants with one grant of `remaining` units and no window. It seeds a
// balance for a test or a migration; Control's grants arrive as commands (ApplyGrantCommand).
func (s *Store) SetGrantBalance(ctx context.Context, ownerID string, remaining int, nowMs int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM gw_grants WHERE owner_id = ?`, ownerID); err != nil {
		return err
	}
	if remaining > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gw_grants (owner_id, grant_id, units, remaining, starts_at_ms, expires_at_ms, created_at_ms, updated_at_ms)
			 VALUES (?, 'balance', ?, ?, 0, ?, ?, ?)`,
			ownerID, remaining, remaining, domain.GrantNoExpiryMs, nowMs, nowMs,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GrantBalance reports the owner's units spendable at nowMs: from grants that started, have not expired and
// were not revoked. It performs no accounting of its own — that is the create path's job.
func (s *Store) GrantBalance(ctx context.Context, ownerID string, nowMs int64) (int, error) {
	return spendableUnitsSQLite(ctx, s.sqlDB, ownerID, nowMs)
}

// queryer is what both *sql.DB and *sql.Tx offer for a read.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// spendableGrantSQLite is the condition over gw_grants for a grant that can pay at the second bound value.
const spendableGrantSQLite = `remaining > 0 AND revoked_at_ms IS NULL AND starts_at_ms <= ?2 AND expires_at_ms > ?2`

// spendableUnitsSQLite sums the owner's units that can pay for a mailbox at nowMs.
func spendableUnitsSQLite(ctx context.Context, q queryer, ownerID string, nowMs int64) (int, error) {
	var units int
	err := q.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(remaining), 0) FROM gw_grants WHERE owner_id = ?1 AND `+spendableGrantSQLite,
		ownerID, nowMs,
	).Scan(&units)
	return units, err
}

// SpendableGrants lists the grants spendGrantUnitSQLite would draw from at nowMs, in the order it draws.
func (s *Store) SpendableGrants(ctx context.Context, ownerID string, nowMs int64) ([]domain.SpendableGrant, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT grant_id, remaining, expires_at_ms FROM gw_grants WHERE owner_id = ?1 AND `+spendableGrantSQLite+`
		 ORDER BY expires_at_ms, grant_id`,
		ownerID, nowMs,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.SpendableGrant
	for rows.Next() {
		var grant domain.SpendableGrant
		if err := rows.Scan(&grant.GrantID, &grant.Remaining, &grant.ExpiresAtMs); err != nil {
			return nil, err
		}
		out = append(out, grant)
	}
	return out, rows.Err()
}

// spendGrantUnitSQLite takes one unit from the owner's usable grant that expires first (R38). The store's write
// lock serialises creations, so the read and the decrement cannot interleave with another.
func spendGrantUnitSQLite(ctx context.Context, tx *sql.Tx, ownerID string, nowMs int64) (bool, error) {
	var grantID string
	err := tx.QueryRowContext(ctx,
		`SELECT grant_id FROM gw_grants WHERE owner_id = ?1 AND `+spendableGrantSQLite+`
		 ORDER BY expires_at_ms, grant_id LIMIT 1`,
		ownerID, nowMs,
	).Scan(&grantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE gw_grants SET remaining = remaining - 1, updated_at_ms = ? WHERE owner_id = ? AND grant_id = ?`,
		nowMs, ownerID, grantID,
	)
	return err == nil, err
}

// LookupIdempotentMailbox resolves a create's idempotency key to the mailbox it produced.
//
// gw_idempotency is written in the same transaction as the mailbox, so a key present here means
// the create committed. The lookup is owner-scoped by the key's own column, which is what stops
// one owner from resolving another owner's key. A key whose mailbox has since expired or been
// deleted is gone (410), not unknown (2026-12-01 R51).
func (s *Store) LookupIdempotentMailbox(ctx context.Context, ownerID, idempotencyKey string) (domain.TenantMailbox, error) {
	var mailboxID sql.NullInt64
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT mailbox_id FROM gw_idempotency WHERE owner_id = ? AND idem_key = ?`,
		ownerID, idempotencyKey,
	).Scan(&mailboxID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMailbox{}, ports.NotFoundf("idempotency_key_unknown")
	}
	if err != nil {
		return domain.TenantMailbox{}, err
	}
	if !mailboxID.Valid {
		return domain.TenantMailbox{}, ports.Gonef(domain.ErrIdempotentMailboxGone)
	}
	return s.GetTenantMailbox(ctx, ownerID, mailboxID.Int64)
}

// CreateMailboxWithEntitlement runs the whole allocation in one transaction. SQLite
// serialises writers through writeMu, so the conditional quota update is the only
// concurrency guard needed; the behavior matches the PostgreSQL backend.
func (s *Store) CreateMailboxWithEntitlement(ctx context.Context, req domain.CreateMailboxRequest) (domain.CreateMailboxResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return domain.CreateMailboxResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if req.IdempotencyKey != "" {
		var (
			mailboxID sql.NullInt64
			domainID  int64
			source    string
		)
		err := tx.QueryRowContext(ctx,
			`SELECT mailbox_id, domain_id, entitlement_source FROM gw_idempotency WHERE owner_id = ? AND idem_key = ?`,
			req.Mailbox.OwnerID, req.IdempotencyKey,
		).Scan(&mailboxID, &domainID, &source)
		switch {
		case err == nil && !req.ReplaysTerms(domainID, source):
			return domain.CreateMailboxResult{}, ports.Conflictf(domain.ErrIdempotencyKeyReused)
		case err == nil && !mailboxID.Valid:
			// The create committed and its mailbox has since gone: no second mailbox (2026-12-01 R51).
			return domain.CreateMailboxResult{}, ports.Gonef(domain.ErrIdempotentMailboxGone)
		case err == nil:
			m, loadErr := loadTenantMailboxTx(ctx, tx, req.Mailbox.OwnerID, mailboxID.Int64)
			if loadErr != nil {
				return domain.CreateMailboxResult{}, loadErr
			}
			if !req.ReplaysAs(m) {
				return domain.CreateMailboxResult{}, ports.Conflictf(domain.ErrIdempotencyKeyReused)
			}
			freeUsed, freeErr := freeUsedSQLite(ctx, tx, req.Mailbox.OwnerID, req.Day)
			if freeErr != nil {
				return domain.CreateMailboxResult{}, freeErr
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return domain.CreateMailboxResult{}, commitErr
			}
			return domain.CreateMailboxResult{Mailbox: m, Created: false, FreeUsed: freeUsed}, nil
		case errors.Is(err, sql.ErrNoRows):
			// Not seen before: fall through to create.
		default:
			return domain.CreateMailboxResult{}, err
		}
	}

	// The tenant row is created first in this transaction, before anything that references it.
	// gw_mailboxes.owner_id, gw_free_quota.owner_id and gw_source_quota.owner_id are all foreign
	// keys to gw_tenants, and nothing on the runtime path used to create that row — only the
	// migration CLI did — so the first create for a brand-new owner failed with a raw FK
	// violation that surfaced as a generic 500. Provisioning inside this transaction is what
	// makes the create atomic: an owner is never left half-provisioned, and two concurrent
	// creates for the same new owner cannot race to insert the row.
	if err := ensureTenantTx(ctx, tx, req); err != nil {
		return domain.CreateMailboxResult{}, err
	}
	used, err := consumeEntitlementSQLite(ctx, tx, req)
	if err != nil {
		return domain.CreateMailboxResult{}, err
	}
	// writeMu serialises creates, so this count cannot race another create for the owner. It runs
	// after the entitlement so an exhausted allowance is the answer when both apply; a refusal
	// rolls the consumption back with the transaction.
	if req.MaxReceiving > 0 {
		var receiving int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM gw_mailboxes
			 WHERE owner_id = ? AND status = 'receiving' AND accept_until_ms > ? AND accepted_message_count < max_messages`,
			req.Mailbox.OwnerID, req.NowMs,
		).Scan(&receiving); err != nil {
			return domain.CreateMailboxResult{}, err
		}
		if receiving >= req.MaxReceiving {
			return domain.CreateMailboxResult{}, ports.Conflictf("%w: the account already has a mailbox receiving mail", ports.ErrActiveMailboxExists)
		}
	}

	m := req.Mailbox
	if err := tx.QueryRowContext(ctx,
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
	).Scan(&m.ID); err != nil {
		return domain.CreateMailboxResult{}, classifyCreateError(err)
	}

	if err := recordLedgerSQLite(ctx, tx, req, m.ID); err != nil {
		return domain.CreateMailboxResult{}, err
	}
	if err := reserveCapacitySQLite(ctx, tx, req, m); err != nil {
		return domain.CreateMailboxResult{}, err
	}

	if req.IdempotencyKey != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gw_idempotency (owner_id, idem_key, mailbox_id, domain_id, entitlement_source, created_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			req.Mailbox.OwnerID, req.IdempotencyKey, m.ID, m.DomainID, m.EntitlementSource, req.NowMs,
		); err != nil {
			return domain.CreateMailboxResult{}, err
		}
	}

	freeUsed := used
	if req.Source != domain.EntitlementFreeDaily {
		if freeUsed, err = freeUsedSQLite(ctx, tx, req.Mailbox.OwnerID, req.Day); err != nil {
			return domain.CreateMailboxResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.CreateMailboxResult{}, err
	}
	return domain.CreateMailboxResult{Mailbox: m, Created: true, QuotaUsed: used, FreeUsed: freeUsed}, nil
}

// freeUsedSQLite reads the owner's free-quota counter for a day; a day with no free create has none, which is 0.
func freeUsedSQLite(ctx context.Context, tx *sql.Tx, ownerID, day string) (int, error) {
	var used int
	err := tx.QueryRowContext(ctx, `SELECT used FROM gw_free_quota WHERE owner_id = ? AND day = ?`, ownerID, day).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

// classifyCreateError makes a store-level failure legible to the transport.
//
// A foreign-key violation on this path means the owner's tenant row was absent and could not be
// provisioned. That is a deployment fault, not a client mistake, so it maps to the unavailable
// class (503) with a named code rather than falling through writeServiceError's default 500: an
// operator reading "internal_error" cannot tell this from any other bug, and the fix — provision
// the tenant — is different from every other 500.
func classifyCreateError(err error) error {
	if err != nil && isForeignKeyConstraintViolation(err) {
		return ports.Unavailablef("tenant_provisioning_failed: the owner's tenant row could not be created")
	}
	return err
}

// ensureTenantTx creates the owner's tenant row inside an existing create transaction.
//
// It is deliberately not the exported EnsureTenant: that one opens its own transaction (and, on
// PostgreSQL, its own RLS scope), which would make the provisioning a second, separate commit.
// A tenant row written by a create must commit with the mailbox it enables, or a rolled-back
// create would leave an owner behind that nothing created. The deployment comes from the
// request, which took it from the principal; an empty value falls back to the least privileged
// one rather than inventing a stronger claim.
func ensureTenantTx(ctx context.Context, tx *sql.Tx, req domain.CreateMailboxRequest) error {
	deployment := req.Deployment
	if deployment == "" {
		deployment = string(domain.DeploymentSelfHosted)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO gw_tenants (owner_id, deployment, created_at_ms) VALUES (?, ?, ?)`,
		req.Mailbox.OwnerID, deployment, req.NowMs,
	)
	return err
}

func loadTenantMailboxTx(ctx context.Context, tx *sql.Tx, ownerID string, id int64) (domain.TenantMailbox, error) {
	var m domain.TenantMailbox
	err := scanTenantMailbox(
		tx.QueryRowContext(ctx, `SELECT `+gwMailboxColumns+` FROM gw_mailboxes WHERE id = ? AND owner_id = ?`, id, ownerID).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMailbox{}, ports.NotFoundf("mailbox not found")
	}
	return m, err
}

func consumeEntitlementSQLite(ctx context.Context, tx *sql.Tx, req domain.CreateMailboxRequest) (int, error) {
	switch req.Source {
	case domain.EntitlementMigrated:
		// A migrated mailbox consumes no entitlement, so it is deliberately not gated on the guard: the guard exists
		// to stop a restored-behind ledger from handing out units that were already spent, and this path hands out
		// none. Refusing it would take a user's existing mailbox away to protect a counter it never touches.
		return 0, nil
	case domain.EntitlementSubscription:
		// Paid allocation comes from the billing lineage, not from the free ledger, so a
		// restored-behind free ledger says nothing about it — which is why this is not
		// gated on the conservative-recovery guard. It is nevertheless *counted* against
		// its own per-day row: DEC-24 grants a daily number of successful creations, and
		// "unlimited" was the pre-T57 behaviour on this backend while PostgreSQL refused
		// the source outright. Both now take the same path.
		if req.SubscriptionLimit <= 0 {
			// A zero allowance means no allowance, exactly as on the free path: charging
			// the first unit anyway would silently grant one nobody approved.
			return 0, ports.Exhaustedf("no subscription allowance configured")
		}
		var used int
		err := tx.QueryRowContext(ctx,
			`INSERT INTO gw_source_quota (owner_id, day, source, used) VALUES (?, ?, ?, 1)
			 ON CONFLICT (owner_id, day, source) DO UPDATE SET used = used + 1 WHERE used < ?
			 RETURNING used`,
			req.Mailbox.OwnerID, req.Day, string(domain.EntitlementSubscription), req.SubscriptionLimit,
		).Scan(&used)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ports.Exhaustedf("daily subscription quota exhausted")
		}
		if err != nil {
			return 0, err
		}
		return used, nil
	case domain.EntitlementFreeDaily, domain.EntitlementManualGrant:
		// Both of these read a counter that a lagging restore would return too low, so both are refused while the
		// guard is unacknowledged. The check is inside this transaction, and this function only ever runs inside the
		// create transaction, so the epoch cannot be advanced between the decision and the grant.
		if err := requireGrantPermitted(ctx, tx); err != nil {
			return 0, err
		}
	}

	switch req.Source {
	case domain.EntitlementFreeDaily:
		if req.FreeLimit <= 0 {
			// A zero allowance means no allowance. Charging the first unit anyway would
			// silently grant one the caller did not offer.
			return 0, ports.Exhaustedf("daily free quota exhausted")
		}
		var used int
		err := tx.QueryRowContext(ctx,
			`INSERT INTO gw_free_quota (owner_id, day, used) VALUES (?, ?, 1)
			 ON CONFLICT (owner_id, day) DO UPDATE SET used = used + 1 WHERE used < ?
			 RETURNING used`,
			req.Mailbox.OwnerID, req.Day, req.FreeLimit,
		).Scan(&used)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ports.Exhaustedf("daily free quota exhausted")
		}
		if err != nil {
			return 0, err
		}
		return used, nil
	case domain.EntitlementManualGrant:
		// Only a grant that started, has not expired and was not revoked pays (R38).
		spent, err := spendGrantUnitSQLite(ctx, tx, req.Mailbox.OwnerID, req.NowMs)
		if err != nil {
			return 0, err
		}
		if !spent {
			return 0, ports.Exhaustedf("no manual grant balance remaining")
		}
		return 0, nil
	default:
		return 0, ports.Invalidf("unknown entitlement source %q", string(req.Source))
	}
}

// recordLedgerSQLite appends the accounting row for a creation. The operation id
// is the mailbox identity, so the unique constraint makes a double-charged
// creation impossible even if the same transaction were retried.
//
// The units are recorded for every counter-backed source, not only the free one: a
// subscription creation charges a real daily allowance (DEC-24), and writing 0 for it
// would make the paid source invisible in the ledger the entitlements endpoint reports
// from — the same shape of silence that made the source look unlimited before T57.
//
// A metered creation is one unit, not the day's counter after it (2026-12-01 R53).
func recordLedgerSQLite(ctx context.Context, tx *sql.Tx, req domain.CreateMailboxRequest, mailboxID int64) error {
	units := 1
	switch req.Source {
	case domain.EntitlementFreeDaily, domain.EntitlementSubscription:
		// both are unit-metered per day
	default:
		units = 0
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO gw_quota_ledger
		 (owner_id, day, source, units, operation_id, policy_version, occurred_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		req.Mailbox.OwnerID, req.Day, string(req.Source), units,
		fmt.Sprintf("mailbox:%d", mailboxID), req.Mailbox.PolicyVersion, req.NowMs,
	)
	return err
}

// reserveCapacitySQLite claims a capacity slot and the mailbox's content budget in
// the same transaction that created the mailbox. The conditional upsert makes the
// check and the claim one statement, so concurrent creates cannot both pass a
// "one slot left" test (§9.1).
func reserveCapacitySQLite(ctx context.Context, tx *sql.Tx, req domain.CreateMailboxRequest, m domain.TenantMailbox) error {
	if req.Capacity == nil {
		return nil
	}
	c := req.Capacity
	var version int64
	err := tx.QueryRowContext(ctx,
		`INSERT INTO gw_capacity_counters (scope, active_count, active_bytes, version, updated_at_ms)
		 VALUES (?, 1, ?, 1, ?)
		 ON CONFLICT (scope) DO UPDATE
		   SET active_count = active_count + 1,
		       active_bytes = active_bytes + excluded.active_bytes,
		       version = version + 1,
		       updated_at_ms = excluded.updated_at_ms
		   WHERE active_count < ? AND active_bytes + excluded.active_bytes <= ?
		 RETURNING version`,
		c.Scope, c.Reserve, c.NowMs, c.CountLimit, c.ByteLimit,
	).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.Unavailablef("capacity_unavailable: scope %s is full", c.Scope)
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO gw_capacity_reservations (mailbox_id, owner_id, scope, bytes, created_at_ms)
		 VALUES (?, ?, ?, ?, ?)`,
		m.ID, m.OwnerID, c.Scope, c.Reserve, c.NowMs,
	)
	return err
}
