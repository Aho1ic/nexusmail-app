package gatewayv2

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// signatureFixture mirrors tests/contract/gateway-ingress-signature.json, the file
// the Cloudflare Worker test also loads. Both sides verifying the same vectors is
// what catches a canonical-form or encoder drift at contract-check time rather than
// as failed deliveries in production (§9.5: share golden fixtures).
type signatureFixture struct {
	Scenario string `json:"scenario"`
	Secret   string `json:"secret"`
	RawBody  string `json:"raw_body"`
	Cases    []struct {
		Name                string `json:"name"`
		KeyID               string `json:"key_id"`
		TimestampMS         string `json:"timestamp_ms"`
		Nonce               string `json:"nonce"`
		DeliveryID          string `json:"delivery_id"`
		EnvelopeFrom        string `json:"envelope_from"`
		EnvelopeTo          string `json:"envelope_to"`
		EnvelopeFromEncoded string `json:"envelope_from_encoded"`
		EnvelopeToEncoded   string `json:"envelope_to_encoded"`
		BodyHash            string `json:"body_hash"`
		Canonical           string `json:"canonical"`
		Signature           string `json:"signature"`
	} `json:"cases"`
}

func loadSignatureFixture(t *testing.T) signatureFixture {
	t.Helper()
	path := filepath.Join("..", "..", "..", "tests", "contract", "gateway-ingress-signature.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	var fixture signatureFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture has no cases")
	}
	return fixture
}

// TestSharedSignatureFixtureMatchesImplementation is the drift guard: the Go
// encoder, canonical-string builder and signer must reproduce every vector the
// Worker also verifies. A mismatch here means one side changed the signed bytes.
func TestSharedSignatureFixtureMatchesImplementation(t *testing.T) {
	fixture := loadSignatureFixture(t)
	if got := string(fixture.RawBody); got == "" {
		t.Fatal("fixture has no raw body")
	}

	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			if got := RFC3986Encode(c.EnvelopeFrom); got != c.EnvelopeFromEncoded {
				t.Errorf("RFC3986Encode(from) = %q, want %q", got, c.EnvelopeFromEncoded)
			}
			if got := RFC3986Encode(c.EnvelopeTo); got != c.EnvelopeToEncoded {
				t.Errorf("RFC3986Encode(to) = %q, want %q", got, c.EnvelopeToEncoded)
			}

			canonical := CanonicalString(CanonicalInput{
				KeyID:        c.KeyID,
				Timestamp:    c.TimestampMS,
				Nonce:        c.Nonce,
				DeliveryID:   c.DeliveryID,
				EnvelopeFrom: c.EnvelopeFromEncoded,
				EnvelopeTo:   c.EnvelopeToEncoded,
				BodyHash:     c.BodyHash,
			})
			if canonical != c.Canonical {
				t.Errorf("canonical string drift\n got: %q\nwant: %q", canonical, c.Canonical)
			}

			signature := SignCanonical([]byte(fixture.Secret), CanonicalInput{
				KeyID:        c.KeyID,
				Timestamp:    c.TimestampMS,
				Nonce:        c.Nonce,
				DeliveryID:   c.DeliveryID,
				EnvelopeFrom: c.EnvelopeFromEncoded,
				EnvelopeTo:   c.EnvelopeToEncoded,
				BodyHash:     c.BodyHash,
			})
			if signature != c.Signature {
				t.Errorf("signature drift\n got: %q\nwant: %q", signature, c.Signature)
			}
		})
	}
}

// TestSharedFixtureVerifiesThroughTheRealVerifier proves the vectors are not just
// hash-compatible: a real verifier, configured with the fixture secret and clock,
// accepts the signed request. Without this the fixture could drift into a shape the
// canonical builder likes but the verifier rejects for an unrelated reason.
func TestSharedFixtureVerifiesThroughTheRealVerifier(t *testing.T) {
	fixture := loadSignatureFixture(t)
	body := []byte(fixture.RawBody)

	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			ms, err := strconv.ParseInt(c.TimestampMS, 10, 64)
			if err != nil {
				t.Fatalf("fixture timestamp: %v", err)
			}
			keys, err := NewStaticKeyStore(SigningKey{KeyID: c.KeyID, Secret: []byte(fixture.Secret)})
			if err != nil {
				t.Fatalf("key store: %v", err)
			}
			verifier := NewVerifier(keys, func() time.Time { return time.UnixMilli(ms) })

			req, err := verifier.Verify(Headers{
				KeyID:        c.KeyID,
				Timestamp:    c.TimestampMS,
				Nonce:        c.Nonce,
				DeliveryID:   c.DeliveryID,
				EnvelopeFrom: c.EnvelopeFromEncoded,
				EnvelopeTo:   c.EnvelopeToEncoded,
				Signature:    c.Signature,
			}, body)
			if err != nil {
				t.Fatalf("fixture case %q did not verify: %v", c.Name, err)
			}
			if req.Recipient != normaliseExpected(c.EnvelopeTo) {
				t.Errorf("recipient = %q, want %q", req.Recipient, normaliseExpected(c.EnvelopeTo))
			}
		})
	}
}

// normaliseExpected reproduces the verifier's address normalisation so the
// expectation is stated in the same terms rather than hardcoded per case.
func normaliseExpected(raw string) string {
	local, domain, found := strings.Cut(raw, "@")
	if !found {
		return raw
	}
	return strings.TrimSpace(local) + "@" + strings.ToLower(strings.TrimSpace(domain))
}
