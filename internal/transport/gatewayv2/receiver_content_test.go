package gatewayv2

import (
	"errors"
	"testing"

	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
)

// TestDecodedContentCountsAttachments: §9.1's per-message content budget covers text, HTML and
// attachments, and one attachment is bounded on its own.
func TestDecodedContentCountsAttachments(t *testing.T) {
	parsed := nexusmail.Parsed{DecodedBytes: 1000}
	attachments := []nexusmail.AttachmentHeader{{SizeBytes: 400}, {SizeBytes: 500}}
	total, err := checkDecodedContent(parsed, attachments, 2000, 600)
	if err != nil || total != 1900 {
		t.Fatalf("total = %d, err = %v; want 1900", total, err)
	}
	if _, err := checkDecodedContent(parsed, attachments, 2000, 450); !errors.Is(err, ports.ErrTooLarge) {
		t.Errorf("an attachment over its ceiling: err = %v", err)
	}
	if _, err := checkDecodedContent(parsed, attachments, 1800, 600); !errors.Is(err, ports.ErrTooLarge) {
		t.Errorf("content over the message budget: err = %v", err)
	}
	many := make([]nexusmail.AttachmentHeader, maxAttachmentsPerMessage+1)
	if _, err := checkDecodedContent(parsed, many, 1<<30, 1<<30); !errors.Is(err, ports.ErrTooLarge) {
		t.Errorf("too many attachments: err = %v", err)
	}
}
