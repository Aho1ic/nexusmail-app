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

// Applying a control-plane command (§11.7, §13.5).
//
// The gateway owns the mailbox-credit balance, and the control plane owns the grant that funds it. A
// grant becomes usable only when the gateway applies it, which is what this method does: it records the
// command id and increases the owner's balance in one transaction, so the two cannot disagree.
//
// The command id is the guard, not the worker's bookkeeping. A gateway that applies a grant and then dies
// before acknowledging will be sent the same command again — Atlas's queue is at-least-once, and pretending
// otherwise would mean either losing a grant or applying one twice. The insert into gw_command_receipts
// conflicts on the second delivery, and the conflict is translated into "already applied" rather than an
// error, because the command *is* satisfied: reporting a failure would make the control plane retry a
// delivery that worked.
//
// Each grant is its own row in `gw_grants`, with its window and revocation (2026-12-01 R38). It used to be
// pooled into one balance, which knew only a count, so a grant that expired or that Control revoked could
// still be spent. The receipt records the grant id and unit count, which makes the lineage auditable from a
// grant row back to the command that delivered it.
func (s *Store) ApplyGrantCommand(ctx context.Context, command domain.GrantCommand) (domain.GrantCommandResult, error) {
	if command.CommandID == "" {
		return domain.GrantCommandResult{}, ports.Invalidf("a grant command requires a command id")
	}
	if command.OwnerID == "" {
		return domain.GrantCommandResult{}, ports.Invalidf("a grant command requires an owner")
	}
	if command.Units <= 0 {
		// A zero or negative unit count would be a command that does nothing or takes credit away, and
		// neither is something an administrator asked for. Refusing keeps the receipt honest: there is no
		// recorded application of a command that moved nothing.
		return domain.GrantCommandResult{}, ports.Invalidf("a grant command requires a positive unit count")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return domain.GrantCommandResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// The receipt row is claimed first, so a redelivery is detected before the balance is touched.
	// `ON CONFLICT DO NOTHING` plus RowsAffected is what makes this atomic: two concurrent appliers of the
	// same command cannot both see an inserted row.
	nowMs := time.Now().UnixMilli()
	insert, err := tx.ExecContext(ctx,
		`INSERT INTO gw_command_receipts
		 (command_id, kind, owner_id, grant_id, units, policy_version, applied_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (command_id) DO NOTHING`,
		command.CommandID, domain.CommandKindGrantMailboxCredit, command.OwnerID,
		command.GrantID, command.Units, command.PolicyVersion, nowMs,
	)
	if err != nil {
		return domain.GrantCommandResult{}, err
	}
	if affected, err := insert.RowsAffected(); err != nil {
		return domain.GrantCommandResult{}, err
	} else if affected == 0 {
		// Already applied. The original application time and the observed balance are read back so the
		// replay's receipt says exactly what the first one said.
		appliedAt, remaining, err := readGrantReceipt(ctx, tx, command.CommandID)
		if err != nil {
			return domain.GrantCommandResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return domain.GrantCommandResult{}, err
		}
		return domain.GrantCommandResult{Applied: false, Remaining: remaining, AppliedAtMs: appliedAt}, nil
	}

	// The owner's tenant row must exist before the grant row, because gw_grants.owner_id is a
	// foreign key to gw_tenants. The command names an owner Control knows about but this deployment may
	// never have seen, so the row is provisioned here rather than assumed — the same reasoning the create
	// path records, and without it the first grant to a new account fails as a raw foreign-key violation
	// that surfaces as a generic 500.
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO gw_tenants (owner_id, deployment, created_at_ms) VALUES (?, ?, ?)`,
		command.OwnerID, string(domain.DeploymentOfficial), nowMs,
	); err != nil {
		return domain.GrantCommandResult{}, err
	}

	// The grant is recorded as its own row with its window, so a second gift leaves the first one's unspent
	// units alone. A row already there is a revocation that arrived first, which stays.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO gw_grants (owner_id, grant_id, units, remaining, starts_at_ms, expires_at_ms, policy_version,
		                        created_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (owner_id, grant_id) DO NOTHING`,
		command.OwnerID, grantIDOf(command), command.Units, command.Units, command.StartsAtMs,
		grantExpiryOf(command), command.PolicyVersion, nowMs, nowMs,
	); err != nil {
		return domain.GrantCommandResult{}, err
	}
	remaining, err := spendableUnitsSQLite(ctx, tx, command.OwnerID, nowMs)
	if err != nil {
		return domain.GrantCommandResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.GrantCommandResult{}, err
	}
	return domain.GrantCommandResult{Applied: true, Remaining: remaining, AppliedAtMs: nowMs}, nil
}

// readGrantReceipt reads back a receipt that already existed.
//
// The balance is read inside the same transaction as the receipt, so the two numbers in one response
// describe one instant: reading the balance in a separate transaction could report a value that a
// concurrent creation had already spent, and the receipt would then be describing a state that never held.
func readGrantReceipt(ctx context.Context, tx *sql.Tx, commandID string) (int64, int, error) {
	var (
		appliedAt int64
		ownerID   string
	)
	err := tx.QueryRowContext(ctx,
		`SELECT applied_at_ms, owner_id FROM gw_command_receipts WHERE command_id = ?`, commandID,
	).Scan(&appliedAt, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		// The row was not there a moment ago and is not there now: a concurrent delete of the receipts
		// table is the only way here, and reporting it as missing is more useful than a zero balance.
		return 0, 0, ports.NotFoundf("command_receipt_missing")
	}
	if err != nil {
		return 0, 0, err
	}
	remaining, err := spendableUnitsSQLite(ctx, tx, ownerID, time.Now().UnixMilli())
	if err != nil {
		return 0, 0, err
	}
	return appliedAt, remaining, nil
}

// grantIDOf names the grant a command delivers; a command without a grant id is its own grant.
func grantIDOf(command domain.GrantCommand) string {
	if command.GrantID != "" {
		return command.GrantID
	}
	return command.CommandID
}

// grantExpiryOf is the grant's expiry, or no expiry when the command states none.
func grantExpiryOf(command domain.GrantCommand) int64 {
	if command.ExpiresAtMs <= 0 {
		return domain.GrantNoExpiryMs
	}
	return command.ExpiresAtMs
}

// RevokeGrantCommand stops a grant from paying for new mailboxes (R38). Units it already paid for stay spent.
// A revocation of a grant not delivered yet is recorded as a row with no units, so the delivery, which inserts
// only when no row exists, cannot bring the grant back.
func (s *Store) RevokeGrantCommand(ctx context.Context, ownerID, grantID string, revokedAtMs int64) error {
	if ownerID == "" || grantID == "" {
		return ports.Invalidf("a grant revocation requires an owner and a grant")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	nowMs := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO gw_tenants (owner_id, deployment, created_at_ms) VALUES (?, ?, ?)`,
		ownerID, string(domain.DeploymentOfficial), nowMs,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO gw_grants (owner_id, grant_id, units, remaining, starts_at_ms, expires_at_ms, revoked_at_ms,
		                        created_at_ms, updated_at_ms)
		 VALUES (?, ?, 0, 0, 0, 0, ?, ?, ?)
		 ON CONFLICT (owner_id, grant_id) DO UPDATE
		 SET revoked_at_ms = COALESCE(gw_grants.revoked_at_ms, excluded.revoked_at_ms),
		     updated_at_ms = excluded.updated_at_ms`,
		ownerID, grantID, revokedAtMs, nowMs, nowMs,
	); err != nil {
		return err
	}
	return tx.Commit()
}
