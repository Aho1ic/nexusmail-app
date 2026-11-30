// Package controltoken defines the bearer credential the Control plane issues and the Gateway
// data plane accepts (T57, DEC-28).
//
// The format lives here rather than in either service because two services now read it: Control
// mints the token after a Sign in with Apple, and the Gateway verifies the same token to learn
// which official account a request belongs to. A format defined twice would drift, and the
// failure mode of a drift is that every paid request is refused — or, worse, that one side
// starts accepting tokens the other never signed.
//
// The signature is Ed25519, and the asymmetry is the point. An earlier version used one shared
// HMAC key on both planes, which meant the Gateway — the process that faces the internet and
// parses untrusted mail — held a key able to *mint* a credential for any account, and Control
// accepted those credentials for account deletion and purchases. Now only Control holds the
// private key; the Gateway holds the public key, which can verify a token and cannot produce one.
//
// It is a signature over a base64url payload rather than a JWS, deliberately. A JWS invites a
// service to trust the claims because the signature checks out, which is exactly the mistake worth
// avoiding here: Control remains the only authority on whether an account is still active, and a
// verified token proves *who* the caller is, never that they may still act.
//
// The Gateway therefore treats a valid token as an identity and nothing more: the entitlement
// state (including whether a subscription is active) comes from Control, not from a claim
// embedded in a credential a client holds for minutes at a time.
package controltoken

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Errors a caller maps onto its own vocabulary. They are distinct rather than one opaque
// failure because the difference between "malformed" and "expired" is what tells an operator
// whether a key is wrong or a clock is.
var (
	ErrMalformed      = errors.New("control token is malformed")
	ErrBadSignature   = errors.New("control token signature does not verify")
	ErrExpired        = errors.New("control token has expired")
	ErrMissingSubject = errors.New("control token carries no subject")
	// ErrInvalidKey covers a key of the wrong type or size, at configuration or at use.
	ErrInvalidKey = errors.New("control token key is not a valid Ed25519 key")
)

// AccessTokenTTL is how long an access token Control mints stays valid. It is defined here because the Gateway
// reasons about it too: a token is at most this old, so one that expires less than this long after the Gateway
// started was minted before it started (review round 3, S02).
const AccessTokenTTL = 10 * time.Minute

// Claims is what a token asserts. Only the fields the Gateway needs are modelled: a verifier
// that parsed every field Control writes would depend on details it does not use, and a future
// added claim would then look like a compatibility risk rather than an addition.
type Claims struct {
	// Subject is the official account id, i.e. the owner the request acts as.
	Subject string `json:"sub"`
	// Issuer is checked when non-empty so a token minted by another deployment cannot be
	// presented to this one.
	Issuer string `json:"iss"`
	// ExpiresAt is the absolute expiry. Access tokens are short-lived (Control uses ten
	// minutes), which bounds how long a locally-verified token can outlive a revoked account:
	// see the note on Verify.
	ExpiresAt int64 `json:"exp"`
	// Session is the refresh lineage the token was minted for, or "" for a token minted before sessions were
	// named. It identifies, it does not authorize: Control still decides whether the session is live, and the
	// Gateway uses it only to end what a revoked session registered (its Live Activities and sockets) and to
	// refuse a session Control has told it was revoked.
	Session string `json:"sid,omitempty"`
}

// issuer is the value Control writes into the iss claim.
const issuer = "nexusmail-control"

// Sign produces a token for the given subject. It is used by Control when issuing a session
// credential, and by tests that need a token the Gateway will accept. Only the holder of the
// private key can call it, which is Control alone.
func Sign(key ed25519.PrivateKey, subject string, now time.Time, ttl time.Duration) (string, error) {
	return SignSession(key, subject, "", now, ttl)
}

// SignSession produces a token for a subject's session (its refresh lineage). Control mints every access token
// this way, so a token can be tied back to the device that holds it and refused once that device is revoked.
func SignSession(key ed25519.PrivateKey, subject, session string, now time.Time, ttl time.Duration) (string, error) {
	if len(key) != ed25519.PrivateKeySize {
		return "", ErrInvalidKey
	}
	if subject == "" {
		return "", ErrMissingSubject
	}
	payload, err := json.Marshal(Claims{
		Subject:   subject,
		Issuer:    issuer,
		ExpiresAt: now.Add(ttl).Unix(),
		Session:   session,
	})
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	return encoded + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(encoded))), nil
}

// Verify checks a presented token and returns what it asserts.
//
// It answers "is this a token this deployment issued, for a subject, still inside its clock".
// It deliberately does *not* answer "may this account act": account state (deletion, suspension,
// subscription) is Control's to decide, and a Gateway that inferred it from a bearer credential
// would keep serving a deleted account for the token's remaining lifetime. Until the Gateway
// consults Control for that state, a revoked account's token is accepted here for at most the
// token's TTL — which is why the TTL is minutes, and why this limitation is stated rather than
// left for a reader to discover.
func Verify(key ed25519.PublicKey, presented string, now time.Time) (Claims, error) {
	if len(key) != ed25519.PublicKeySize {
		return Claims{}, ErrInvalidKey
	}
	encoded, provided, ok := cut(presented)
	if !ok {
		return Claims{}, ErrMalformed
	}
	signature, err := base64.RawURLEncoding.DecodeString(provided)
	if err != nil || len(signature) != ed25519.SignatureSize {
		// A signature of the wrong shape cannot verify; reporting it as a bad signature rather than
		// as malformed keeps a token signed under the retired HMAC format from reading as a parse bug.
		return Claims{}, ErrBadSignature
	}
	// The signature is checked before the payload is decoded, so nothing about an unverified
	// payload is ever interpreted.
	if !ed25519.Verify(key, []byte(encoded), signature) {
		return Claims{}, ErrBadSignature
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var claims Claims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return Claims{}, ErrMalformed
	}
	if claims.Subject == "" {
		return Claims{}, ErrMissingSubject
	}
	// An issuer mismatch is refused only when the token states one: the field is part of the
	// format, and refusing an absent value would make a token without one unusable rather than
	// merely unverifiable.
	if claims.Issuer != "" && claims.Issuer != issuer {
		return Claims{}, ErrMalformed
	}
	if claims.ExpiresAt == 0 || !now.Before(time.Unix(claims.ExpiresAt, 0)) {
		// An expiry exactly at now is expired: the boundary is not a grace period.
		return Claims{}, ErrExpired
	}
	return claims, nil
}

// ParsePrivateKey reads Control's signing key from configuration.
//
// Two encodings are accepted because operators produce keys two ways: a PKCS#8 PEM block, which is what
// `openssl genpkey -algorithm ed25519` writes, and the base64 of the 32-byte seed, which is what
// `control -new-access-token-key` prints. Anything else is refused rather than guessed at.
func ParsePrivateKey(value string) (ed25519.PrivateKey, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, ErrInvalidKey
	}
	if block, _ := pem.Decode([]byte(value)); block != nil {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidKey, err)
		}
		key, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: the PEM block holds a %T, not an Ed25519 key", ErrInvalidKey, parsed)
		}
		return key, nil
	}
	seed, err := decodeBase64(value)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%w: want a PKCS#8 PEM block or the base64 of a %d-byte seed", ErrInvalidKey, ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// ParsePublicKey reads the Gateway's verification key from configuration: a PKIX PEM block, or the
// base64 of the 32 raw key bytes.
func ParsePublicKey(value string) (ed25519.PublicKey, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, ErrInvalidKey
	}
	if block, _ := pem.Decode([]byte(value)); block != nil {
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidKey, err)
		}
		key, ok := parsed.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("%w: the PEM block holds a %T, not an Ed25519 key", ErrInvalidKey, parsed)
		}
		return key, nil
	}
	raw, err := decodeBase64(value)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: want a PKIX PEM block or the base64 of a %d-byte public key", ErrInvalidKey, ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// EncodePrivateKey renders a signing key in the base64 seed form ParsePrivateKey accepts.
func EncodePrivateKey(key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.Seed())
}

// EncodePublicKey renders a verification key in the base64 form ParsePublicKey accepts. A public key is
// not a secret, so this is also what an operator copies from Control's configuration check into the
// Gateway's configuration.
func EncodePublicKey(key ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key)
}

// decodeBase64 accepts the standard and URL alphabets, padded or not, so a key copied from any of the
// usual tools is read the same way.
func decodeBase64(value string) ([]byte, error) {
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if decoded, err := encoding.DecodeString(value); err == nil {
			return decoded, nil
		}
	}
	return nil, errors.New("not base64")
}

// cut splits a presented token into its payload and signature segments.
func cut(presented string) (string, string, bool) {
	for i := 0; i < len(presented); i++ {
		if presented[i] != '.' {
			continue
		}
		encoded, provided := presented[:i], presented[i+1:]
		if encoded == "" || provided == "" {
			return "", "", false
		}
		return encoded, provided, true
	}
	return "", "", false
}
