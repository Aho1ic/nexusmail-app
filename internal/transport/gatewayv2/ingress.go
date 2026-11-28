// Package gatewayv2 implements the hosted Gateway data-plane HTTP surface
// (/api/gateway/v2). T27 covers the ingress endpoint: the signed, bounded,
// deduplicated inbound path that the Cloudflare Email Worker (or an MTA) posts to.
package gatewayv2

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/ports"
)

// CanonicalPath is the exact request path the transport signature covers. It is
// part of the signed canonical string, so a signature cannot be replayed against
// a different endpoint (§9.5).
const CanonicalPath = "/api/gateway/v2/ingress/deliver"

// SignatureVersion prefixes the X-Nexus-Signature value. v1 (seconds) and v2
// (milliseconds) never mix: v2 exists precisely because the v1 timestamp unit
// differs, and silently accepting either would double the replay window.
const SignatureVersion = "v2"

// MaxClockSkew is the accepted absolute difference between the signature
// timestamp and server time. §9.5 recommends ±120s: long enough for a slow
// retry path, short enough that a captured signature ages out quickly.
const MaxClockSkew = 120 * time.Second

// MaxNonceAge bounds the replay cache. A nonce is remembered for the skew window
// plus a margin, so a nonce first seen at the edge of the window is still refused
// once it would be valid again.
const MaxNonceAge = 2 * MaxClockSkew

// MinNonceBytes is the entropy floor for a v2 nonce (§9.5: at least 128 bit).
const MinNonceBytes = 16

// maxEnvelopeLen bounds the envelope headers so a caller cannot force unbounded
// canonical-string allocation before the signature is even checked.
const maxEnvelopeLen = 4096

// SigningKey is one ingress key: an identifier and the secret it authenticates
// with. Keys are rotated by overlap — the previous key stays valid for a short
// window while the Worker switches to the new one.
type SigningKey struct {
	KeyID  string
	Secret []byte
}

// KeyStore resolves a key id to its secret. A missing id, or a secret shorter
// than the minimum, is an authentication failure rather than a configuration one,
// so the caller sees 401 and the detail stays in the log.
type KeyStore interface {
	LookupKey(keyID string) (SigningKey, bool)
}

// StaticKeyStore is a fixed key set, used by the embedded/self-hosted deployment
// and by tests. Key rotation is a restart for this implementation; the hosted
// gateway injects a store backed by its config service.
type StaticKeyStore struct {
	keys map[string]SigningKey
}

// NewStaticKeyStore builds a store from key id / secret pairs. A key whose id or
// secret is empty, or whose secret is shorter than 32 bytes, is rejected: a short
// HMAC secret is a brute-force target and must fail loudly at construction rather
// than silently authenticate weakly.
func NewStaticKeyStore(keys ...SigningKey) (*StaticKeyStore, error) {
	store := &StaticKeyStore{keys: make(map[string]SigningKey, len(keys))}
	for _, key := range keys {
		if key.KeyID == "" {
			return nil, errors.New("ingress key id is required")
		}
		if len(key.Secret) < 32 {
			return nil, fmt.Errorf("ingress key %q secret must be at least 32 bytes", key.KeyID)
		}
		store.keys[key.KeyID] = key
	}
	return store, nil
}

func (s *StaticKeyStore) LookupKey(keyID string) (SigningKey, bool) {
	key, ok := s.keys[keyID]
	return key, ok
}

// Envelope is the verified routing metadata of one delivery. From and To are the
// raw (still percent-encoded as sent) values from the signed headers.
type Envelope struct {
	KeyID      string
	Timestamp  time.Time
	Nonce      string
	DeliveryID string
	From       string
	To         string
	BodyHash   string
}

// IngressRequest is a delivery that passed signature verification, together with
// the bytes those headers authenticated.
type IngressRequest struct {
	Envelope
	// Recipient is the decoded, lowercased envelope recipient.
	Recipient string
	// Sender is the decoded envelope sender. It is data, never an identity: an
	// envelope from is trivially spoofable and authenticates nothing (§9.5).
	Sender string
	// RawBody is the message the signature's body hash covers.
	RawBody []byte
}

// Verifier checks v2 ingress signatures, enforces the clock window, refuses
// replayed nonces, and refuses a delivery id re-presented with different content.
type Verifier struct {
	keys   KeyStore
	now    func() time.Time
	mu     sync.Mutex
	nonces map[string]int64
	// deliveries records the body hash a delivery id was first seen with, and when.
	// A delivery id is the ingress's idempotency key, so reusing it with different
	// bytes is an integrity conflict, not a retry. Entries are pruned on the same
	// schedule as the nonces: leaving them forever would make this map an unbounded
	// request counter, since every verified request inserts one.
	deliveries map[string]deliveryPin
}

// deliveryPin is the first content seen for a delivery id, with the time it was
// seen so the entry can expire with the nonce window. Past that window the
// delivery's signature could not be inside its timestamp bound anyway, so the pin
// is redundant rather than merely stale.
type deliveryPin struct {
	bodyHash string
	seenAtMs int64
}

// NewVerifier builds a verifier. A nil clock means time.Now, and a nil key store
// means every lookup fails, so an unconfigured verifier cannot authenticate.
func NewVerifier(keys KeyStore, now func() time.Time) *Verifier {
	if now == nil {
		now = time.Now
	}
	return &Verifier{
		keys:       keys,
		now:        now,
		nonces:     make(map[string]int64),
		deliveries: make(map[string]deliveryPin),
	}
}

// Headers carries the signed ingress headers, already extracted from the request.
// Duplicate headers must be detected by the caller and rejected there, because by
// the time they reach a map the duplicate is already lost — an attacker who can
// send two X-Nexus-Delivery-Id values must not get the second one silently used.
type Headers struct {
	KeyID        string
	Timestamp    string
	Nonce        string
	DeliveryID   string
	EnvelopeFrom string
	EnvelopeTo   string
	Signature    string
	// ContentSHA256 is the sender's statement of the body's SHA-256 (X-Nexus-Content-SHA256), optional.
	// It is the value the canonical string's last line carries, so with it the signature can be checked
	// from the headers alone, before the body is read. It is never trusted for the body itself: Verify
	// hashes the received bytes, and a body that differs from the stated digest fails the signature there.
	ContentSHA256 string
}

// Verify authenticates one delivery. body is the raw MIME the body hash covers.
// The checks are ordered so the cheapest and most definitive ones run first, and
// nothing about why a specific check failed is echoed to the caller.
func (v *Verifier) Verify(h Headers, body []byte) (IngressRequest, error) {
	checked, err := v.precheck(h)
	if err != nil {
		return IngressRequest{}, err
	}
	key, ts, version, provided, now := checked.key, checked.ts, checked.version, checked.mac, checked.now

	// The body hash is computed over the received bytes, not taken from a header:
	// a caller-supplied hash would authenticate nothing.
	sum := sha256.Sum256(body)
	bodyHash := hex.EncodeToString(sum[:])

	canonical := CanonicalString(CanonicalInput{
		Version:      version,
		KeyID:        h.KeyID,
		Timestamp:    h.Timestamp,
		Nonce:        h.Nonce,
		DeliveryID:   h.DeliveryID,
		EnvelopeFrom: h.EnvelopeFrom,
		EnvelopeTo:   h.EnvelopeTo,
		BodyHash:     bodyHash,
	})
	expected := sign(canonical, key.Secret)
	// Constant-time comparison: an early-exit byte compare leaks how much of a
	// guessed signature was correct, which is enough to forge one byte at a time.
	if !hmac.Equal(expected, provided) {
		return IngressRequest{}, ports.Unauthorizedf("ingress signature mismatch")
	}

	recipient, sender, err := decodeEnvelope(h.EnvelopeFrom, h.EnvelopeTo)
	if err != nil {
		return IngressRequest{}, err
	}

	if err := v.claimNonce(h.Nonce, now, h.DeliveryID, bodyHash); err != nil {
		return IngressRequest{}, err
	}

	return IngressRequest{
		Envelope: Envelope{
			KeyID:      h.KeyID,
			Timestamp:  ts,
			Nonce:      h.Nonce,
			DeliveryID: h.DeliveryID,
			From:       h.EnvelopeFrom,
			To:         h.EnvelopeTo,
			BodyHash:   bodyHash,
		},
		Recipient: recipient,
		Sender:    sender,
		RawBody:   body,
	}, nil
}

// Precheck applies the header-only half of Verify, so a delivery that cannot verify is refused before
// its body is read.
//
// The body has to be buffered before its hash can be checked, which means an unauthenticated caller
// could otherwise make the ingress read up to the body bound per request just by sending garbage. Every
// check here is one Verify performs anyway — a request that passes still goes through the full
// verification, and a request that fails gets the refusal it would have got after the read.
//
// authenticated reports that the headers carried a content digest and the signature verified over it,
// so the request was sent by a holder of the key: it is the only property an outside caller cannot
// produce, which is why the ingress guard keys on it rather than on the source address.
func (v *Verifier) Precheck(h Headers) (authenticated bool, err error) {
	checked, err := v.precheck(h)
	if err != nil {
		return false, err
	}
	return checked.authenticated, nil
}

// prechecked is what the header-only checks established, so Verify does not redo them.
type prechecked struct {
	key     SigningKey
	ts      time.Time
	now     time.Time
	version string
	mac     []byte
	// authenticated is set when the signature verified over a stated content digest.
	authenticated bool
}

func (v *Verifier) precheck(h Headers) (prechecked, error) {
	if h.KeyID == "" || h.Timestamp == "" || h.Nonce == "" || h.DeliveryID == "" ||
		h.EnvelopeTo == "" || h.Signature == "" {
		return prechecked{}, ports.Unauthorizedf("missing required ingress signature headers")
	}
	if len(h.Nonce) > 128 || len(h.DeliveryID) > 256 ||
		len(h.EnvelopeFrom) > maxEnvelopeLen || len(h.EnvelopeTo) > maxEnvelopeLen {
		return prechecked{}, ports.Unauthorizedf("ingress header exceeds length bound")
	}

	key, ok := v.lookup(h.KeyID)
	if !ok {
		return prechecked{}, ports.Unauthorizedf("unknown ingress key")
	}

	ts, err := parseTimestampMs(h.Timestamp)
	if err != nil {
		return prechecked{}, err
	}
	now := v.now()
	if skew := now.Sub(ts); skew > MaxClockSkew || skew < -MaxClockSkew {
		return prechecked{}, ports.Unauthorizedf("ingress signature timestamp outside the allowed window")
	}

	version, provided, err := parseSignature(h.Signature)
	if err != nil {
		return prechecked{}, err
	}
	checked := prechecked{key: key, ts: ts, now: now, version: version, mac: provided}
	if h.ContentSHA256 == "" {
		return checked, nil
	}
	digest, err := hex.DecodeString(h.ContentSHA256)
	if err != nil || len(digest) != sha256.Size {
		return prechecked{}, ports.Unauthorizedf("ingress content digest invalid")
	}
	expected := sign(CanonicalString(CanonicalInput{
		Version: version, KeyID: h.KeyID, Timestamp: h.Timestamp, Nonce: h.Nonce, DeliveryID: h.DeliveryID,
		EnvelopeFrom: h.EnvelopeFrom, EnvelopeTo: h.EnvelopeTo, BodyHash: h.ContentSHA256,
	}), key.Secret)
	if !hmac.Equal(expected, provided) {
		return prechecked{}, ports.Unauthorizedf("ingress signature mismatch")
	}
	// A signed header set is only worth a body read once. Captured and replayed, it would still verify
	// here, so a nonce Verify has already claimed is refused now, as Verify would refuse it after the read.
	v.mu.Lock()
	_, replayed := v.nonces[h.Nonce]
	v.mu.Unlock()
	if replayed {
		return prechecked{}, ports.Conflictf("ingress nonce replayed")
	}
	checked.authenticated = true
	return checked, nil
}

// BodyHashHex returns the SHA-256 hex digest of a body, the value the canonical
// string carries. Exported so callers that need the same digest (the dedup-key
// derivation, the receipt digest) do not recompute it with a second implementation.
func BodyHashHex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// CanonicalInput is the subset of a delivery that the signature covers.
type CanonicalInput struct {
	// Version is the signature version line. It is the parsed value from the
	// signature header, not a constant: a MAC that always covered "v2" would not
	// distinguish two protocol versions sharing the same input shape.
	Version      string
	KeyID        string
	Timestamp    string
	Nonce        string
	DeliveryID   string
	EnvelopeFrom string
	EnvelopeTo   string
	BodyHash     string
}

// CanonicalString builds the exact bytes the signature covers (§9.5): ten lines
// joined by a single LF with no trailing newline. Method and path are fixed, so a
// signature is bound to this endpoint. Envelope values arrive already
// percent-encoded from the sender and are included verbatim — re-encoding them
// here would silently accept a value that differs from what was signed.
func CanonicalString(in CanonicalInput) string {
	version := in.Version
	if version == "" {
		version = SignatureVersion
	}
	return strings.Join([]string{
		version,
		"POST",
		CanonicalPath,
		in.KeyID,
		in.Timestamp,
		in.Nonce,
		in.DeliveryID,
		in.EnvelopeFrom,
		in.EnvelopeTo,
		strings.ToLower(in.BodyHash),
	}, "\n")
}

// RFC3986Encode percent-encodes a value the way the ingress sender must, so
// callers (and tests) can produce a canonical envelope value without duplicating
// the escaping rules. Unreserved characters pass through; everything else becomes
// uppercase %HH; space is never '+'.
func RFC3986Encode(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.~"
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if strings.IndexByte(unreserved, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		const hexDigits = "0123456789ABCDEF"
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

// SignCanonical signs a canonical input with the ingress secret and returns the
// full header value (`v2=<base64url>`). It is exported so the golden fixtures that
// bind the Cloudflare Worker and the Go gateway to the same bytes (§9.5) can be
// generated and verified from either side rather than re-implementing the
// canonical form.
func SignCanonical(secret []byte, in CanonicalInput) string {
	return SignatureVersion + "=" + base64.RawURLEncoding.EncodeToString(sign(CanonicalString(in), secret))
}

func sign(canonical string, secret []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(canonical))
	return mac.Sum(nil)
}

// parseSignature reads the `v2=<base64url>` signature value. A different version
// prefix is refused rather than tolerated: accepting v1 here would bypass the v2
// millisecond window.
func parseSignature(value string) (version string, mac []byte, err error) {
	prefix, encoded, found := strings.Cut(value, "=")
	if !found || prefix != SignatureVersion || encoded == "" {
		return "", nil, ports.Unauthorizedf("ingress signature format invalid")
	}
	raw, decodeErr := base64.RawURLEncoding.DecodeString(encoded)
	if decodeErr != nil {
		return "", nil, ports.Unauthorizedf("ingress signature encoding invalid")
	}
	if len(raw) != sha256.Size {
		return "", nil, ports.Unauthorizedf("ingress signature length invalid")
	}
	return prefix, raw, nil
}

// parseTimestampMs accepts only a canonical decimal millisecond integer. It
// refuses leading '+', surrounding whitespace, a fraction and a value with a
// unit suffix, so "1700000000" (seconds) cannot be silently reinterpreted.
func parseTimestampMs(value string) (time.Time, error) {
	if value == "" || strings.ContainsAny(value, "+-.eE \t") {
		return time.Time{}, ports.Unauthorizedf("ingress timestamp is not a millisecond integer")
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return time.Time{}, ports.Unauthorizedf("ingress timestamp is not a millisecond integer")
		}
	}
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, ports.Unauthorizedf("ingress timestamp is out of range")
	}
	// A millisecond value that would be a plausible second value is a units
	// mistake, not a timestamp near the epoch.
	if ms < 1_000_000_000_000 {
		return time.Time{}, ports.Unauthorizedf("ingress timestamp is not in milliseconds")
	}
	return time.UnixMilli(ms), nil
}

// decodeEnvelope percent-decodes the signed envelope values and normalizes them.
// The local part keeps its case semantics, the domain is lowercased, and a
// control character or a malformed escape is refused: an envelope that decodes
// differently for two readers is an ambiguity an attacker can exploit.
func decodeEnvelope(from, to string) (recipient, sender string, err error) {
	recipient, err = decodeAddress(to)
	if err != nil {
		return "", "", err
	}
	if recipient == "" {
		return "", "", ports.Unauthorizedf("ingress envelope recipient is empty")
	}
	if from != "" {
		sender, err = decodeAddress(from)
		if err != nil {
			return "", "", err
		}
	}
	return recipient, sender, nil
}

func decodeAddress(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return "", ports.Unauthorizedf("ingress envelope encoding invalid")
	}
	for i := 0; i < len(decoded); i++ {
		if decoded[i] < 0x20 || decoded[i] == 0x7f {
			return "", ports.Unauthorizedf("ingress envelope contains a control character")
		}
	}
	// A second decode that changes the value means the sender double-encoded, and
	// which reading is intended is not knowable. Refuse rather than guess.
	if again, err := url.PathUnescape(decoded); err == nil && again != decoded && strings.ContainsAny(decoded, "%") {
		return "", ports.Unauthorizedf("ingress envelope has ambiguous double encoding")
	}
	local, domain, found := strings.Cut(decoded, "@")
	if !found {
		return "", ports.Unauthorizedf("ingress envelope is not an address")
	}
	local = strings.TrimSpace(local)
	domain = strings.ToLower(strings.TrimSpace(domain))
	if local == "" || domain == "" || strings.ContainsAny(local, " \t<>") {
		return "", ports.Unauthorizedf("ingress envelope address is malformed")
	}
	return local + "@" + domain, nil
}

// claimNonce records a nonce and rejects a replay. It also pins the first body
// hash seen for a delivery id so the same id with different content is refused.
// The window is the skew window plus a margin: past that a nonce could not be
// inside its timestamp window anyway, so its record is redundant.
func (v *Verifier) claimNonce(nonce string, now time.Time, deliveryID, bodyHash string) error {
	if decoded, err := base64.RawURLEncoding.DecodeString(nonce); err != nil || len(decoded) < MinNonceBytes {
		return ports.Unauthorizedf("ingress nonce is not at least %d bytes of base64url", MinNonceBytes)
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	nowMs := now.UnixMilli()
	cutoff := nowMs - MaxNonceAge.Milliseconds()
	for seen, at := range v.nonces {
		if at < cutoff {
			delete(v.nonces, seen)
		}
	}
	// The delivery pins are bounded by the same window. An entry that is never
	// pruned would make this map grow by one per verified request, which is the
	// shape of an unbounded counter rather than a replay guard.
	for id, pin := range v.deliveries {
		if pin.seenAtMs < cutoff {
			delete(v.deliveries, id)
		}
	}
	if _, replayed := v.nonces[nonce]; replayed {
		return ports.Conflictf("ingress nonce replayed")
	}
	// The first body hash for a delivery id wins. A retry of the same delivery
	// legitimately re-signs with a fresh nonce and must hash identically; different
	// bytes under the same id is an integrity conflict.
	if pin, ok := v.deliveries[deliveryID]; ok && pin.bodyHash != bodyHash {
		return ports.Conflictf("ingress delivery id reused with different content")
	}
	v.nonces[nonce] = nowMs
	v.deliveries[deliveryID] = deliveryPin{bodyHash: bodyHash, seenAtMs: nowMs}
	return nil
}

func (v *Verifier) lookup(keyID string) (SigningKey, bool) {
	if v.keys == nil {
		return SigningKey{}, false
	}
	return v.keys.LookupKey(keyID)
}
