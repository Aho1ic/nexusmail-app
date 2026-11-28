package tempmail

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"nexusmail/internal/ports"
)

// DedupKeyLen is the length of a derived content-dedup key in hex characters.
const DedupKeyLen = 64

// DeriveDedupKey derives the content-dedup key for an inbound delivery from a key
// that is deliberately *not* the transport signing key (§9.5: 去重派生密钥与传输签名密钥
// 分离). The separation matters because the two have different lifetimes and different
// blast radii: rotating an ingress signing key must not change the dedup key of a
// message already sitting in the spool, and a leaked dedup key must not yield the
// ability to sign deliveries.
//
// The derived value binds the recipient and the raw-body digest, so the same body
// arriving for two recipients produces two keys and a recipient cannot be substituted
// into another's receipt. It is scoped by the mailbox id, so the same body across
// different mailboxes is never treated as one message.
func DeriveDedupKey(dedupSecret []byte, mailboxID int64, recipient string, bodyDigest string) (string, error) {
	if len(dedupSecret) < 32 {
		return "", ports.Unavailablef("dedup key derivation is not configured")
	}
	if mailboxID <= 0 {
		return "", ports.Invalidf("dedup key requires a mailbox id")
	}
	if bodyDigest == "" {
		return "", ports.Invalidf("dedup key requires a body digest")
	}

	mac := hmac.New(sha256.New, dedupSecret)
	// A domain-separated prefix keeps this derivation from ever colliding with
	// another HMAC the same secret is used for.
	mac.Write([]byte("nexusmail-inbound-dedup-v1\x00"))
	writeDedupField(mac, recipient)
	writeDedupField(mac, bodyDigest)
	writeDedupField(mac, itoa64(mailboxID))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// writeDedupField length-prefixes a field so concatenation cannot be ambiguous: a
// recipient ending where a digest begins must not produce the same input as a
// different split of the same bytes.
func writeDedupField(mac interface{ Write([]byte) (int, error) }, field string) {
	var length [4]byte
	n := len(field)
	length[0] = byte(n >> 24)
	length[1] = byte(n >> 16)
	length[2] = byte(n >> 8)
	length[3] = byte(n)
	_, _ = mac.Write(length[:])
	_, _ = mac.Write([]byte(field))
}

// itoa64 renders a non-negative int64 in decimal without pulling in strconv at the
// call site; the value is small and the result is only used as a hash input.
func itoa64(value int64) string {
	if value == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	return string(buf[i:])
}

// NormalizeRecipient lowercases the domain of a recipient address and trims the
// local part, matching the routing lookup so a dedup key is computed over the same
// normalized form the mailbox was resolved by.
func NormalizeRecipient(address string) string {
	local, domain, found := strings.Cut(strings.TrimSpace(address), "@")
	if !found {
		return strings.ToLower(strings.TrimSpace(address))
	}
	return strings.TrimSpace(local) + "@" + strings.ToLower(strings.TrimSpace(domain))
}
