package tempmail

import (
	"context"
	"log/slog"
	"time"

	"nexusmail/internal/ports"
)

// TenantReclaimer expires, purges and reclaims the unified gateway store's
// temporary content. It is the T28 half of the lifecycle §9.2/§9.7 describe:
// deadlines are enforced on the read path, and this worker makes the disk match by
// transitioning status, deleting rows and releasing reserved capacity.
//
// Every decision uses the caller's authoritative timestamp. Nothing here decides
// whether content may be read — that is EvaluateRead's job, and it does not consult
// this worker's progress at all.
type TenantReclaimer struct {
	tenants ports.GatewayTenantStore
	pub     ports.Publisher
	// ownerEvents, when set, receives each expiry announcement scoped to the mailbox's owner and
	// replaces pub. A multi-tenant deployment must set it: pub is a whole-instance broadcast.
	ownerEvents OwnerEventSink
	// purgeGrace is how long content is retained past its read window before the
	// physical delete. It exists so an operator can investigate a report about a
	// mailbox that was already unreadable, not to extend readability.
	purgeGrace time.Duration
}

// ReclaimerConfig carries the reclaimer's bounds.
type ReclaimerConfig struct {
	PurgeGrace time.Duration
	// OwnerEvents publishes expiry announcements to the owning tenant only. The standalone gateway
	// sets it; the single-user server, which has one owner, keeps the instance publisher.
	OwnerEvents OwnerEventSink
}

// NewTenantReclaimer builds the reclaimer. The tenant store is required: without it
// there is nothing to expire or purge.
func NewTenantReclaimer(tenants ports.GatewayTenantStore, pub ports.Publisher, cfg ReclaimerConfig) *TenantReclaimer {
	if cfg.PurgeGrace <= 0 {
		// The read window has already closed by the time this applies, so the grace is
		// purely operational. An hour keeps the sweep responsive without holding disk
		// for a whole day.
		cfg.PurgeGrace = time.Hour
	}
	return &TenantReclaimer{
		tenants:     tenants,
		pub:         pub,
		ownerEvents: cfg.OwnerEvents,
		purgeGrace:  cfg.PurgeGrace,
	}
}

// Tick runs one bounded pass. Each stage is capped and repeated until it drains or
// the batch limit is reached, so one large backlog cannot hold a write lock for an
// unbounded time.
func (r *TenantReclaimer) Tick(ctx context.Context, nowMs int64) {
	if r.tenants == nil {
		return
	}
	r.expire(ctx, nowMs)
	r.purge(ctx, nowMs)
}

// expire moves past-deadline mailboxes to the expired status. This is bookkeeping,
// not enforcement: a mailbox the sweep has not reached yet is already unreadable,
// because the read path compares the deadline rather than the status.
func (r *TenantReclaimer) expire(ctx context.Context, nowMs int64) {
	const batch = 200
	for range 10 {
		if ctx.Err() != nil {
			return
		}
		expired, err := r.tenants.ExpireMailboxes(ctx, nowMs, batch)
		if err != nil {
			slog.Warn("reclaimer: expire mailboxes failed", "err", err)
			return
		}
		for _, mailbox := range expired {
			// Release the content reservation now: the read window has closed, so the
			// bytes no longer need to be held against the scope's capacity. The
			// mailbox row itself survives until the purge. The empty scope means "the
			// scope the reservation recorded": recomputing it from the mailbox missed every
			// reservation made under a configured shared scope.
			if err := r.tenants.ReleaseMailboxReservation(ctx, mailbox.OwnerID, "", mailbox.ID, nowMs); err != nil {
				slog.Warn("reclaimer: release mailbox reservation failed",
					"mailbox_id", mailbox.ID, "err", err)
			}
			// An event with no content: the client learns to drop its cache, nothing more.
			event := ports.Event{
				Type:       "TEMP_MAILBOX_UPDATED",
				OccurredAt: nowMs,
				Data: map[string]any{
					"mailbox_id": mailbox.ID,
					"change":     "expired",
				},
			}
			switch {
			case r.ownerEvents != nil:
				if mailbox.OwnerID != "" {
					r.ownerEvents.PublishOwned(mailbox.OwnerID, event)
				}
			case r.pub != nil:
				r.pub.Publish(event)
			}
		}
		if len(expired) < batch {
			return
		}
	}
}

// purge deletes content that has been unreadable for longer than the grace period.
// Deleting a mailbox cascades to its messages, receipts and reservation, so the
// physical content goes with it.
//
// §9.7 asks for an alert when physical cleanup falls behind its target. Exhausting
// the batch ceiling is exactly that condition: the pass ran out of iterations with
// work still queued, so it cannot catch up at this rate. It is alerted rather than
// logged as routine because the cost of not noticing is disk exhaustion, and silence
// would look identical to a healthy sweep.
func (r *TenantReclaimer) purge(ctx context.Context, nowMs int64) {
	const batch = 200
	const maxBatches = 10
	graceMs := r.purgeGrace.Milliseconds()
	for i := range maxBatches {
		if ctx.Err() != nil {
			return
		}
		ids, err := r.tenants.PurgeExpiredMailboxes(ctx, nowMs, graceMs, batch)
		if err != nil {
			slog.Warn("reclaimer: purge expired mailboxes failed", "err", err)
			return
		}
		if len(ids) < batch {
			return
		}
		if i == maxBatches-1 {
			slog.Warn("reclaimer: purge backlog exceeded the per-pass limit; cleanup is behind",
				"batch", batch, "batches", maxBatches)
		}
	}
}

// reclaimBlobs is deliberately not implemented here. Loose durable blobs are
// reclaimed by the storage layer's own ReclaimOrphans pass, which removes the row
// before the file and already excludes blobs referenced by gw_messages. A second
// implementation in the service would be a second place for that exclusion to be
// forgotten, and the two would disagree about ordering.

// Run drives the reclaimer on an interval until the context is cancelled.
func (r *TenantReclaimer) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The authoritative time is the database's in the hosted deployment, but
			// the store compares against what it is given; the process clock is the
			// only source here and a skewed one can only make the sweep late, never
			// extend a deadline the read path already enforces.
			r.Tick(ctx, time.Now().UnixMilli())
		}
	}
}
