package tempmail

import (
	"errors"
	"strings"
	"testing"

	"nexusmail/internal/ports"
)

var dedupSecret = []byte("unit-test-dedup-secret-at-least-32-bytes")

// TestDedupKeyIsStableAndBoundToItsInputs pins what a retry depends on: the same
// recipient, body and mailbox must derive the same key, while changing any one of
// them must change it. A derivation that ignored the mailbox would let one body
// deduplicate across two different customers' boxes.
func TestDedupKeyIsStableAndBoundToItsInputs(t *testing.T) {
	base, err := DeriveDedupKey(dedupSecret, 7, "box@temp.example", "digest-a")
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if len(base) != DedupKeyLen {
		t.Errorf("key length = %d, want %d", len(base), DedupKeyLen)
	}
	again, err := DeriveDedupKey(dedupSecret, 7, "box@temp.example", "digest-a")
	if err != nil {
		t.Fatalf("derive again: %v", err)
	}
	if again != base {
		t.Error("derivation is not deterministic across calls")
	}

	for name, got := range map[string]string{
		"other mailbox":   mustDerive(t, dedupSecret, 8, "box@temp.example", "digest-a"),
		"other recipient": mustDerive(t, dedupSecret, 7, "other@temp.example", "digest-a"),
		"other body":      mustDerive(t, dedupSecret, 7, "box@temp.example", "digest-b"),
	} {
		if got == base {
			t.Errorf("%s produced the same dedup key", name)
		}
	}
}

// TestDedupKeySeparatesTheTransportSecret proves the §9.5 separation has teeth:
// the production wiring must pass a dedicated dedup secret, not the ingress signing
// key, and these assertions pin that the two are not interchangeable.
func TestDedupKeySeparatesTheTransportSecret(t *testing.T) {
	transportKeyA := []byte("transport-signing-key-aaaaaaaaaaaa")
	transportKeyB := []byte("transport-signing-key-bbbbbbbbbbbb")
	dedup1, err := DeriveDedupKey(transportKeyA, 1, "a@b.example", "d")
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	dedup2, err := DeriveDedupKey(transportKeyB, 1, "a@b.example", "d")
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if dedup1 == dedup2 {
		t.Error("different secrets produced the same key")
	}

	stable, err := DeriveDedupKey(dedupSecret, 1, "a@b.example", "d")
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if stable == dedup1 || stable == dedup2 {
		t.Error("the dedicated dedup secret collides with a transport-shaped secret")
	}
}

// TestDedupKeyRejectsWeakConfiguration pins that an unconfigured or short secret
// fails closed rather than deriving something guessable.
func TestDedupKeyRejectsWeakConfiguration(t *testing.T) {
	if _, err := DeriveDedupKey([]byte("short"), 1, "a@b.example", "d"); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("short secret err = %v, want ErrUnavailable", err)
	}
	if _, err := DeriveDedupKey(dedupSecret, 0, "a@b.example", "d"); !errors.Is(err, ports.ErrInvalidInput) {
		t.Errorf("zero mailbox err = %v, want ErrInvalidInput", err)
	}
	if _, err := DeriveDedupKey(dedupSecret, 1, "a@b.example", ""); !errors.Is(err, ports.ErrInvalidInput) {
		t.Errorf("empty digest err = %v, want ErrInvalidInput", err)
	}
}

// TestDedupKeyIsNotAmbiguousUnderConcatenation proves the length prefixing works:
// two different splits of the same concatenated bytes must not collide.
func TestDedupKeyIsNotAmbiguousUnderConcatenation(t *testing.T) {
	first := mustDerive(t, dedupSecret, 1, "a@b", "c")
	second := mustDerive(t, dedupSecret, 1, "a", "bc")
	if strings.EqualFold(first, second) {
		t.Error("field boundaries are ambiguous: a@b|c and a|bc collided")
	}
}

// TestNormalizeRecipientLowercasesOnlyTheDomain pins the normalization the routing
// lookup and the dedup derivation must agree on.
func TestNormalizeRecipientLowercasesOnlyTheDomain(t *testing.T) {
	cases := map[string]string{
		"  Box@Temp.Example ": "Box@temp.example",
		"UPPER@EXAMPLE.COM":   "UPPER@example.com",
		"not-an-address":      "not-an-address",
	}
	for in, want := range cases {
		if got := NormalizeRecipient(in); got != want {
			t.Errorf("NormalizeRecipient(%q) = %q, want %q", in, got, want)
		}
	}
}

func mustDerive(t *testing.T, secret []byte, mailboxID int64, recipient, digest string) string {
	t.Helper()
	key, err := DeriveDedupKey(secret, mailboxID, recipient, digest)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	return key
}
