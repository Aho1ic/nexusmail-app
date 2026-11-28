package mail

import (
	"strings"
	"testing"
)

func TestParseReplyToUsesAddressParser(t *testing.T) {
	parsed, err := Parse(strings.NewReader("From: original@example.test\r\nReply-To: =?UTF-8?B?5Zue5aSN?= <reply@example.test>, other@example.test\r\n\r\nBody"))
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.ReplyTo) != 2 || parsed.ReplyTo[0].Address != "reply@example.test" || parsed.ReplyTo[0].Name != "回复" {
		t.Fatal("Reply-To addresses were not parsed and decoded")
	}
	invalid, err := Parse(strings.NewReader("From: original@example.test\r\nReply-To: invalid <\r\n\r\nBody"))
	if err != nil {
		t.Fatal(err)
	}
	if len(invalid.ReplyTo) != 0 {
		t.Fatal("invalid Reply-To was retained")
	}
}
