package gatewaycontract

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"nexusmail/internal/ports"
)

// RunAppliedConfig pins a node's record of the configuration it verified and applied (§17.3, §13.5) against any
// backend.
//
// The official gateway runs PostgreSQL and a self-hosted node runs SQLite, and the allocation gate reads this record
// on both: a store that returned different bytes, accepted a downgrade, or forgot an acknowledgement on one backend
// would make "refuse new mailboxes on a stale or unverifiable configuration" depend on where the node was deployed.
//
// open must return an applier holding nothing, so each case starts from a node that has applied no version; a
// backend on a persistent database scopes it to a fresh node id.
func RunAppliedConfig(t *testing.T, open func(t *testing.T) ports.ConfigApplier) {
	t.Helper()
	ctx := context.Background()

	// Key order and spacing a JSON normaliser would change. The signature covers these exact bytes, so the store
	// must hand them back unchanged or the gate refuses a valid version.
	const body = `{"nodes": [ {"region":"eu",  "id":"n1"} ]}`
	const signature = "v1=signature-over-the-bytes-above"

	save := func(t *testing.T, store ports.ConfigApplier, version, at int64, sig string) error {
		t.Helper()
		return store.SaveAppliedConfig(ctx, ports.AppliedConfig{
			Kind: "routes", Version: version, Body: []byte(body), Signature: sig, AppliedAtMs: at,
		})
	}

	t.Run("a node that applied nothing reports not found", func(t *testing.T) {
		store := open(t)
		if _, err := store.AppliedConfig(ctx, "routes"); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("AppliedConfig on a fresh node = %v, want ErrNotFound", err)
		}
		pending, err := store.UnacknowledgedConfig(ctx)
		if err != nil {
			t.Fatalf("UnacknowledgedConfig: %v", err)
		}
		if len(pending) != 0 {
			t.Fatalf("a fresh node owes %+v", pending)
		}
		if err := store.RecordConfigAck(ctx, "routes", 1, 1000); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("acknowledging on a fresh node = %v, want ErrNotFound", err)
		}
	})

	t.Run("an applied version reads back byte for byte", func(t *testing.T) {
		store := open(t)
		if err := save(t, store, 3, 1000, signature); err != nil {
			t.Fatalf("save: %v", err)
		}
		applied, err := store.AppliedConfig(ctx, "routes")
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		if string(applied.Body) != body {
			t.Fatalf("body = %q, want the exact bytes that were signed", applied.Body)
		}
		if applied.Kind != "routes" || applied.Version != 3 || applied.Signature != signature ||
			applied.AppliedAtMs != 1000 || applied.AckedVersion != 0 || applied.AckedAtMs != 0 {
			t.Fatalf("applied = %+v, want routes v3 applied at 1000 and not yet acknowledged", applied)
		}
		if _, err := store.AppliedConfig(ctx, "budgets"); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("another kind = %v, want ErrNotFound", err)
		}
	})

	t.Run("an older version cannot move the node backwards", func(t *testing.T) {
		store := open(t)
		if err := save(t, store, 7, 1000, signature); err != nil {
			t.Fatalf("apply v7: %v", err)
		}
		err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
			Kind: "routes", Version: 6, Body: []byte(`{"nodes":[]}`), Signature: "v1=older", AppliedAtMs: 2000,
		})
		if !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("applying v6 over v7 = %v, want ErrConflict", err)
		}
		applied, err := store.AppliedConfig(ctx, "routes")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if applied.Version != 7 || string(applied.Body) != body || applied.Signature != signature {
			t.Fatalf("the node moved to %+v, want v7 unchanged", applied)
		}
	})

	t.Run("re-applying the version in force refreshes it", func(t *testing.T) {
		store := open(t)
		for _, at := range []int64{1000, 2000} {
			if err := save(t, store, 7, at, signature); err != nil {
				t.Fatalf("apply v7 at %d: %v", at, err)
			}
		}
		applied, err := store.AppliedConfig(ctx, "routes")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if applied.AppliedAtMs != 2000 {
			t.Fatalf("applied at %d, want the re-application's 2000", applied.AppliedAtMs)
		}
	})

	t.Run("an acknowledgement is recorded only for the version the node runs", func(t *testing.T) {
		store := open(t)
		if err := save(t, store, 4, 1000, signature); err != nil {
			t.Fatalf("apply v4: %v", err)
		}
		pending, err := store.UnacknowledgedConfig(ctx)
		if err != nil {
			t.Fatalf("UnacknowledgedConfig: %v", err)
		}
		if len(pending) != 1 || pending[0].Kind != "routes" || pending[0].Version != 4 ||
			string(pending[0].Body) != body || pending[0].Signature != signature {
			t.Fatalf("owed = %+v, want routes v4 with its body and signature", pending)
		}
		if err := store.RecordConfigAck(ctx, "routes", 5, 3000); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("acknowledging v5 while running v4 = %v, want ErrNotFound", err)
		}
		if err := store.RecordConfigAck(ctx, "routes", 4, 3000); err != nil {
			t.Fatalf("acknowledge v4: %v", err)
		}
		applied, err := store.AppliedConfig(ctx, "routes")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if applied.AckedVersion != 4 || applied.AckedAtMs != 3000 {
			t.Fatalf("acknowledgement = (%d, %d), want (4, 3000)", applied.AckedVersion, applied.AckedAtMs)
		}
		pending, err = store.UnacknowledgedConfig(ctx)
		if err != nil {
			t.Fatalf("UnacknowledgedConfig: %v", err)
		}
		if len(pending) != 0 {
			t.Fatalf("an acknowledged version is still owed: %+v", pending)
		}
	})

	t.Run("a newer version is owed again and listed by kind", func(t *testing.T) {
		store := open(t)
		if err := save(t, store, 4, 1000, signature); err != nil {
			t.Fatalf("apply v4: %v", err)
		}
		if err := store.RecordConfigAck(ctx, "routes", 4, 2000); err != nil {
			t.Fatalf("acknowledge v4: %v", err)
		}
		if err := save(t, store, 5, 3000, "v1=next"); err != nil {
			t.Fatalf("apply v5: %v", err)
		}
		if err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
			Kind: "budgets", Version: 2, Body: []byte(`{}`), Signature: "v1=budgets", AppliedAtMs: 3000,
		}); err != nil {
			t.Fatalf("apply budgets v2: %v", err)
		}
		applied, err := store.AppliedConfig(ctx, "routes")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		// The previous acknowledgement is kept: "running 5, last acknowledged 4" is what an operator reads, and the
		// comparison, not the presence of a number, decides what is owed.
		if applied.Version != 5 || applied.AckedVersion != 4 {
			t.Fatalf("row = v%d acked %d, want v5 acked 4", applied.Version, applied.AckedVersion)
		}
		pending, err := store.UnacknowledgedConfig(ctx)
		if err != nil {
			t.Fatalf("UnacknowledgedConfig: %v", err)
		}
		if len(pending) != 2 || pending[0].Kind != "budgets" || pending[0].Version != 2 ||
			pending[1].Kind != "routes" || pending[1].Version != 5 {
			t.Fatalf("owed = %+v, want budgets v2 then routes v5", pending)
		}
	})

	t.Run("incomplete input is refused", func(t *testing.T) {
		store := open(t)
		for _, applied := range []ports.AppliedConfig{
			{Kind: "routes", Version: 1, Body: []byte(body)},
			{Kind: "routes", Version: 1, Signature: signature},
			{Kind: "", Version: 1, Body: []byte(body), Signature: signature},
			{Kind: "routes", Version: 0, Body: []byte(body), Signature: signature},
		} {
			if err := store.SaveAppliedConfig(ctx, applied); !errors.Is(err, ports.ErrInvalidInput) {
				t.Fatalf("saving %+v = %v, want ErrInvalidInput", applied, err)
			}
		}
		if err := store.RecordConfigAck(ctx, "", 1, 1000); !errors.Is(err, ports.ErrInvalidInput) {
			t.Fatalf("acknowledging without a kind = %v, want ErrInvalidInput", err)
		}
		if err := store.RecordConfigAck(ctx, "routes", 0, 1000); !errors.Is(err, ports.ErrInvalidInput) {
			t.Fatalf("acknowledging version 0 = %v, want ErrInvalidInput", err)
		}
	})

	t.Run("concurrent applications end on the newest version", func(t *testing.T) {
		store := open(t)
		const versions = 20
		var wg sync.WaitGroup
		errs := make(chan error, versions)
		for version := int64(versions); version >= 1; version-- {
			wg.Add(1)
			go func(version int64) {
				defer wg.Done()
				err := store.SaveAppliedConfig(ctx, ports.AppliedConfig{
					Kind: "routes", Version: version, Body: []byte(fmt.Sprintf(`{"v":%d}`, version)),
					Signature: fmt.Sprintf("v1=%d", version), AppliedAtMs: 1000 + version,
				})
				if err != nil && !errors.Is(err, ports.ErrConflict) {
					errs <- fmt.Errorf("apply v%d: %w", version, err)
				}
			}(version)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		applied, err := store.AppliedConfig(ctx, "routes")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		// The body and signature belong to the version they are stored with: a row pairing one version's signature
		// with another's body would be trusted and fail verification.
		if applied.Version != versions || string(applied.Body) != fmt.Sprintf(`{"v":%d}`, versions) ||
			applied.Signature != fmt.Sprintf("v1=%d", versions) {
			t.Fatalf("after concurrent applications the node runs %+v, want v%d with its own body and signature",
				applied, versions)
		}
	})
}
