package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPinnedTempMailboxSerialisesExpiresAtAsNull pins the wire shape OpenAPI gives
// a pinned mailbox: expires_at present and null. With omitempty the field vanished,
// and a client that reads "absent" as "not loaded yet" or as a schema violation
// could not tell a pinned mailbox from a broken response.
func TestPinnedTempMailboxSerialisesExpiresAtAsNull(t *testing.T) {
	pinned, err := json.Marshal(TempMailbox{ID: 1, Address: "keep@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pinned), `"expires_at":null`) {
		t.Fatalf("a pinned mailbox serialises as %s, want expires_at: null", pinned)
	}
	expires := int64(1_700_000_000_000)
	timed, err := json.Marshal(TempMailbox{ID: 2, Address: "brief@example.com", ExpiresAt: &expires})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(timed), `"expires_at":1700000000000`) {
		t.Fatalf("a timed mailbox serialises as %s, want its expiry", timed)
	}
}

// TestUnlimitedPublicShareSerialisesExpiresAtAsNull is the same contract for a share without an
// expiry: OpenAPI's PublicShare.expires_at is nullable, and omitempty dropped the field instead.
func TestUnlimitedPublicShareSerialisesExpiresAtAsNull(t *testing.T) {
	unlimited, err := json.Marshal(PublicShare{ID: 1, Kind: "temp_mailbox", TokenPrefix: "abcd"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unlimited), `"expires_at":null`) {
		t.Fatalf("an unlimited share serialises as %s, want expires_at: null", unlimited)
	}
}
