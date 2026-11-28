package tempmail

import (
	"context"
	"log/slog"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// OutboxDispatcherWorker delivers the durable events an accepted inbound wrote in its
// own transaction (§9.4, §13.5).
//
// It exists because the in-process broadcast and the committed fact are not the same
// event. The accept transaction writes an outbox row before it commits, so "a broadcast
// only follows a committed accept" is kept by the database. The reverse — "a committed
// accept always produces a broadcast" — is only kept by a worker that can read the row
// after a crash, and without this one a gateway that died between commit and publish left
// its clients waiting for a message that was already stored.
//
// The worker cannot leak content because there is none on its path: the row it reads is an
// owner, a kind, a resource id and a time, and the event it publishes carries the same
// identifiers the in-process path does.
type OutboxDispatcherWorker struct {
	outbox ports.OutboxDispatcher
	events OwnerEventSink
	cfg    OutboxConfig
}

// OwnerEventSink is the owner-scoped publish the worker delivers to. It is deliberately
// *not* ports.Publisher: that interface broadcasts, and a broadcast on this path would
// hand one tenant's event to every socket — the same mistake the owner-scoped hub was
// built to prevent. Naming a one-method interface here means the worker cannot be wired to
// a broadcaster at all.
type OwnerEventSink interface {
	PublishOwned(owner string, event ports.Event)
}

// OutboxConfig carries the worker's bounds.
type OutboxConfig struct {
	// Interval is how often the queue is swept. A short interval is cheap because the
	// claim is an indexed range scan that usually matches nothing.
	Interval time.Duration
	// Batch is the number of events claimed per pass. Bounded so one tenant's backlog
	// cannot hold a write transaction for an unbounded time.
	Batch int
	// LeaseMs hides a claimed event from other workers. It is also the recovery window:
	// a worker that dies mid-dispatch leaves its rows claimable after this, which is the
	// only failure mode a delivery attempt has on this path.
	LeaseMs int64
	// MaxAttempts is the retry ceiling (§13.5: bounded retries with a recoverable
	// state). A row that reaches it stops being claimable and stays in the table, so the
	// queue depth remains the signal that something was never delivered.
	MaxAttempts int
	// OnError is called when a pass fails at the store level, so a persistent failure can
	// be alerted rather than appearing as "no events".
	OnError func(err error)
	// now is injectable so a test can drive the schedule without waiting.
	now func() time.Time
}

// NewOutboxDispatcherWorker builds the worker. The outbox and sink are required: a worker
// with nowhere to read or nowhere to publish would idle while the queue it is supposed to
// drain filled up.
func NewOutboxDispatcherWorker(outbox ports.OutboxDispatcher, events OwnerEventSink, cfg OutboxConfig) *OutboxDispatcherWorker {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.Batch <= 0 {
		cfg.Batch = 100
	}
	if cfg.LeaseMs <= 0 {
		cfg.LeaseMs = 30_000
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 10
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &OutboxDispatcherWorker{outbox: outbox, events: events, cfg: cfg}
}

// Tick runs one bounded pass and returns how many events were delivered.
//
// The loop repeats until the claim comes back short, so a burst drains promptly, and it
// stops as soon as the context is cancelled so a shutdown does not have to wait out a
// backlog.
func (w *OutboxDispatcherWorker) Tick(ctx context.Context) int {
	if w.outbox == nil || w.events == nil {
		return 0
	}
	delivered := 0
	for {
		if ctx.Err() != nil {
			return delivered
		}
		nowMs := w.cfg.now().UnixMilli()
		events, err := w.outbox.ClaimOutboxEvents(ctx, nowMs, w.cfg.LeaseMs, w.cfg.Batch, w.cfg.MaxAttempts)
		if err != nil {
			w.report(err)
			return delivered
		}
		if len(events) == 0 {
			return delivered
		}
		for _, event := range events {
			if w.dispatch(ctx, event, nowMs) {
				delivered++
			}
		}
		if len(events) < w.cfg.Batch {
			return delivered
		}
	}
}

// Run drives Tick on the configured interval until the context is cancelled.
func (w *OutboxDispatcherWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.Tick(ctx)
		}
	}
}

// dispatch delivers one event and records the outcome. It reports whether the event
// reached its owner on this attempt.
//
// A publish through the owner-scoped hub cannot fail: a slow subscriber is dropped by the
// hub rather than blocking the publisher, which is the right trade here because the event
// is already durable and a client re-reads over REST when it reconnects. So the mark is the
// whole of the outcome, and a store failure is the only thing that makes an attempt fail.
func (w *OutboxDispatcherWorker) dispatch(ctx context.Context, event domain.OutboxDispatch, nowMs int64) bool {
	// The payload comes from the same constructor the live broadcast uses, so a replayed
	// event carries the same identifiers rather than a reduced version. The outbox row's
	// resource_revision is the message id, which is what makes that possible.
	w.events.PublishOwned(event.OwnerID,
		ports.InboundEvent(event.ResourceID, int64(event.ResourceRevision), event.OccurredAtMs))

	if err := w.outbox.MarkOutboxDispatched(ctx, event.ID, nowMs); err != nil {
		// The event was published but the queue cannot record it, so the next pass after
		// the lease expires will deliver it again. That is the correct direction: an
		// at-least-once duplicate is recoverable by the client, a lost event is not.
		w.report(err)
		return false
	}
	return true
}

// report surfaces a store-level failure without ever including event content: what it
// records describes the database, not the message.
func (w *OutboxDispatcherWorker) report(err error) {
	if err == nil {
		return
	}
	if w.cfg.OnError != nil {
		w.cfg.OnError(err)
		return
	}
	slog.Warn("outbox dispatcher: pass failed", "err", err)
}
