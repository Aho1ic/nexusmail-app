package mobilebridge

import (
	"bytes"
	"encoding/json"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Graph's sendMail takes the recipients from the headers, so the Bcc header is written for it, unlike for SMTP.
func TestTheGraphDocumentNamesTheBccRecipients(t *testing.T) {
	encoded, err := json.Marshal(outgoingFixture())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := ComposeGraphMIME("me@example.test", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if bcc := parsed.Header.Get("Bcc"); !strings.Contains(bcc, "private-bcc@example.test") {
		t.Fatalf("Bcc = %q", bcc)
	}
	if from := parsed.Header.Get("From"); !strings.Contains(from, "me@example.test") {
		t.Fatalf("From = %q", from)
	}
	smtp, _, _, err := composeSubmission("me@example.test", outgoingFixture(), false)
	if err != nil || bytes.Contains(smtp, []byte("private-bcc@example.test")) {
		t.Fatalf("the SMTP document names the Bcc recipient (%v)", err)
	}
	if _, err := ComposeGraphMIME("me@example.test", `{"messageId":"<a@b>","to":"x@y.test","unknown":1}`); err == nil {
		t.Fatal("an unknown field passed")
	}
}

func TestAGraphMessageIsReadAndItsAttachmentSavedFromItsBytes(t *testing.T) {
	raw := []byte("From: a@example.test\r\nTo: b@example.test\r\nSubject: Hi\r\nMessage-ID: <m@example.test>\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello\r\n" +
		"--b\r\nContent-Type: text/plain; name=note.txt\r\nContent-Disposition: attachment; filename=note.txt\r\n\r\nfile body\r\n" +
		"--b--\r\n")
	encoded, err := ParseReaderMIMEJSON(raw, 1000000042)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.UID != 1000000042 || parsed.Subject != "Hi" || parsed.AttachmentNo != 1 {
		t.Fatalf("parsed %+v", parsed)
	}
	if _, err := ParseReaderMIMEJSON(raw, 0); err == nil {
		t.Fatal("UID 0 passed")
	}
	dest := filepath.Join(t.TempDir(), "note.txt")
	if _, err := SaveAttachmentFromMIME(raw, 0, dest); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dest); err != nil || !strings.Contains(string(data), "file body") {
		t.Fatalf("saved %q (%v)", data, err)
	}
	if _, err := SaveAttachmentFromMIME(raw, 1, dest); err == nil {
		t.Fatal("a missing attachment was saved")
	}
	if _, err := SaveAttachmentFromMIME(raw, 0, "relative/path"); err == nil {
		t.Fatal("a relative path was accepted")
	}
}

// A message too large for one sendMail request goes as a draft without its attachments: the draft names every
// recipient, Bcc included, and lists the attachments (checked, not read) to be added to it one by one.
func TestAGraphDraftLeavesTheAttachmentsOutAndListsThem(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	message := outgoingFixture()
	message.Attachments = []outgoingAttachment{{Path: path, Filename: "photo.jpg", ContentType: "image/jpeg"}}
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ComposeGraphDraft("me@example.test", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	var draft graphDraft
	if err := json.Unmarshal([]byte(out), &draft); err != nil {
		t.Fatal(err)
	}
	if len(draft.Attachments) != 1 || draft.Attachments[0].Size != 5000 || draft.Attachments[0].Path != path ||
		draft.Attachments[0].ContentType != "image/jpeg" {
		t.Fatalf("attachments %+v", draft.Attachments)
	}
	if len(draft.BCC) != 1 || draft.BCC[0] != "private-bcc@example.test" {
		t.Fatalf("bcc %v", draft.BCC)
	}
	if bytes.Contains(draft.MIME, bytes.Repeat([]byte("x"), 100)) || bytes.Contains(draft.MIME, []byte("photo.jpg")) {
		t.Fatal("the draft carries the attachment")
	}
	if !bytes.Contains(draft.MIME, []byte("private-bcc@example.test")) {
		t.Fatal("the draft lost the Bcc header")
	}
	message.Attachments[0].Path = "relative.jpg"
	encoded, _ = json.Marshal(message)
	if _, err := ComposeGraphDraft("me@example.test", string(encoded)); err == nil {
		t.Fatal("a relative attachment path passed")
	}
}

// A message the parser stops at is reported by kind: the parser's own words can quote the message.
func TestAnUnparsableMessageIsReportedWithoutItsText(t *testing.T) {
	raw := []byte("Subject: 123456 secret code\r\nContent-Type: multipart/mixed; boundary=\"\r\n\r\nbody")
	_, err := ParseReaderMIMEJSON(raw, 7)
	if err != nil && (strings.Contains(err.Error(), "123456") || strings.Contains(err.Error(), "secret")) {
		t.Fatalf("the error quotes the message: %v", err)
	}
}

// A message that cannot be parsed has its own code: the connection is fine and the next message can be read. The text
// names no part of the message.
func TestAnUnreadableMessageIsNotAConnectionFault(t *testing.T) {
	_, err := ParseReaderMIMEJSON([]byte("\x00\x00 secret 123456"), 7)
	if bridgeCode(err) != "malformed" || strings.Contains(err.Error(), "123456") {
		t.Fatalf("err = %v", err)
	}
}
