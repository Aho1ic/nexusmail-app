package smtpclient

import (
	"bytes"
	"testing"
)

func TestXOAUTH2OneStepSendsTheResponseOnTheAUTHLine(t *testing.T) {
	client := NewXOAUTH2ClientFor(Config{Username: "me@example.test"}, "token")
	mechanism, initial, err := client.Start()
	if err != nil || mechanism != "XOAUTH2" {
		t.Fatalf("start = %q, %v", mechanism, err)
	}
	if want := []byte("user=me@example.test\x01auth=Bearer token\x01\x01"); !bytes.Equal(initial, want) {
		t.Fatalf("initial response = %q", initial)
	}
	// The error challenge that follows a refused token is acknowledged with an empty line, once.
	if reply, err := client.Next([]byte(`{"status":"400"}`)); err != nil || reply == nil || len(reply) != 0 {
		t.Fatalf("error challenge answered with %q, %v", reply, err)
	}
	if _, err := client.Next(nil); err == nil {
		t.Fatal("a repeated challenge was answered")
	}
}

func TestXOAUTH2TwoStepWaitsForTheChallengeAndSendsTheCredentialsOnce(t *testing.T) {
	client := NewXOAUTH2ClientFor(Config{Username: "me@example.test", XOAUTH2TwoStep: true}, "token")
	mechanism, initial, err := client.Start()
	// nil rather than empty: go-smtp would send "=" (an empty initial response) for an empty slice.
	if err != nil || mechanism != "XOAUTH2" || initial != nil {
		t.Fatalf("start = %q, %q, %v; want no initial response", mechanism, initial, err)
	}
	reply, err := client.Next(nil)
	if want := []byte("user=me@example.test\x01auth=Bearer token\x01\x01"); err != nil || !bytes.Equal(reply, want) {
		t.Fatalf("first challenge answered with %q, %v", reply, err)
	}
	if reply, err := client.Next([]byte(`{"status":"400"}`)); err != nil || len(reply) != 0 {
		t.Fatalf("error challenge answered with %q, %v", reply, err)
	}
	if _, err := client.Next(nil); err == nil {
		t.Fatal("a third challenge was answered")
	}
	if _, _, err := NewXOAUTH2TwoStepClient("", "token").Start(); err == nil {
		t.Fatal("an empty username started an exchange")
	}
}
