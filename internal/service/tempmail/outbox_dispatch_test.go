package tempmail

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// The dispatcher worker is the half of the outbox promise the store cannot make on its own:
// a committed event has to actually reach its owner even when the process that committed it
// died before publishing. These tests drive the worker against a fake dispatcher so the
// lease, the retry ceiling and the cancellation path are observable without a database.

// fakeDispatcher is a minimal outbox whose rows live in memory. It mirrors the store's
// contract rather than mocking it loosely: a claim leases, a mark removes, and the attempt
// ceiling hides a row permanently.
type fakeDispatcher struct {
	mu     sync.Mutex
	rows   map[int64]*fakeRow
	nextID int64
	// claimErr, when set, makes every claim fail, which is how the error path is driven.
	claimErr error
	// markErr, when set, makes every mark fail, which simulates a store that cannot record
	// delivery after the publish already happened.
	markErr error
}

type fakeRow struct {
	event    domain.OutboxDispatch
	due      int64
	attempts int
}

func newFakeDispatcher() *fakeDispatcher {
	return &fakeDispatcher{rows: make(map[int64]*fakeRow)}
}

// add records an event due now and returns its id.
func (f *fakeDispatcher) add(owner string, mailboxID int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.rows[f.nextID] = &fakeRow{
		event: domain.OutboxDispatch{
			ID: f.nextID, OwnerID: owner, Kind: ports.EventNameMailReceived,
			ResourceID: mailboxID, OccurredAtMs: 1,
		},
	}
	return f.nextID
}

func (f *fakeDispatcher) ClaimOutboxEvents(_ context.Context, nowMs, leaseMs int64, limit, maxAttempts int) ([]domain.OutboxDispatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	if limit <= 0 {
		limit = 100
	}
	if maxAttempts <= 0 {
		maxAttempts = 10
	}
	var out []domain.OutboxDispatch
	for id := int64(1); id <= f.nextID && len(out) < limit; id++ {
		row, ok := f.rows[id]
		if !ok || row.attempts >= maxAttempts || row.due > nowMs {
			continue
		}
		row.attempts++
		row.due = nowMs + leaseMs
		event := row.event
		event.Attempt = row.attempts
		out = append(out, event)
	}
	return out, nil
}

func (f *fakeDispatcher) MarkOutboxDispatched(_ context.Context, id int64, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markErr != nil {
		return f.markErr
	}
	delete(f.rows, id)
	return nil
}

func (f *fakeDispatcher) UndispatchedOutboxCount(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows), nil
}

// recordingSink captures what the worker delivered, in order.
type recordingSink struct {
	mu     sync.Mutex
	owners []string
	events []ports.Event
}

func (s *recordingSink) PublishOwned(owner string, event ports.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owners = append(s.owners, owner)
	s.events = append(s.events, event)
}

func (s *recordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// TestOutboxWorkerDeliversPendingEvents: the queue drains, and each event reaches its own
// owner. The owner is the assertion that matters — an event delivered to the wrong owner is
// the cross-tenant leak the owner-scoped hub exists to prevent.
func TestOutboxWorkerDeliversPendingEvents(t *testing.T) {
	dispatcher := newFakeDispatcher()
	dispatcher.add("owner-a", 11)
	dispatcher.add("owner-b", 22)
	sink := &recordingSink{}

	worker := NewOutboxDispatcherWorker(dispatcher, sink, OutboxConfig{})
	delivered := worker.Tick(context.Background())
	if delivered != 2 {
		t.Fatalf("delivered %d events, want 2", delivered)
	}
	if got := sink.count(); got != 2 {
		t.Fatalf("sink saw %d events, want 2", got)
	}
	// The fake removes a row on mark, so an empty queue proves both were marked.
	if remaining, _ := dispatcher.UndispatchedOutboxCount(context.Background()); remaining != 0 {
		t.Errorf("%d events remain undelivered after a tick", remaining)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.owners[0] != "owner-a" || sink.owners[1] != "owner-b" {
		t.Errorf("owners = %v, want [owner-a owner-b]", sink.owners)
	}
	for i, event := range sink.events {
		if event.Type != ports.EventNameMailReceived {
			t.Errorf("event %d type = %q, want %q", i, event.Type, ports.EventNameMailReceived)
		}
		// The payload stays content-free and carries both identifiers: a recovered event
		// must be indistinguishable from a live one, and a field list that grew beyond
		// these two would be a new place for an OTP or a subject to leak.
		data, ok := event.Data.(map[string]any)
		if !ok {
			t.Fatalf("event %d data has type %T", i, event.Data)
		}
		if len(data) != 2 || data["mailbox_id"] == nil || data["message_id"] == nil {
			t.Errorf("event %d payload = %v, want exactly mailbox_id and message_id", i, data)
		}
	}
}

// TestOutboxWorkerRetriesUntilTheCeiling is the crash window: a claim that is not marked
// delivered has to become claimable again, or an event committed by a process that died
// before publishing would be lost forever — which is the entire reason the outbox exists.
func TestOutboxWorkerRetriesUntilTheCeiling(t *testing.T) {
	dispatcher := newFakeDispatcher()
	id := dispatcher.add("owner-a", 11)
	// A store that cannot record delivery: the publish succeeds, the mark does not.
	dispatcher.markErr = errors.New("store unavailable")
	sink := &recordingSink{}

	worker := NewOutboxDispatcherWorker(dispatcher, sink, OutboxConfig{
		LeaseMs:     1, // expire the lease immediately so the next attempt is due
		MaxAttempts: 2,
	})
	// The first tick delivers and fails to mark, so the row stays pending.
	if delivered := worker.Tick(context.Background()); delivered != 0 {
		t.Fatalf("delivered %d on a failed mark, want 0", delivered)
	}
	if got := sink.count(); got != 1 {
		t.Fatalf("the event was published %d times, want 1 (the publish precedes the mark)", got)
	}

	// Once the lease lapses the same event is retried, up to the ceiling and no further.
	time.Sleep(3 * time.Millisecond)
	worker.Tick(context.Background())
	time.Sleep(3 * time.Millisecond)
	worker.Tick(context.Background())
	if got := sink.count(); got != 2 {
		t.Fatalf("the event was published %d times, want exactly 2 before the attempt ceiling", got)
	}

	// It is still recorded: an undelivered fact must not vanish.
	remaining, _ := dispatcher.UndispatchedOutboxCount(context.Background())
	if remaining != 1 {
		t.Errorf("undelivered count = %d, want the ceiling-limited event to remain", remaining)
	}
	if _, ok := dispatcher.rows[id]; !ok {
		t.Error("the event was dropped from the queue when it exceeded its attempts")
	}
}

// TestOutboxWorkerReportsStoreFailure: a claim that cannot run must be surfaced. Silently
// returning zero would look identical to a healthy empty queue, which is how a delivery
// outage hides.
func TestOutboxWorkerReportsStoreFailure(t *testing.T) {
	dispatcher := newFakeDispatcher()
	dispatcher.claimErr = errors.New("connection refused")
	var reported []error
	worker := NewOutboxDispatcherWorker(dispatcher, &recordingSink{}, OutboxConfig{
		OnError: func(err error) { reported = append(reported, err) },
	})
	if delivered := worker.Tick(context.Background()); delivered != 0 {
		t.Fatalf("delivered %d events on a failing claim", delivered)
	}
	if len(reported) != 1 {
		t.Fatalf("reported %d errors, want 1", len(reported))
	}
}

// TestOutboxWorkerStopsOnCancellation: shutdown must not have to wait out a backlog, and a
// pass must stop asking the store for more work once the context is cancelled.
func TestOutboxWorkerStopsOnCancellation(t *testing.T) {
	dispatcher := newFakeDispatcher()
	for i := range 5 {
		dispatcher.add("owner-a", int64(i+1))
	}
	sink := &recordingSink{}
	worker := NewOutboxDispatcherWorker(dispatcher, sink, OutboxConfig{Batch: 1})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if delivered := worker.Tick(ctx); delivered != 0 {
		t.Fatalf("delivered %d events with an already-cancelled context", delivered)
	}
	if got := sink.count(); got != 0 {
		t.Errorf("published %d events after cancellation", got)
	}
}

// TestOutboxWorkerDrainsABurstAcrossBatches: the pass repeats until the claim comes back
// short, so a backlog larger than one batch drains in a single tick rather than at the
// ticker's pace.
func TestOutboxWorkerDrainsABurstAcrossBatches(t *testing.T) {
	dispatcher := newFakeDispatcher()
	for i := range 7 {
		dispatcher.add("owner-a", int64(i+1))
	}
	sink := &recordingSink{}
	worker := NewOutboxDispatcherWorker(dispatcher, sink, OutboxConfig{Batch: 2})
	if delivered := worker.Tick(context.Background()); delivered != 7 {
		t.Fatalf("delivered %d events, want all 7 across batches", delivered)
	}
	if remaining, _ := dispatcher.UndispatchedOutboxCount(context.Background()); remaining != 0 {
		t.Errorf("%d events left undelivered", remaining)
	}
}

// TestOutboxWorkerWithoutDependenciesDoesNothing pins the fail-closed wiring: a worker built
// without a queue or a sink must not panic on a tick, because composition decides whether it
// is started at all.
func TestOutboxWorkerWithoutDependenciesDoesNothing(t *testing.T) {
	if delivered := NewOutboxDispatcherWorker(nil, nil, OutboxConfig{}).Tick(context.Background()); delivered != 0 {
		t.Errorf("a worker with no outbox delivered %d events", delivered)
	}
	if delivered := NewOutboxDispatcherWorker(newFakeDispatcher(), nil, OutboxConfig{}).Tick(context.Background()); delivered != 0 {
		t.Errorf("a worker with no sink delivered %d events", delivered)
	}
}
