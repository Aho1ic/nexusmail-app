package mail

import (
	"bytes"
	"net/mail"
	"strings"
	"testing"
)

func TestListAndOpenAttachments(t *testing.T) {
	raw, err := Compose(Outgoing{
		From:     mail.Address{Address: "sender@example.com"},
		To:       []mail.Address{{Address: "recipient@example.com"}},
		Subject:  "Test with attachments",
		BodyText: "See the two files attached.",
		Attachments: []OutgoingAttachment{
			{
				Filename:    "document.txt",
				ContentType: "text/plain",
				Data:        strings.NewReader("Hello document text content"),
			},
			{
				Filename:    "image.bin",
				ContentType: "application/octet-stream",
				Data:        bytes.NewReader([]byte{0xDE, 0xAD, 0xBE, 0xEF}),
			},
		},
	})
	if err != nil {
		t.Fatalf("Compose: %v", err)
	}

	attachments, err := ListAttachments(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ListAttachments: %v", err)
	}
	if len(attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %d", len(attachments))
	}

	if attachments[0].Filename != "document.txt" || attachments[0].Index != 0 {
		t.Errorf("att 0 unexpected: %+v", attachments[0])
	}
	if attachments[1].Filename != "image.bin" || attachments[1].Index != 1 {
		t.Errorf("att 1 unexpected: %+v", attachments[1])
	}

	// Open index 0
	hdr0, data0, err := OpenAttachment(bytes.NewReader(raw), 0)
	if err != nil {
		t.Fatalf("OpenAttachment(0): %v", err)
	}
	if string(data0) != "Hello document text content" || hdr0.Filename != "document.txt" {
		t.Errorf("data0 unexpected: %q, hdr: %+v", string(data0), hdr0)
	}

	// Open index 1
	hdr1, data1, err := OpenAttachment(bytes.NewReader(raw), 1)
	if err != nil {
		t.Fatalf("OpenAttachment(1): %v", err)
	}
	if !bytes.Equal(data1, []byte{0xDE, 0xAD, 0xBE, 0xEF}) || hdr1.Filename != "image.bin" {
		t.Errorf("data1 unexpected: %v, hdr: %+v", data1, hdr1)
	}

	// Open non-existent index 2
	_, _, err = OpenAttachment(bytes.NewReader(raw), 2)
	if err == nil {
		t.Fatal("expected error opening index 2")
	}
}

// TestAttachmentsAreReadWholePastTheBodyPartCeiling pins the attachment readers to
// the message ceiling. They borrowed maxParsedPartBytes, the 4 MiB bound on a text
// body part, and applied it as a silent cut: a 6 MiB attachment was listed at
// 4 MiB + 1 byte and downloaded truncated, with nothing to tell the user the file
// was broken.
func TestAttachmentsAreReadWholePastTheBodyPartCeiling(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), (6<<20)/16)
	raw, err := Compose(Outgoing{
		From:        mail.Address{Address: "sender@example.com"},
		To:          []mail.Address{{Address: "recipient@example.com"}},
		Subject:     "big attachment",
		BodyText:    "see attached",
		Attachments: []OutgoingAttachment{{Filename: "big.bin", ContentType: "application/octet-stream", Data: bytes.NewReader(payload)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := ListAttachments(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].SizeBytes != int64(len(payload)) {
		t.Fatalf("listed %+v, want one attachment of %d bytes", listed, len(payload))
	}
	hdr, data, err := OpenAttachment(bytes.NewReader(raw), listed[0].Index)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, payload) || hdr.SizeBytes != int64(len(payload)) {
		t.Fatalf("OpenAttachment returned %d bytes (header says %d), want the whole %d", len(data), hdr.SizeBytes, len(payload))
	}
	bodies, err := AttachmentBodies(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 1 || !bytes.Equal(bodies[0], payload) {
		t.Fatalf("AttachmentBodies returned %d bodies, want the one %d-byte attachment", len(bodies), len(payload))
	}
}

// TestAttachmentIndexesAgreeAcrossAnUndecodablePart pins the three walks to one
// numbering. ListAttachments left an attachment it could not decode out of the
// count and OpenAttachment counted it, so behind one broken part every download
// was off by one: the first listed file answered with the broken part's error and
// the second listed file served the first. AttachmentBodies also counted body
// parts and ignored the depth ceiling, so its order drifted on any real message.
func TestAttachmentIndexesAgreeAcrossAnUndecodablePart(t *testing.T) {
	raw := []byte("From: a@example.com\r\nTo: b@example.com\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=XX\r\n\r\n" +
		"--XX\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--XX\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"a.bin\"\r\nContent-Transfer-Encoding: base64\r\n\r\n!!!!not base64!!!!\r\n" +
		"--XX\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=\"b.txt\"\r\n\r\nBBBB\r\n" +
		"--XX\r\nContent-Type: multipart/alternative; boundary=YY\r\n\r\n" +
		"--YY\r\nContent-Type: text/plain\r\n\r\nnested text\r\n" +
		"--YY\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=\"c.txt\"\r\n\r\nCCCC\r\n" +
		"--YY--\r\n" +
		"--XX\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=\"d.txt\"\r\n\r\nDDDD\r\n" +
		"--XX--\r\n")
	want := map[string]string{"b.txt": "BBBB", "c.txt": "CCCC", "d.txt": "DDDD"}
	listed, err := ListAttachments(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != len(want) {
		t.Fatalf("listed %+v, want the three decodable attachments", listed)
	}
	bodies, err := AttachmentBodies(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(bodies) != len(listed) {
		t.Fatalf("AttachmentBodies returned %d bodies for %d listed attachments", len(bodies), len(listed))
	}
	for position, item := range listed {
		hdr, data, err := OpenAttachment(bytes.NewReader(raw), item.Index)
		if err != nil {
			t.Errorf("listed %q at index %d failed to open: %v", item.Filename, item.Index, err)
			continue
		}
		if hdr.Filename != item.Filename || string(data) != want[item.Filename] {
			t.Errorf("listed %q at index %d opened %q with %q", item.Filename, item.Index, hdr.Filename, data)
		}
		if string(bodies[position]) != want[item.Filename] {
			t.Errorf("listed %q is body %d, which holds %q", item.Filename, position, bodies[position])
		}
	}
}
