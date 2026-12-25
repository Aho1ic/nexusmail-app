package mobilebridge

import (
	"bytes"
	"encoding/json"
	stdmail "net/mail"
	"strings"
	"testing"
)

// Exchange takes BccRecipients beside the document, so the document names no Bcc recipient (Godwit's EWS sender).
func TestTheEWSDocumentKeepsBccApart(t *testing.T) {
	encoded, err := json.Marshal(outgoingFixture())
	if err != nil {
		t.Fatal(err)
	}
	out, err := ComposeEWSMessage("me@example.test", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	var message ewsMessage
	if err := json.Unmarshal([]byte(out), &message); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(message.MIME, []byte("private-bcc@example.test")) {
		t.Fatal("the document names the Bcc recipient")
	}
	if len(message.BCC) != 1 || message.BCC[0] != "private-bcc@example.test" {
		t.Fatalf("BCC = %v", message.BCC)
	}
	parsed, err := stdmail.ReadMessage(bytes.NewReader(message.MIME))
	if err != nil {
		t.Fatal(err)
	}
	if from := parsed.Header.Get("From"); !strings.Contains(from, "me@example.test") {
		t.Fatalf("From = %q", from)
	}
	if _, err := ComposeEWSMessage("me@example.test", `{"messageId":"<a@b>","to":"x@y.test","unknown":1}`); err == nil {
		t.Fatal("an unknown field passed")
	}
}

func TestAnEWSMessageWithoutBccListsNone(t *testing.T) {
	fixture := outgoingFixture()
	fixture.BCC = ""
	encoded, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ComposeEWSMessage("me@example.test", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"bcc":[]`) {
		t.Fatalf("out = %s", out)
	}
}
