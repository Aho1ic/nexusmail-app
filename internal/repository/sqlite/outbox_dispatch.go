//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

var _ ports.OutboxDispatcher = (*Store)(nil)

// The durable event outbox (§9.4). The accepting transaction writes a row so a
// broadcast can only follow a committed accept; these methods are what turns that
// promise into an actual delivery after a crash, and they are the only code that
// reads the table from outside a tenant transaction.
//
// The scope here deliberately spans owners. The dispatcher picks whichever event is
// oldest and due, regardless of which tenant it belongs to, because a worker that
// could only see one owner's queue would need one worker per tenant. Nothing in the
// row carries content — an owner id, a kind, a resource id and a time — so the
// crossing is a scheduling decision rather than a read of anybody's mail.

// ClaimOutboxEvents leases due events for dispatch.
//
// The lease is written in the same statement that selects the rows, and the update is
// conditional on the row still being undelivered and still due. That is what makes
// two workers safe without a global lock: whichever commits second matches no row and
// claims nothing, rather than both delivering the same event.
//
// Rows at the attempt ceiling are excluded rather than deleted. An event nobody could
// deliver is still a fact the deployment owes a client, and the queue depth it leaves
// behind is the signal an operator needs; removing it would make a delivery outage look
// like a healthy, empty queue.
func (s *Store) ClaimOutboxEvents(ctx context.Context, nowMs, leaseMs int64, limit, maxAttempts int) ([]domain.OutboxDispatch, error) {
	if limit <= 0 {
		limit = 100
	}
	if leaseMs <= 0 {
		leaseMs = 30_000
	}
	if maxAttempts <= 0 {
		maxAttempts = 10
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	// `next_attempt_at_ms IS NULL` is treated as due rather than skipped: a dispatcher
	// rolled back over a row that predates 000015 must still deliver it, and refusing
	// to see it would turn a schema change into silent data loss.
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT id FROM gw_event_outbox
		 WHERE dispatched_at_ms IS NULL
		   AND attempt < ?
		   AND (next_attempt_at_ms IS NULL OR next_attempt_at_ms <= ?)
		 ORDER BY id
		 LIMIT ?`,
		maxAttempts, nowMs, limit,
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

	out := make([]domain.OutboxDispatch, 0, len(ids))
	for _, id := range ids {
		// The lease update and the read-back are one statement pair under the write lock,
		// so the attempt count handed to the caller is the one the lease wrote rather
		// than the one read before it.
		var event domain.OutboxDispatch
		err := s.sqlDB.QueryRowContext(ctx,
			`UPDATE gw_event_outbox
			 SET next_attempt_at_ms = ? + ?, attempt = attempt + 1
			 WHERE id = ? AND dispatched_at_ms IS NULL
			   AND attempt < ?
			   AND (next_attempt_at_ms IS NULL OR next_attempt_at_ms <= ?)
			 RETURNING id, owner_id, kind, resource_id, resource_revision, occurred_at_ms, attempt`,
			nowMs, leaseMs, id, maxAttempts, nowMs,
		).Scan(&event.ID, &event.OwnerID, &event.Kind, &event.ResourceID,
			&event.ResourceRevision, &event.OccurredAtMs, &event.Attempt)
		if errors.Is(err, sql.ErrNoRows) {
			// Another worker leased it, or it was purged with its tenant, between the
			// select and this update. Nothing to deliver.
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

// MarkOutboxDispatched records the delivery. The `dispatched_at_ms IS NULL` guard means
// a retried mark on an already-delivered row changes nothing, so an at-least-once
// attempt cannot rewrite the time a client was actually told.
func (s *Store) MarkOutboxDispatched(ctx context.Context, id int64, nowMs int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.sqlDB.ExecContext(ctx,
		`UPDATE gw_event_outbox SET dispatched_at_ms = ?
		 WHERE id = ? AND dispatched_at_ms IS NULL`,
		nowMs, id,
	)
	return err
}

// UndispatchedOutboxCount reports the undelivered depth, so a backlog an operator can see
// rather than something inferred from clients reporting missing events.
func (s *Store) UndispatchedOutboxCount(ctx context.Context) (int, error) {
	var count int
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT count(*) FROM gw_event_outbox WHERE dispatched_at_ms IS NULL`,
	).Scan(&count)
	return count, err
}
