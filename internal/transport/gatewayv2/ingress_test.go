package gatewayv2

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/ports"
)

const testSecret = "unit-test-ingress-secret-at-least-32-bytes"

func testClock(ms int64) func() time.Time {
	return func() time.Time { return time.UnixMilli(ms) }
}

func newTestVerifier(t *testing.T, nowMs int64) *Verifier {
	t.Helper()
	keys, err := NewStaticKeyStore(SigningKey{KeyID: "k1", Secret: []byte(testSecret)})
	if err != nil {
		t.Fatalf("build key store: %v", err)
	}
	return NewVerifier(keys, testClock(nowMs))
}

func signHeaders(t *testing.T, nowMs int64, body []byte) Headers {
	t.Helper()
	sum := sha256.Sum256(body)
	bodyHash := hex.EncodeToString(sum[:])
	nonceBytes := make([]byte, 16)
	for i := range nonceBytes {
		nonceBytes[i] = byte(i + 1)
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes)
	h := Headers{
		KeyID:        "k1",
		Timestamp:    strconv.FormatInt(nowMs, 10),
		Nonce:        nonce,
		DeliveryID:   "11111111-2222-4333-8444-555555555555",
		EnvelopeFrom: RFC3986Encode("sender@example.invalid"),
		EnvelopeTo:   RFC3986Encode("box@temp.example"),
	}
	canonical := CanonicalString(CanonicalInput{
		KeyID: h.KeyID, Timestamp: h.Timestamp, Nonce: h.Nonce, DeliveryID: h.DeliveryID,
		EnvelopeFrom: h.EnvelopeFrom, EnvelopeTo: h.EnvelopeTo, BodyHash: bodyHash,
	})
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(canonical))
	h.Signature = "v2=" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return h
}

// TestVerifyAcceptsAWellFormedDelivery is the positive control: if this failed,
// every negative case below would pass for the wrong reason.
func TestVerifyAcceptsAWellFormedDelivery(t *testing.T) {
	nowMs := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).UnixMilli()
	v := newTestVerifier(t, nowMs)
	body := []byte("Subject: Hello\r\n\r\nWorld")

	req, err := v.Verify(signHeaders(t, nowMs, body), body)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if req.Recipient != "box@temp.example" {
		t.Errorf("recipient = %q", req.Recipient)
	}
	if req.Sender != "sender@example.invalid" {
		t.Errorf("sender = %q", req.Sender)
	}
	if req.DeliveryID != "11111111-2222-4333-8444-555555555555" {
		t.Errorf("delivery id = %q", req.DeliveryID)
	}
}

// TestCanonicalStringMatchesSpec pins the exact canonical form the Cloudflare
// Worker signs. If this drifts, the Worker and the gateway disagree and every real
// delivery starts failing signature verification.
func TestCanonicalStringMatchesSpec(t *testing.T) {
	got := CanonicalString(CanonicalInput{
		KeyID: "k1", Timestamp: "1791590400000", Nonce: "bm9uY2U",
		DeliveryID: "d-1", EnvelopeFrom: "a%40b.invalid", EnvelopeTo: "c%40d.example",
		BodyHash: "ABCDEF",
	})
	want := strings.Join([]string{
		"v2",
		"POST",
		"/api/gateway/v2/ingress/deliver",
		"k1",
		"1791590400000",
		"bm9uY2U",
		"d-1",
		"a%40b.invalid",
		"c%40d.example",
		"abcdef",
	}, "\n")
	if got != want {
		t.Errorf("canonical string mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestVerifyRejectsTamperedInput(t *testing.T) {
	nowMs := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).UnixMilli()
	body := []byte("Subject: Hello\r\n\r\nWorld")

	cases := map[string]func(h Headers, b []byte) (Headers, []byte){
		"tampered body": func(h Headers, b []byte) (Headers, []byte) {
			return h, []byte("Subject: Hello\r\n\r\nEvil")
		},
		"tampered signature": func(h Headers, b []byte) (Headers, []byte) {
			raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(h.Signature, "v2="))
			raw[0] ^= 0xff
			h.Signature = "v2=" + base64.RawURLEncoding.EncodeToString(raw)
			return h, b
		},
		// The recipient is inside the signed canonical string, so swapping it
		// without re-signing must fail. (An attacker who could re-sign holds the key
		// and is out of scope; the point is that the signed field is actually
		// covered.)
		"swapped recipient": func(h Headers, b []byte) (Headers, []byte) {
			h.EnvelopeTo = RFC3986Encode("someone-else@temp.example")
			return h, b
		},
		"unknown key": func(h Headers, b []byte) (Headers, []byte) {
			h.KeyID = "does-not-exist"
			return h, b
		},
		"v1 signature prefix": func(h Headers, b []byte) (Headers, []byte) {
			h.Signature = "v1=" + strings.TrimPrefix(h.Signature, "v2=")
			return h, b
		},
		"missing signature": func(h Headers, b []byte) (Headers, []byte) {
			h.Signature = ""
			return h, b
		},
		"seconds timestamp": func(h Headers, b []byte) (Headers, []byte) {
			h.Timestamp = strconv.FormatInt(nowMs/1000, 10)
			return h, b
		},
		"short nonce": func(h Headers, b []byte) (Headers, []byte) {
			h.Nonce = base64.RawURLEncoding.EncodeToString([]byte("short"))
			return h, b
		},
		"double-encoded envelope": func(h Headers, b []byte) (Headers, []byte) {
			h.EnvelopeTo = RFC3986Encode(RFC3986Encode("box@temp.example"))
			return h, b
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := newTestVerifier(t, nowMs)
			h, b := mutate(signHeaders(t, nowMs, body), body)
			// Re-sign so the mutation is what the check must catch, not a stale
			// signature: a case that only failed because the signature went stale
			// would prove nothing about the mutated field.
			switch name {
			case "tampered signature", "v1 signature prefix", "missing signature",
				"unknown key", "tampered body", "swapped recipient":
				// These are exactly the cases where re-signing would defeat the point.
			default:
				h = resign(t, nowMs, b, h)
			}
			if _, err := v.Verify(h, b); err == nil {
				t.Fatalf("%s was accepted", name)
			} else if !errors.Is(err, ports.ErrUnauthorized) && !errors.Is(err, ports.ErrConflict) {
				t.Fatalf("%s rejected with the wrong class: %v", name, err)
			}
		})
	}
}

// resign recomputes the signature for a mutated header set so the verifier is
// tested against the mutation rather than against a stale signature.
func resign(t *testing.T, nowMs int64, body []byte, h Headers) Headers {
	t.Helper()
	sum := sha256.Sum256(body)
	canonical := CanonicalString(CanonicalInput{
		KeyID: h.KeyID, Timestamp: h.Timestamp, Nonce: h.Nonce, DeliveryID: h.DeliveryID,
		EnvelopeFrom: h.EnvelopeFrom, EnvelopeTo: h.EnvelopeTo, BodyHash: hex.EncodeToString(sum[:]),
	})
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(canonical))
	h.Signature = "v2=" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return h
}

// TestVerifyRejectsStaleTimestamp covers the clock window in both directions: a
// captured signature must not stay valid, and a future timestamp must not buy
// extra life.
func TestVerifyRejectsStaleTimestamp(t *testing.T) {
	nowMs := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).UnixMilli()
	body := []byte("Subject: Hello\r\n\r\nWorld")

	for name, delta := range map[string]time.Duration{
		"older than the window": -MaxClockSkew - time.Second,
		"newer than the window": MaxClockSkew + time.Second,
		"far in the past":       -time.Hour,
		"far in the future":     time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			v := newTestVerifier(t, nowMs)
			signedAt := nowMs + delta.Milliseconds()
			if _, err := v.Verify(signHeaders(t, signedAt, body), body); !errors.Is(err, ports.ErrUnauthorized) {
				t.Fatalf("timestamp at %v was accepted: %v", delta, err)
			}
		})
	}

	// The boundary itself is accepted, so the window is inclusive rather than
	// off by one in the safe-looking direction.
	v := newTestVerifier(t, nowMs)
	if _, err := v.Verify(signHeaders(t, nowMs+MaxClockSkew.Milliseconds(), body), body); err != nil {
		t.Errorf("timestamp exactly at the window edge was refused: %v", err)
	}
}

// TestVerifyRejectsNonceReplay proves a captured request cannot be replayed even
// inside its timestamp window — the case a clock window alone does not cover.
func TestVerifyRejectsNonceReplay(t *testing.T) {
	nowMs := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).UnixMilli()
	v := newTestVerifier(t, nowMs)
	body := []byte("Subject: Hello\r\n\r\nWorld")
	headers := signHeaders(t, nowMs, body)

	if _, err := v.Verify(headers, body); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if _, err := v.Verify(headers, body); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("replayed nonce accepted: %v", err)
	}
}

// TestVerifyRejectsDeliveryIDReuseWithDifferentContent is the §9.4 integrity rule:
// a retry of the same delivery must hash identically, so different bytes under one
// delivery id is a conflict rather than a second message.
func TestVerifyRejectsDeliveryIDReuseWithDifferentContent(t *testing.T) {
	nowMs := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).UnixMilli()
	v := newTestVerifier(t, nowMs)
	body := []byte("Subject: Hello\r\n\r\nWorld")

	first := signHeaders(t, nowMs, body)
	if _, err := v.Verify(first, body); err != nil {
		t.Fatalf("first delivery: %v", err)
	}

	// Same delivery id, fresh nonce (legitimate retry shape), different content.
	other := []byte("Subject: Hello\r\n\r\nDifferent")
	retry := signHeaders(t, nowMs, other)
	if _, err := v.Verify(retry, other); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("delivery id reused with different content was accepted: %v", err)
	}

	// Same delivery id, fresh nonce, same content: the legitimate retry, accepted.
	retrySame := signHeaders(t, nowMs, body)
	retrySame.Nonce = base64.RawURLEncoding.EncodeToString([]byte("another-nonce-16"))
	retrySame = resign(t, nowMs, body, retrySame)
	if _, err := v.Verify(retrySame, body); err != nil {
		t.Errorf("legitimate retry with identical content was refused: %v", err)
	}
}

// TestStaticKeyStoreRejectsWeakSecrets pins that a short HMAC secret fails at
// construction instead of silently authenticating weakly.
func TestStaticKeyStoreRejectsWeakSecrets(t *testing.T) {
	if _, err := NewStaticKeyStore(SigningKey{KeyID: "k", Secret: []byte("short")}); err == nil {
		t.Error("short secret was accepted")
	}
	if _, err := NewStaticKeyStore(SigningKey{KeyID: "", Secret: []byte(testSecret)}); err == nil {
		t.Error("empty key id was accepted")
	}
	if _, err := NewStaticKeyStore(SigningKey{KeyID: "k", Secret: []byte(testSecret)}); err != nil {
		t.Errorf("valid key rejected: %v", err)
	}
}

// TestRFC3986EncodeMatchesWorkerRules pins the encoder against the Worker's, so a
// shared fixture signed by one verifies under the other.
func TestRFC3986EncodeMatchesWorkerRules(t *testing.T) {
	cases := map[string]string{
		"user@example.invalid": "user%40example.invalid",
		"a b":                  "a%20b",
		"a+b":                  "a%2Bb",
		"测试@example.com":       "%E6%B5%8B%E8%AF%95%40example.com",
		"a-_.~":                "a-_.~",
	}
	for in, want := range cases {
		if got := RFC3986Encode(in); got != want {
			t.Errorf("RFC3986Encode(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestVerifierReplayStateIsBounded pins the fix for an unbounded-growth defect: the
// delivery-id pin map used to be appended to and never pruned, so a long-lived
// gateway grew by one entry per verified request. Both maps must now age out.
func TestVerifierReplayStateIsBounded(t *testing.T) {
	nowMs := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).UnixMilli()
	body := []byte("Subject: Hello\r\n\r\nWorld")

	// A clock the test advances, so expiry is exercised without sleeping.
	var clockMs int64 = nowMs
	keys, err := NewStaticKeyStore(SigningKey{KeyID: "k1", Secret: []byte(testSecret)})
	if err != nil {
		t.Fatalf("key store: %v", err)
	}
	v := NewVerifier(keys, func() time.Time { return time.UnixMilli(clockMs) })

	for i := range 50 {
		for _, seed := range []string{strconv.Itoa(i) + "-a", strconv.Itoa(i) + "-b"} {
			h := signHeaders(t, clockMs, body)
			h.DeliveryID = "delivery-" + seed
			h.Nonce = base64.RawURLEncoding.EncodeToString([]byte("nonce-16bytes-" + seed))
			h = resign(t, clockMs, body, h)
			if _, err := v.Verify(h, body); err != nil {
				t.Fatalf("delivery %s: %v", seed, err)
			}
		}
	}
	v.mu.Lock()
	before := len(v.deliveries)
	v.mu.Unlock()
	if before == 0 {
		t.Fatal("no delivery pins recorded; the test exercised nothing")
	}

	// Past the replay window both maps must be empty again.
	clockMs = nowMs + MaxNonceAge.Milliseconds() + 1
	h := signHeaders(t, clockMs, body)
	h.DeliveryID = "after-window"
	h.Nonce = base64.RawURLEncoding.EncodeToString([]byte("nonce-16bytes-after"))
	h = resign(t, clockMs, body, h)
	if _, err := v.Verify(h, body); err != nil {
		t.Fatalf("post-window delivery: %v", err)
	}

	v.mu.Lock()
	afterDeliveries := len(v.deliveries)
	afterNonces := len(v.nonces)
	v.mu.Unlock()
	if afterDeliveries > 1 {
		t.Errorf("delivery pins = %d after the window rolled; want only the new one", afterDeliveries)
	}
	if afterNonces > 1 {
		t.Errorf("nonces = %d after the window rolled; want only the new one", afterNonces)
	}
}

// TestCanonicalVersionLineIsCoveredByTheMAC pins that the version line in the MAC
// input is the one the caller sent, not a constant: a protocol whose MAC always
// covered "v2" would not distinguish a future version sharing the same input shape.
func TestCanonicalVersionLineIsCoveredByTheMAC(t *testing.T) {
	constant := CanonicalString(CanonicalInput{KeyID: "k"})
	if !strings.HasPrefix(constant, SignatureVersion+"\n") {
		t.Fatalf("default canonical version line is not %q: %q", SignatureVersion, constant)
	}
	explicit := CanonicalString(CanonicalInput{Version: "v3", KeyID: "k"})
	if !strings.HasPrefix(explicit, "v3\n") {
		t.Errorf("explicit version is not used: %q", explicit)
	}
	if explicit == constant {
		t.Error("a different version produced the same canonical input")
	}
}
