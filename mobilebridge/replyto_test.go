package mobilebridge

import (
	"encoding/json"
	"testing"
)

func TestParsedMessageCarriesParsedReplyTo(t *testing.T) {
	encoded, err := ParseMIMEJSON([]byte("From: original@example.test\r\nReply-To: Reply Person <reply@example.test>\r\n\r\nBody"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.ReplyTo != "Reply Person <reply@example.test>" {
		t.Fatal("Reply-To was not rendered from parsed addresses")
	}
}
