//go:build sqlite_fts5

package devicepair

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"testing"

	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/repository/sqlite"
)

func TestAWithdrawnInviteOpensNothing(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service := New(store, box, "https://node.example", "inst")
	now := int64(1_800_000_000_000)
	service.now = func() int64 { return now }
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	invite := func() Invite {
		t.Helper()
		created, err := service.CreateInvite(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}

	withdrawn, other := invite(), invite()
	if err := service.RevokeInvite(ctx, withdrawn.InviteID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Redeem(ctx, withdrawn.PairingCode, "Phone", key); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("a withdrawn invite was redeemed: %v", err)
	}
	if _, err := service.Redeem(ctx, other.PairingCode, "Phone", key); err != nil {
		t.Fatalf("withdrawing one took the other along: %v", err)
	}

	expired := invite()
	now += inviteTTL.Milliseconds() + 1
	for name, id := range map[string]string{"withdrawn": withdrawn.InviteID, "used": other.InviteID, "expired": expired.InviteID, "unknown": "nobody"} {
		if err := service.RevokeInvite(ctx, id); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if devices, err := service.ListDevices(ctx); err != nil || len(devices) != 1 {
		t.Fatalf("devices = %v, %v", devices, err)
	}
}
