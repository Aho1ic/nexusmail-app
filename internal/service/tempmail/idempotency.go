package tempmail

import (
	"strings"
	"time"
	"unicode"

	"nexusmail/internal/ports"
)

// UTCDay returns the UTC calendar day (YYYY-MM-DD) for a millisecond timestamp.
// The free-quota boundary is always UTC regardless of the display timezone, so a
// client in any zone shares one daily allowance (§0.1, §9).
func UTCDay(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02")
}

const maxIdempotencyKeyLen = 200

// NormalizeIdempotencyKey trims and validates a client-supplied key. An empty key
// means "no idempotency" and is returned as empty; a non-empty key must be bounded
// and printable so it cannot smuggle control characters into storage.
func NormalizeIdempotencyKey(key string) (string, error) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxIdempotencyKeyLen {
		return "", ports.Invalidf("idempotency key must be at most %d bytes", maxIdempotencyKeyLen)
	}
	for _, r := range trimmed {
		if !unicode.IsPrint(r) {
			return "", ports.Invalidf("idempotency key must be printable")
		}
	}
	return trimmed, nil
}
