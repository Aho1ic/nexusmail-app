package controltoken

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"
)

// The Gateway accepts a credential Control mints, so the properties that matter are the ones
// that decide whether an attacker can compose one: the signature must bind the payload, a key
// that is not Control's must not produce an accepted token, and the clock must be enforced at
// the boundary rather than near it.

// testKey is derived from a fixed seed so a failure is reproducible.
var testKey = ed25519.NewKeyFromSeed([]byte("control-token-test-seed-32-bytes"))

func testPublic() ed25519.PublicKey { return testKey.Public().(ed25519.PublicKey) }

func TestSignAndVerifyRoundTrip(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, err := Sign(testKey, "user-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	claims, err := Verify(testPublic(), token, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Subject != "user-1" {
		t.Errorf("subject = %q, want user-1", claims.Subject)
	}
}

func TestVerifyRejectsATamperedPayload(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, err := Sign(testKey, "user-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	// Swap the subject in the payload while keeping the original signature: this is the attack
	// the signature exists to stop, and it is the one a verifier that decoded before checking would
	// accept.
	other, err := Sign(testKey, "user-2", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign other: %v", err)
	}
	otherPayload, _, _ := cut(other)
	_, signature, _ := cut(token)
	if _, err := Verify(testPublic(), otherPayload+"."+signature, now.Add(time.Minute)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("verify a swapped payload: err = %v, want ErrBadSignature", err)
	}
}

func TestVerifyRejectsAnotherKeysToken(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	foreign := ed25519.NewKeyFromSeed([]byte("another-deployment-seed-32-bytes"))
	token, err := Sign(foreign, "user-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := Verify(testPublic(), token, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("verify a foreign key's token: err = %v, want ErrBadSignature", err)
	}
}

// TestARetiredHMACTokenIsRefused pins the format change: a token signed the old way (a 32-byte HMAC over
// the same payload) must not verify under the new key, whatever the HMAC key was.
func TestARetiredHMACTokenIsRefused(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, err := Sign(testKey, "user-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	payload, _, _ := cut(token)
	hmacShaped := payload + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	if _, err := Verify(testPublic(), hmacShaped, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("verify an HMAC-shaped token: err = %v, want ErrBadSignature", err)
	}
}

func TestVerifyEnforcesTheExpiryBoundary(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, err := Sign(testKey, "user-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	// One second before the deadline the token is valid; exactly at it, it is not. A verifier
	// using <= for the comparison would accept a token for an extra instant, and the boundary
	// is the case a test that only checked "long expired" would miss.
	if _, err := Verify(testPublic(), token, now.Add(10*time.Minute-time.Second)); err != nil {
		t.Errorf("one second before expiry: %v, want valid", err)
	}
	if _, err := Verify(testPublic(), token, now.Add(10*time.Minute)); !errors.Is(err, ErrExpired) {
		t.Errorf("exactly at expiry: err = %v, want ErrExpired", err)
	}
	if _, err := Verify(testPublic(), token, now.Add(11*time.Minute)); !errors.Is(err, ErrExpired) {
		t.Errorf("after expiry: err = %v, want ErrExpired", err)
	}
}

func TestVerifyRejectsMalformedInput(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := map[string]string{
		"empty":            "",
		"no separator":     "abcdef",
		"empty payload":    ".signature",
		"empty signature":  "payload.",
		"not base64":       "!!!.???",
		"payload not json": "bm90LWpzb24.c2ln",
	}
	for name, presented := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Verify(testPublic(), presented, now); err == nil {
				t.Errorf("verify(%q) accepted malformed input", presented)
			}
		})
	}
}

func TestSignAndVerifyRefuseABadKeyOrAnEmptySubject(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	if _, err := Sign(ed25519.PrivateKey("short"), "user-1", now, time.Minute); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("sign with a short key: err = %v, want ErrInvalidKey", err)
	}
	if _, err := Verify(ed25519.PublicKey("short"), "a.b", now); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("verify with a short key: err = %v, want ErrInvalidKey", err)
	}
	if _, err := Sign(testKey, "", now, time.Minute); !errors.Is(err, ErrMissingSubject) {
		t.Errorf("sign with no subject: err = %v, want ErrMissingSubject", err)
	}
}

// TestKeysParseFromEveryAcceptedEncoding: the operator-facing forms (base64 seed or raw public key, and the
// PEM blocks openssl writes) all produce the same key, and a wrong-sized or wrong-typed key is refused.
func TestKeysParseFromEveryAcceptedEncoding(t *testing.T) {
	private, err := ParsePrivateKey(EncodePrivateKey(testKey))
	if err != nil || !private.Equal(testKey) {
		t.Fatalf("base64 seed: key = %v, err = %v", private, err)
	}
	public, err := ParsePublicKey(EncodePublicKey(testPublic()))
	if err != nil || !public.Equal(testPublic()) {
		t.Fatalf("base64 public key: key = %v, err = %v", public, err)
	}

	pkcs8, err := x509.MarshalPKCS8PrivateKey(testKey)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	private, err = ParsePrivateKey(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})))
	if err != nil || !private.Equal(testKey) {
		t.Fatalf("PEM private key: key = %v, err = %v", private, err)
	}
	pkix, err := x509.MarshalPKIXPublicKey(testPublic())
	if err != nil {
		t.Fatalf("marshal pkix: %v", err)
	}
	public, err = ParsePublicKey(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pkix})))
	if err != nil || !public.Equal(testPublic()) {
		t.Fatalf("PEM public key: key = %v, err = %v", public, err)
	}

	for name, value := range map[string]string{
		"empty":                 "",
		"short seed":            base64.StdEncoding.EncodeToString([]byte("short")),
		"an old shared secret":  strings.Repeat("k", 40),
		"a public key as seed?": base64.StdEncoding.EncodeToString(make([]byte, 33)),
	} {
		if _, err := ParsePrivateKey(value); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("private %s: err = %v, want ErrInvalidKey", name, err)
		}
		if _, err := ParsePublicKey(value); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("public %s: err = %v, want ErrInvalidKey", name, err)
		}
	}
}

// A session-bound token names the refresh lineage it was minted for, so the planes that verify it can tell a
// revoked device's leftover token from a live one (review round 2, S01/S05).
func TestASessionTokenCarriesItsSessionAndExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, err := SignSession(testKey, "user-1", "family-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	claims, err := Verify(testPublic(), token, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Subject != "user-1" || claims.Session != "family-1" {
		t.Fatalf("claims = %+v, want user-1 / family-1", claims)
	}
	if claims.ExpiresAt != now.Add(10*time.Minute).Unix() {
		t.Fatalf("expiry = %d", claims.ExpiresAt)
	}
	// A token signed without a session still verifies and says so with an empty session.
	legacy, err := Sign(testKey, "user-1", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if claims, err := Verify(testPublic(), legacy, now); err != nil || claims.Session != "" {
		t.Fatalf("legacy claims = %+v, %v", claims, err)
	}
}
