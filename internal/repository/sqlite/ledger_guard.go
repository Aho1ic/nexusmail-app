//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"nexusmail/internal/ports"
)

// The conservative-recovery guard for the free-quota and grant ledger (§17.4). The design reasoning lives on
// ports.LedgerGuard; what matters here is that the check and the grant happen in one transaction, so a create cannot
// pass the check and then grant after an operator has advanced the epoch in between.

// LedgerEpoch reports the current epoch and whether granting is refused.
//
// Refused when the stored epoch is greater than the acknowledged one: that is exactly "an operator advanced the guard
// after a restore, and nobody has confirmed granting may resume". Reading the project's own rows means nobody has to
// be trusted to call it first.
func (s *Store) LedgerEpoch(ctx context.Context) (int64, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return ledgerEpochTx(ctx, s.sqlDB)
}

// AdvanceLedgerEpoch bumps the epoch, entering conservative mode.
func (s *Store) AdvanceLedgerEpoch(ctx context.Context, nowMs int64) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var epoch int64
	err := s.sqlDB.QueryRowContext(ctx,
		`UPDATE gw_ledger_guard SET epoch = epoch + 1, updated_at_ms = ? WHERE id = 1 RETURNING epoch`,
		nowMs,
	).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("the ledger guard row is missing")
	}
	return epoch, err
}

// AcknowledgeLedgerEpoch records that granting may resume at the named epoch.
//
// The epoch named must be the current one. Accepting a lower value would let an operator clear the guard while leaving
// a later advance unacknowledged — which is the same as turning it off — so a mismatch is refused rather than clamped.
func (s *Store) AcknowledgeLedgerEpoch(ctx context.Context, epoch int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var updated int64
	err := s.sqlDB.QueryRowContext(ctx,
		`UPDATE gw_ledger_guard SET acknowledged_epoch = epoch, updated_at_ms = updated_at_ms
		 WHERE id = 1 AND epoch = ? AND acknowledged_epoch < epoch RETURNING epoch`,
		epoch,
	).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		// Either the row is missing, the epoch is not the current one, or it was already acknowledged. All three
		// are "nothing changed", and the caller learns that from the error rather than from a silent success.
		return ports.Conflictf("ledger_epoch_stale: epoch %d is not currently unacknowledged", epoch)
	}
	return err
}

// ledgerEpochTx reads the guard through a transaction, so a caller can make the refusal decision and the grant in one
// atomic step.
func ledgerEpochTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int64, bool, error) {
	var epoch, acknowledged int64
	err := q.QueryRowContext(ctx,
		`SELECT epoch, acknowledged_epoch FROM gw_ledger_guard WHERE id = 1`,
	).Scan(&epoch, &acknowledged)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("the ledger guard row is missing")
	}
	if err != nil {
		return 0, false, err
	}
	return epoch, epoch > acknowledged, nil
}

// requireGrantPermitted refuses a grant while the ledger is in conservative mode.
//
// It returns ErrUnavailable rather than ErrExhausted on purpose: "the deployment is not granting right now" and "you
// have no allowance left" are different facts, and a caller that collapsed them would tell a user their quota was
// spent when the truth is that the deployment is recovering.
func requireGrantPermitted(ctx context.Context, tx *sql.Tx) error {
	epoch, refused, err := ledgerEpochTx(ctx, tx)
	if err != nil {
		return err
	}
	if refused {
		return ports.Unavailablef(
			"ledger_conservative: the ledger was restored behind and granting is paused at epoch %d", epoch)
	}
	return nil
}
