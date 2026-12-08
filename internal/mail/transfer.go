package mail

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime/quotedprintable"
	"strings"
)

// DecodeTransferEncoding undoes a MIME part's Content-Transfer-Encoding. A part
// fetched by its section number (BODY[1.2]) arrives exactly as it sits in the
// message, still encoded; cached as it came, a base64 PDF downloaded as base64
// text under a PDF type, and every later download served the same broken file
// (2026-12-01 R14).
//
// 7bit, 8bit, binary and an absent encoding are the bytes themselves. An
// encoding this does not know is refused rather than passed through, so the
// caller does not cache bytes it cannot vouch for.
func DecodeTransferEncoding(encoding string, body []byte) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "7bit", "8bit", "binary":
		return body, nil
	case "base64":
		// The decoder skips CR and LF but not other whitespace, which some senders
		// leave at line ends.
		compact := bytes.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, body)
		decoded := make([]byte, base64.StdEncoding.DecodedLen(len(compact)))
		n, err := base64.StdEncoding.Decode(decoded, compact)
		if err != nil {
			return nil, fmt.Errorf("decode base64 part: %w", err)
		}
		return decoded[:n], nil
	case "quoted-printable":
		decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body)))
		if err != nil {
			return nil, fmt.Errorf("decode quoted-printable part: %w", err)
		}
		return decoded, nil
	default:
		return nil, fmt.Errorf("unsupported content-transfer-encoding %q", encoding)
	}
}
