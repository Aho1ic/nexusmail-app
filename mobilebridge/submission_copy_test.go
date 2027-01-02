package mobilebridge

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func submitSavingCopy(t *testing.T, smtp *ConnectConfig, message outgoingSubmission, bccSelf, copyPath string) submissionResult {
	t.Helper()
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, err := SubmitSavingCopy(smtp, "secret", string(encoded), bccSelf, copyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	var result submissionResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSubmitSavingCopyWritesTheAcceptedDocumentAndBccsTheAccountOnTheEnvelopeOnly(t *testing.T) {
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	copyPath := filepath.Join(t.TempDir(), "sent", "copy.eml")
	result := submitSavingCopy(t, cfg, outgoingFixture(), "Me <Self@Example.test>", copyPath)
	if result.Outcome != "sent" || result.SentArchiveFailed {
		t.Fatalf("unexpected result %#v", result)
	}
	saved, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(copyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode %v, %v", info.Mode(), err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !bytes.Equal(saved, append([]byte("Bcc: <private-bcc@example.test>\r\n"), backend.received...)) {
		t.Fatalf("the copy is not the document the server accepted with its Bcc header:\n%s", saved)
	}
	if bytes.Contains(backend.received, []byte("private-bcc")) || bytes.Contains(bytes.ToLower(backend.received), []byte("bcc:")) {
		t.Fatal("the delivered message names a Bcc recipient")
	}
	if got := strings.Join(backend.recipients, ","); got != "to@example.test,cc@example.test,private-bcc@example.test,Self@Example.test" {
		t.Fatalf("recipients %s", got)
	}
	if bytes.Contains(bytes.ToLower(saved), []byte("self@example.test")) {
		t.Fatal("the account's own copy is named in a header")
	}
}

func TestSubmitSavingCopyAddsTheAccountOnceAndCanSkipIt(t *testing.T) {
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	message := outgoingFixture()
	message.CC = "me@example.test"
	result := submitSavingCopy(t, cfg, message, "ME@example.test", filepath.Join(t.TempDir(), "a.eml"))
	if result.Outcome != "sent" {
		t.Fatalf("unexpected result %#v", result)
	}
	backend.mu.Lock()
	if got := strings.Join(backend.recipients, ","); got != "to@example.test,me@example.test,private-bcc@example.test" {
		t.Fatalf("recipients %s", got)
	}
	backend.mu.Unlock()

	other := &submissionSMTPBackend{}
	result = submitSavingCopy(t, submissionSMTP(t, other, "implicit"), outgoingFixture(), "", filepath.Join(t.TempDir(), "b.eml"))
	other.mu.Lock()
	defer other.mu.Unlock()
	if result.Outcome != "sent" || len(other.recipients) != 3 {
		t.Fatalf("without bccSelf: %#v %v", result, other.recipients)
	}
}

func TestSubmitSavingCopyThatCannotBeWrittenStillReportsTheSend(t *testing.T) {
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := submitSavingCopy(t, cfg, outgoingFixture(), "", filepath.Join(blocker, "copy.eml"))
	if result.Outcome != "sent" || !result.SentArchiveFailed || result.Stage != "sent-copy" {
		t.Fatalf("unexpected result %#v", result)
	}
}

func TestSubmitSavingCopyRefusesBadArguments(t *testing.T) {
	cfg := &ConnectConfig{Host: "localhost", Port: 465, Username: "sender@example.test", TLSMode: "implicit"}
	encoded, _ := json.Marshal(outgoingFixture())
	for name, call := range map[string]func() error{
		"relative path": func() error {
			_, err := SubmitSavingCopy(cfg, "secret", string(encoded), "", "copy.eml", nil)
			return err
		},
		"bad own address": func() error {
			_, err := SubmitSavingCopy(cfg, "secret", string(encoded), "not an address", "/tmp/copy.eml", nil)
			return err
		},
	} {
		if err := call(); bridgeCode(err) != CodeInvalidArgument {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestHeaderFromMIMEReadsTheListFields(t *testing.T) {
	raw := []byte("From: Me <me@example.test>\r\nTo: A <a@example.test>, b@example.test\r\nSubject: Hello\r\nMessage-ID: <m1@example.test>\r\nIn-Reply-To: <p@example.test>\r\nDate: Mon, 14 Dec 2026 08:00:00 +0000\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nTo: hidden@example.test\r\n--x--\r\n")
	encoded, err := HeaderFromMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var info MessageInfo
	if err := json.Unmarshal([]byte(encoded), &info); err != nil {
		t.Fatal(err)
	}
	if info.Subject != "Hello" || info.MessageID != "<m1@example.test>" || info.InReplyTo != "<p@example.test>" ||
		info.From != "Me <me@example.test>" || strings.Join(info.To, ",") != "a@example.test,b@example.test" ||
		info.DateMs != 1797235200000 || !info.HasAttachments || info.SizeBytes != int64(len(raw)) {
		t.Fatalf("unexpected header %#v", info)
	}
	if _, err := HeaderFromMIMEJSON(nil); bridgeCode(err) != CodeInvalidArgument {
		t.Fatalf("empty: %v", err)
	}
}
