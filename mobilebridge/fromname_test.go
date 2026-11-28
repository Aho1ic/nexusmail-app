package mobilebridge

import (
	"bytes"
	stdmail "net/mail"
	"testing"
)

func TestComposeSubmissionCarriesTheDisplayNameSafely(t *testing.T) {
	message := outgoingFixture()
	message.FromName = "张三, \"Ops\""
	mime, from, _, err := composeSubmission("sender@example.test", message)
	if err != nil || from != "sender@example.test" {
		t.Fatalf("compose: %v %q", err, from)
	}
	parsed, err := stdmail.ReadMessage(bytes.NewReader(mime))
	if err != nil {
		t.Fatal(err)
	}
	addresses, err := parsed.Header.AddressList("From")
	if err != nil || len(addresses) != 1 || addresses[0].Name != message.FromName || addresses[0].Address != "sender@example.test" {
		t.Fatalf("From = %v (%v)", addresses, err)
	}
	for _, bad := range []string{"name\r\nBcc: x@y.test", string(make([]byte, 257)), "\xff"} {
		message.FromName = bad
		if _, _, _, err := composeSubmission("sender@example.test", message); err == nil {
			t.Fatalf("%q passed validation", bad)
		}
	}
}
