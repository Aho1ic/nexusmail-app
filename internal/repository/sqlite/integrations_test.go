//go:build sqlite_fts5

package sqlite

import (
	"context"
	"errors"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func TestPushTargetsRoundTripAndPause(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	target := domain.PushTarget{
		ID: "t1", Name: "Bark", Format: "bark", URLCiphertext: []byte("sealed"), URLHint: "api.day.app/••••abc",
		AccountIDs: []int64{2, 5}, IncludeSubject: true, Enabled: true, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := store.CreatePushTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetPushTarget(ctx, "t1")
	if err != nil || got.Revision != 1 || len(got.AccountIDs) != 2 || got.AccountIDs[1] != 5 || !got.IncludeSubject || got.TokenCiphertext != nil {
		t.Fatalf("got = %#v err=%v", got, err)
	}
	for i := range 4 {
		paused, err := store.RecordPushDelivery(ctx, "t1", 1, "http_500", int64(10+i), 5)
		if err != nil || paused {
			t.Fatalf("failure %d: paused=%v err=%v", i+1, paused, err)
		}
	}
	// An outcome from before an edit is not counted against the edited target.
	if paused, err := store.RecordPushDelivery(ctx, "t1", 7, "http_500", 20, 5); err != nil || paused {
		t.Fatalf("stale revision: paused=%v err=%v", paused, err)
	}
	paused, err := store.RecordPushDelivery(ctx, "t1", 1, "timeout", 21, 5)
	if err != nil || !paused {
		t.Fatalf("fifth failure: paused=%v err=%v", paused, err)
	}
	got, _ = store.GetPushTarget(ctx, "t1")
	if got.Enabled || got.Failures != 5 || got.LastError != "timeout" {
		t.Fatalf("after pause = %#v", got)
	}
	// Turning it on again clears the count and bumps the revision.
	got.Enabled = true
	got.UpdatedAt = 30
	updated, err := store.UpdatePushTarget(ctx, got)
	if err != nil || !updated.Enabled || updated.Failures != 0 || updated.LastError != "" || updated.Revision != 2 {
		t.Fatalf("updated = %#v err=%v", updated, err)
	}
	if _, err := store.RecordPushDelivery(ctx, "t1", 2, "", 40, 5); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetPushTarget(ctx, "t1"); got.LastDeliveredAt != 40 {
		t.Fatalf("delivered at = %d", got.LastDeliveredAt)
	}
	if err := store.DeletePushTarget(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePushTarget(ctx, "t1"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestAPITokensRoundTrip(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	token := domain.APIToken{ID: "k1", Name: "script", TokenHash: []byte("hash-1"), Scopes: "mail.read", CreatedAt: 1, ExpiresAt: 100}
	if err := store.CreateAPIToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAPIToken(ctx, domain.APIToken{ID: "k2", Name: "dup", TokenHash: []byte("hash-1"), Scopes: "mail.read", CreatedAt: 2, ExpiresAt: 100}); err == nil {
		t.Fatal("a second token with the same hash was stored")
	}
	if err := store.TouchAPIToken(ctx, "k1", 50); err != nil {
		t.Fatal(err)
	}
	// Last use only moves forward.
	_ = store.TouchAPIToken(ctx, "k1", 40)
	got, err := store.GetAPITokenByHash(ctx, []byte("hash-1"))
	if err != nil || got.ID != "k1" || got.LastUsedAt != 50 {
		t.Fatalf("got = %#v err=%v", got, err)
	}
	if err := store.DeleteAPIToken(ctx, "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetAPITokenByHash(ctx, []byte("hash-1")); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}
