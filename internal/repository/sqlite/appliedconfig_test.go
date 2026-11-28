//go:build sqlite_fts5

package sqlite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"nexusmail/internal/ports"
)

// The node's own record of the configuration it verified and applied (§17.3, §13.5).
//
// §17.3's publication sequence ends at "各节点 ACK" and §13.5 draws the consequence — "陈旧配置/签名无效应保守拒绝
// 新分配" — so these tests are about the two facts a node must be able to state without a network call: which
// version it is running, and whether it owes an acknowledgement. The interesting cases are the ones a rollout
// actually produces: a version arriving out of order, a re-application after a restart, and an acknowledgement
// that failed to reach the control plane.

// The document is signed by the control plane, and this store's contract is that it keeps the bytes it was
// given. A body stored any other way would no longer match its signature, so the test asserts the exact bytes
// rather than a decoded equivalent.
const (
	routesBody      = `{"nodes":[{"id":"n1","region":"eu","base_origin":"https://a.example.com"}]}`
	routesSignature = "v1=signature-over-the-bytes-above"
)

func TestAnAppliedConfigIsStoredByteForByte(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if _, err := store.AppliedConfig(ctx, "routes"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("a fresh node reported err = %v, want ErrNotFound: nothing has been applied yet", err)
	}

	if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
		Kind: "routes", Version: 3, Body: []byte(routesBody), Signature: routesSignature, AppliedAtMs: 1000,
	}); err != nil {
		t.Fatalf("save an applied configuration: %v", err)
	}

	applied, err := store.AppliedConfig(ctx, "routes")
	if err != nil {
		t.Fatalf("read it back: %v", err)
	}
	// The bytes, not a decoded document: the signature covers these bytes, so a store that round-tripped the
	// body through a JSON parser would return something that no longer verifies — and it would do so silently.
	if string(applied.Body) != routesBody {
		t.Fatalf("the stored body is %q, want the exact bytes that were signed", applied.Body)
	}
	if applied.Signature != routesSignature {
		t.Fatalf("the stored signature is %q, want %q", applied.Signature, routesSignature)
	}
	if applied.Version != 3 {
		t.Fatalf("the stored version is %d, want 3", applied.Version)
	}
	// Nothing has been acknowledged yet, and that has to be distinguishable from a zero version.
	if applied.AckedVersion != 0 {
		t.Fatalf("a freshly applied version reports an acknowledgement at %d", applied.AckedVersion)
	}

	pending, err := store.UnacknowledgedConfig(ctx)
	if err != nil {
		t.Fatalf("list the outstanding acknowledgements: %v", err)
	}
	if len(pending) != 1 || pending[0].Kind != "routes" || pending[0].Version != 3 {
		t.Fatalf("the outstanding acknowledgements are %+v, want the version just applied", pending)
	}
}

func TestAnOlderVersionCannotMoveTheNodeBackwards(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
		Kind: "routes", Version: 7, Body: []byte(routesBody), Signature: routesSignature, AppliedAtMs: 1000,
	}); err != nil {
		t.Fatalf("apply version 7: %v", err)
	}

	// A poll that raced a newer publication, or a control plane replaying an old document, offers version 6.
	// Writing it would silently downgrade the node to a document that had been superseded.
	err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
		Kind: "routes", Version: 6, Body: []byte(`{"nodes":[]}`), Signature: "v1=older", AppliedAtMs: 2000,
	})
	if !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("applying an older version returned %v, want ErrConflict", err)
	}

	applied, err := store.AppliedConfig(ctx, "routes")
	if err != nil {
		t.Fatalf("read the applied version: %v", err)
	}
	if applied.Version != 7 || string(applied.Body) != routesBody {
		t.Fatalf("the node moved to version %d with body %q, want version 7 and the body it had",
			applied.Version, applied.Body)
	}
}

func TestReapplyingTheVersionInForceIsAllowed(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	for _, at := range []int64{1000, 2000} {
		if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
			Kind: "routes", Version: 7, Body: []byte(routesBody), Signature: routesSignature, AppliedAtMs: at,
		}); err != nil {
			t.Fatalf("re-applying version 7 at %d: %v", at, err)
		}
	}
	applied, err := store.AppliedConfig(ctx, "routes")
	if err != nil {
		t.Fatalf("read the applied version: %v", err)
	}
	// The application time advances, so an operator reading the row sees when the node last confirmed it.
	if applied.AppliedAtMs != 2000 {
		t.Fatalf("the application time is %d, want the re-application's 2000", applied.AppliedAtMs)
	}
}

func TestAnAcknowledgementForAVersionTheNodeDoesNotRunIsRefused(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
		Kind: "routes", Version: 4, Body: []byte(routesBody), Signature: routesSignature, AppliedAtMs: 1000,
	}); err != nil {
		t.Fatalf("apply version 4: %v", err)
	}

	// An acknowledgement states what the node is running. One for another version would let a fleet report
	// itself up to date while this node ran something else.
	if err := store.RecordConfigAck(ctx, "routes", 5, 3000); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("acknowledging a version that was never applied returned %v, want ErrNotFound", err)
	}
	if err := store.RecordConfigAck(ctx, "routes", 4, 3000); err != nil {
		t.Fatalf("acknowledging the version in force: %v", err)
	}

	applied, err := store.AppliedConfig(ctx, "routes")
	if err != nil {
		t.Fatalf("read the applied version: %v", err)
	}
	if applied.AckedVersion != 4 || applied.AckedAtMs != 3000 {
		t.Fatalf("the acknowledgement is (%d, %d), want (4, 3000)", applied.AckedVersion, applied.AckedAtMs)
	}

	// Once acknowledged, the obligation is gone — which is what stops a worker re-delivering it forever.
	pending, err := store.UnacknowledgedConfig(ctx)
	if err != nil {
		t.Fatalf("list the outstanding acknowledgements: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("an acknowledged version is still outstanding: %+v", pending)
	}
}

func TestAnAcknowledgedVersionIsOwedAgainAfterANewerOne(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
		Kind: "routes", Version: 4, Body: []byte(routesBody), Signature: routesSignature, AppliedAtMs: 1000,
	}); err != nil {
		t.Fatalf("apply version 4: %v", err)
	}
	if err := store.RecordConfigAck(ctx, "routes", 4, 2000); err != nil {
		t.Fatalf("acknowledge version 4: %v", err)
	}

	if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
		Kind: "routes", Version: 5, Body: []byte(routesBody), Signature: "v1=next", AppliedAtMs: 3000,
	}); err != nil {
		t.Fatalf("apply version 5: %v", err)
	}

	// Applying a new version makes the acknowledgement outstanding again. The row keeps the *previous*
	// acknowledgement rather than zeroing it — "running 5, last acked 4" is what an operator needs to read, and
	// it is the comparison that decides whether an acknowledgement is owed, not the presence of a number.
	//
	// So the property to pin is the comparison: a rollout that treated a non-zero acked_version as "this node
	// is done" would skip a node that has applied a version nobody has been told about yet.
	applied, err := store.AppliedConfig(ctx, "routes")
	if err != nil {
		t.Fatalf("read the applied version: %v", err)
	}
	if applied.Version != 5 || applied.AckedVersion != 4 {
		t.Fatalf("the row is version %d / acked %d, want version 5 with the last acknowledgement still 4",
			applied.Version, applied.AckedVersion)
	}
	if applied.AckedVersion >= applied.Version {
		t.Fatalf("version %d reports itself acknowledged at %d, so nothing is owed",
			applied.Version, applied.AckedVersion)
	}
	pending, err := store.UnacknowledgedConfig(ctx)
	if err != nil {
		t.Fatalf("list the outstanding acknowledgements: %v", err)
	}
	if len(pending) != 1 || pending[0].Version != 5 {
		t.Fatalf("the outstanding acknowledgements are %+v, want version 5", pending)
	}
}

func TestAnAppliedConfigWithoutASignatureIsRefused(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	// A row with a body and no signature would be a document this node claims to have verified while holding no
	// evidence of it, which is exactly what §13.5 refuses to run on.
	for _, applied := range []ports.AppliedConfig{
		{Kind: "routes", Version: 1, Body: []byte(routesBody)},
		{Kind: "routes", Version: 1, Signature: routesSignature},
		{Kind: "", Version: 1, Body: []byte(routesBody), Signature: routesSignature},
		{Kind: "routes", Version: 0, Body: []byte(routesBody), Signature: routesSignature},
	} {
		if err := store.SaveAppliedConfig(ctx, applied); !errors.Is(err, ports.ErrInvalidInput) {
			t.Fatalf("saving %+v returned %v, want ErrInvalidInput", applied, err)
		}
	}
}

// TestAppliedConfigWritesHoldWriteMu puts the applied-config writes under the same
// load as every other write. Every write path in this store holds writeMu; these
// two did not, so SaveAppliedConfig's read-then-write transaction raced the rest:
// under WAL, a deferred transaction whose snapshot another writer has moved past
// cannot upgrade to a write and fails with SQLITE_BUSY at once, busy timeout or not.
func TestAppliedConfigWritesHoldWriteMu(t *testing.T) {
	store, account, mailbox := concurrentFixture(t)
	ctx := context.Background()
	const workers, rounds = 6, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*rounds*3)
	for worker := 0; worker < workers; worker++ {
		wg.Add(2)
		go func(index int) {
			defer wg.Done()
			kind := fmt.Sprintf("kind-%d", index)
			for version := int64(1); version <= rounds; version++ {
				if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{Kind: kind, Version: version, Body: []byte(`{}`), Signature: "v1=sig"}); err != nil {
					errs <- fmt.Errorf("save: %w", err)
				}
				if err := store.RecordConfigAck(ctx, kind, version, 0); err != nil {
					errs <- fmt.Errorf("ack: %w", err)
				}
			}
		}(worker)
		go func(index int) {
			defer wg.Done()
			for round := 0; round < rounds; round++ {
				if err := ingestBatch(store, account.ID, mailbox.ID, uint32(index*1000+round*10+1), 3); err != nil {
					errs <- fmt.Errorf("ingest: %w", err)
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a write failed under concurrency: %v", err)
	}
}
