package mobilebridge

import (
	"bytes"
	stdmail "net/mail"
	"testing"
)

func TestComposeSubmissionCarriesTheDisplayNameSafely(t *testing.T) {
	message := outgoingFixture()
	message.FromName = "张三, \"Ops\""
	mime, from, _, err := composeSubmission("sender@example.test", message, false)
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
		if _, _, _, err := composeSubmission("sender@example.test", message, false); err == nil {
			t.Fatalf("%q passed validation", bad)
		}
	}
}

// An alias goes in the From header while the SMTP envelope keeps the mailbox's own address.
func TestAnAliasIsTheFromLineAndTheMailboxTheEnvelope(t *testing.T) {
	message := outgoingFixture()
	message.EnvelopeFrom = "me@example.test"
	mime, envelope, _, err := composeSubmission("alias@example.test", message, false)
	if err != nil || envelope != "me@example.test" {
		t.Fatalf("compose: %v %q", err, envelope)
	}
	parsed, err := stdmail.ReadMessage(bytes.NewReader(mime))
	if err != nil {
		t.Fatal(err)
	}
	if from, err := parsed.Header.AddressList("From"); err != nil || len(from) != 1 || from[0].Address != "alias@example.test" {
		t.Fatalf("From = %v (%v)", from, err)
	}
	for _, bad := range []string{"not-an-address", "Name <me@example.test>", "me@example.test\r\nBcc: x@y.test"} {
		message.EnvelopeFrom = bad
		if _, _, _, err := composeSubmission("alias@example.test", message, false); err == nil {
			t.Fatalf("envelope %q passed validation", bad)
		}
	}
}
