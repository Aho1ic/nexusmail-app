package mobilebridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubmitSendsHTMLWithInlineImages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(path, []byte("jpeg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	message := outgoingFixture()
	message.HTML = `<b>正文</b><img src="cid:a1@nexusmail.local">`
	message.Attachments = []outgoingAttachment{{Path: path, Filename: "photo.jpg", ContentType: "image/jpeg", ContentID: "a1@nexusmail.local"}}
	result, _ := submitFixture(t, cfg, nil, true, message, nil)
	if result.Outcome != "sent" {
		t.Fatalf("unexpected result %#v", result)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	received := string(backend.received)
	for _, want := range []string{"multipart/alternative", "multipart/related", "text/html", "Content-Id: <a1@nexusmail.local>"} {
		if !strings.Contains(received, want) {
			t.Fatalf("%q is missing from the message:\n%s", want, received)
		}
	}
	if strings.Contains(received, "multipart/mixed") {
		t.Fatal("an inline-only message was wrapped as having attachments")
	}
}

func TestSubmitRejectsUnusableInlineImagesBeforeDial(t *testing.T) {
	valid := &ConnectConfig{Host: "127.0.0.1", Port: 1, Username: "sender@example.test", TLSMode: "implicit"}
	dir := t.TempDir()
	path := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	image := func(id, contentType string) outgoingAttachment {
		return outgoingAttachment{Path: path, Filename: "photo.jpg", ContentType: contentType, ContentID: id}
	}
	for name, mutate := range map[string]func(*outgoingSubmission){
		"inline without HTML": func(m *outgoingSubmission) {
			m.HTML = ""
			m.Attachments = []outgoingAttachment{image("a@b.c", "image/jpeg")}
		},
		"not an image": func(m *outgoingSubmission) { m.Attachments = []outgoingAttachment{image("a@b.c", "application/pdf")} },
		"header injection": func(m *outgoingSubmission) {
			m.Attachments = []outgoingAttachment{image("a@b.c>\r\nX-Evil: yes", "image/jpeg")}
		},
		"no domain": func(m *outgoingSubmission) { m.Attachments = []outgoingAttachment{image("plain", "image/jpeg")} },
		"duplicate": func(m *outgoingSubmission) {
			m.Attachments = []outgoingAttachment{image("a@b.c", "image/png"), image("a@b.c", "image/png")}
		},
		"oversized HTML": func(m *outgoingSubmission) { m.HTML = strings.Repeat("x", maxSubmissionTextBytes+1) },
	} {
		message := outgoingFixture()
		message.HTML = "<p>x</p>"
		mutate(&message)
		data, _ := json.Marshal(message)
		if _, err := Submit(valid, "secret", nil, "", true, false, string(data), nil); err == nil {
			t.Fatalf("%s passed validation", name)
		}
	}
}
