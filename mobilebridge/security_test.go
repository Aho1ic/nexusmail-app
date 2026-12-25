package mobilebridge

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"nexusmail/internal/mail"
)

func parsedFixture(t *testing.T, raw []byte) (ParsedMessage, mail.MessageSecurity, []AttachmentInfo) {
	t.Helper()
	encoded, err := ParseReaderMIMEJSON(raw, 7)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	var security mail.MessageSecurity
	if err := json.Unmarshal([]byte(parsed.SecurityJSON), &security); err != nil {
		t.Fatalf("SecurityJSON = %q: %v", parsed.SecurityJSON, err)
	}
	var attachments []AttachmentInfo
	if err := json.Unmarshal([]byte(parsed.AttachmentsJSON), &attachments); err != nil {
		t.Fatal(err)
	}
	return parsed, security, attachments
}

// The attachment list and the file saved for a number must both be read from inside the signature.
func TestASignedMessageOpensAsTheMessageInside(t *testing.T) {
	for _, name := range []string{"detached-rsa.eml", "opaque-stream.eml"} {
		raw, err := os.ReadFile(filepath.Join("..", "internal", "mail", "testdata", "smime", name))
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.ReplaceAll(raw, []byte("\n"), []byte("\r\n"))
		parsed, security, attachments := parsedFixture(t, raw)
		if parsed.Text != "お振込を受け付けました。" || parsed.From != "info@bank.example" {
			t.Fatalf("%s: text = %q, from = %q", name, parsed.Text, parsed.From)
		}
		if security.Signature == nil || security.Signature.Status != mail.SignatureIntact || !security.Signature.FromMatches {
			t.Fatalf("%s: signature = %+v", name, security.Signature)
		}
		if len(attachments) != 1 || attachments[0].Filename != "receipt.txt" {
			t.Fatalf("%s: attachments = %+v", name, attachments)
		}
		path := filepath.Join(t.TempDir(), "saved")
		if _, err := SaveAttachmentFromMIME(raw, int64(attachments[0].Index), path); err != nil {
			t.Fatal(err)
		}
		if saved, _ := os.ReadFile(path); string(saved) != "receipt 42" {
			t.Fatalf("%s: saved %q", name, saved)
		}
	}
}

func TestAnEncryptedMessageKeepsItsFile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "internal", "mail", "testdata", "smime", "encrypted.eml"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, security, attachments := parsedFixture(t, raw)
	if security.Encrypted != mail.EncryptedSMIME || parsed.Text != "" {
		t.Fatalf("security = %+v, text = %q", security, parsed.Text)
	}
	if len(attachments) != 1 || attachments[0].Filename != "smime.p7m" {
		t.Fatalf("attachments = %+v", attachments)
	}
}

func TestAnArmoredPGPBodyIsEncrypted(t *testing.T) {
	parsed, security, _ := parsedFixture(t, []byte("From: a@b.example\r\n\r\n-----BEGIN PGP MESSAGE-----\r\n\r\nhQ==\r\n-----END PGP MESSAGE-----\r\n"))
	if security.Encrypted != mail.EncryptedPGP || parsed.Text == "" {
		t.Fatalf("security = %+v, text = %q", security, parsed.Text)
	}
}

// "{}" and not nothing: the app reads a missing value as a body cached before signatures were checked.
func TestAnOrdinaryMessageSaysItHasNoSecurity(t *testing.T) {
	parsed, _, _ := parsedFixture(t, []byte("From: a@b.example\r\n\r\nHi\r\n"))
	if parsed.SecurityJSON != "{}" {
		t.Fatalf("SecurityJSON = %q", parsed.SecurityJSON)
	}
}
