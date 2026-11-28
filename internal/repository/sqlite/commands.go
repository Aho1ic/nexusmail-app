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
// The balance is pooled rather than per-grant. `gw_grant_balance` is what the create path's manual_grant
// branch decrements, so the units an administrator gifted become spendable by construction; the per-grant
// `remaining` the control plane tracks is its own ledger's view, and duplicating it here would create a
// second authority on the same fact. The receipt records the grant id and unit count, which is what makes
// the lineage auditable in the direction that matters: from a balance increase back to the grant that
// funded it.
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

	// The owner's tenant row must exist before the balance row, because gw_grant_balance.owner_id is a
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

	// The balance is *increased*, not set: a pool of units is the sum of every grant applied to it, and
	// an administrator issuing a second gift must not erase the first one's unspent remainder. The upsert
	// covers the first grant to an owner, which has no balance row yet.
	var remaining int
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO gw_grant_balance (owner_id, remaining, updated_at_ms) VALUES (?, ?, ?)
		 ON CONFLICT (owner_id) DO UPDATE SET remaining = gw_grant_balance.remaining + excluded.remaining,
		                                     updated_at_ms = excluded.updated_at_ms
		 RETURNING remaining`,
		command.OwnerID, command.Units, nowMs,
	).Scan(&remaining); err != nil {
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
	var remaining int
	err = tx.QueryRowContext(ctx,
		`SELECT remaining FROM gw_grant_balance WHERE owner_id = ?`, ownerID,
	).Scan(&remaining)
	if errors.Is(err, sql.ErrNoRows) {
		// The receipt exists but the balance row does not, which means the pair was written outside this
		// method. Reporting zero rather than inventing a number keeps the receipt from claiming credit.
		return appliedAt, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	return appliedAt, remaining, nil
}
