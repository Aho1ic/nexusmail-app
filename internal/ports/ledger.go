package ports

import "context"

// LedgerGuard is the conservative-recovery control for the free-quota and grant ledger (§17.4).
//
// The ledger answers "how many units has this owner already been given". Those tables are backed up, because losing
// them would mean re-granting an allowance that was already spent. That same backup is the hazard: a restore returns
// counters that are *older* than reality, so every unit given between the backup and the incident becomes available
// again and the deployment grants more than it pays for.
//
// The control is an epoch. An operator who has restored a lagging backup advances it, which declares the ledger from
// that point untrustworthy. While the stored epoch is greater than the epoch a caller has acknowledged, granting is
// refused. Acknowledging the current epoch clears the refusal, and it is the explicit human act that says "I have
// reviewed this and accept granting again".
//
// Deliberately no automatic decay: a mode that clears on a timer would resume over-granting silently, precisely when
// nobody is looking. Refusing to grant is a bounded, visible cost; over-granting is not.
type LedgerGuard interface {
	// LedgerEpoch returns the current epoch and whether granting is refused. Refused is true when the stored
	// epoch is greater than the acknowledged one — that is, when the guard was advanced and nobody has since
	// confirmed it.
	LedgerEpoch(ctx context.Context) (epoch int64, refused bool, err error)
	// AdvanceLedgerEpoch bumps the epoch by one and returns it, placing the deployment into conservative mode.
	// This is what an operator runs after restoring a lagging backup.
	AdvanceLedgerEpoch(ctx context.Context, nowMs int64) (int64, error)
	// AcknowledgeLedgerEpoch records that a caller has reviewed the ledger at the current epoch, clearing
	// conservative mode. It never touches a counter, so it cannot refund a spent unit.
	AcknowledgeLedgerEpoch(ctx context.Context, epoch int64) error
}
