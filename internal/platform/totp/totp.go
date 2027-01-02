// Package totp makes and checks the codes of an authenticator app.
package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// hmacSHA1 is the MAC HOTP is defined with.
//
// SHA-1 is not chosen here for security; it is what RFC 4226 specifies, and a TOTP implementation that
// substituted another hash would produce codes no authenticator app would accept. The construction's
// security rests on the shared secret, not on the hash's collision resistance.
func hmacSHA1(key, message []byte) []byte {
	mac := hmac.New(sha1.New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

// TOTP is a time-based one-time password verifier (RFC 6238).
type TOTP struct {
	// Period is the code lifetime; 30 seconds is the standard.
	Period time.Duration
	// Digits is the code length.
	Digits int
	// Skew is how many periods either side are accepted, for clock drift. It is deliberately small: a
	// large window is a large replay window.
	Skew int
}

// Default returns the standard parameters with one period of skew.
func Default() TOTP { return TOTP{Period: 30 * time.Second, Digits: 6, Skew: 1} }

// NewSecret mints a base32 secret.
func NewSecret() (string, error) {
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf), nil
}

// Code computes the code for a secret at an instant.
func (t TOTP) Code(secret string, at time.Time) (string, error) {
	counter := at.Unix() / int64(t.Period.Seconds())
	return t.codeForCounter(secret, counter)
}

// codeForCounter is the HOTP construction with a counter.
func (t TOTP) codeForCounter(secret string, counter int64) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		return "", fmt.Errorf("the TOTP secret is not base32: %w", err)
	}
	// The counter is eight big-endian bytes, which is what RFC 4226 specifies.
	var buffer [8]byte
	for i := 7; i >= 0; i-- {
		buffer[i] = byte(counter)
		counter >>= 8
	}
	mac := hmacSHA1(key, buffer[:])
	offset := mac[len(mac)-1] & 0x0f
	value := (uint32(mac[offset])&0x7f)<<24 |
		uint32(mac[offset+1])<<16 |
		uint32(mac[offset+2])<<8 |
		uint32(mac[offset+3])
	modulo := uint32(1)
	for range t.Digits {
		modulo *= 10
	}
	return fmt.Sprintf("%0*d", t.Digits, value%modulo), nil
}

// Verify checks a code and, on success, returns the counter it matched.
//
// The counter is returned so the caller can record it: a code is valid for its whole period, so without
// recording the counter a code observed by an attacker works for the rest of the window. That is the
// replay the callers refuse.
func (t TOTP) Verify(secret, code string, at time.Time) (counter int64, ok bool, err error) {
	if len(code) != t.Digits {
		return 0, false, nil
	}
	base := at.Unix() / int64(t.Period.Seconds())
	for delta := -t.Skew; delta <= t.Skew; delta++ {
		candidate := base + int64(delta)
		expected, err := t.codeForCounter(secret, candidate)
		if err != nil {
			return 0, false, err
		}
		if subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return candidate, true, nil
		}
	}
	return 0, false, nil
}

// URL is the otpauth address of a secret, which an authenticator app reads from a QR code. account tells one entry from
// another in its list. The spaces are written %20: some authenticators show a plus sign as it is.
func (t TOTP) URL(secret, issuer, account string) string {
	issuer = url.PathEscape(issuer)
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=%d&period=%d",
		issuer, url.PathEscape(account), secret, issuer, t.Digits, int64(t.Period.Seconds()))
}
