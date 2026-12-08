package imap

import (
	"encoding/json"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"nexusmail/internal/domain"
)

// 2026-12-01 R12: Reply-To is stored as a structured list, so a reply reaches the
// address the sender asked for rather than the From shown in the list.
func TestBuildFetchedMessageKeepsReplyTo(t *testing.T) {
	raw := []byte("From: Ada <ada@example.com>\r\nReply-To: Help Desk <help@desk.example>, b@list.example\r\n" +
		"Subject: Ticket\r\nMessage-ID: <1@example.com>\r\n\r\n")
	fetched := &imapclient.FetchMessageBuffer{UID: 7, Envelope: headerEnvelope(raw)}
	input, _, err := (&Supervisor{}).buildFetchedMessage(domain.Mailbox{ID: 1, AccountID: 1, UIDValidity: 1}, fetched)
	if err != nil {
		t.Fatal(err)
	}
	var replyTo []string
	if err := json.Unmarshal([]byte(input.Message.ReplyToJSON), &replyTo); err != nil {
		t.Fatalf("reply_to_json %q: %v", input.Message.ReplyToJSON, err)
	}
	if len(replyTo) != 2 || replyTo[0] != "Help Desk <help@desk.example>" || replyTo[1] != "b@list.example" {
		t.Fatalf("reply_to = %q", replyTo)
	}

	noReplyTo := &imapclient.FetchMessageBuffer{UID: 8, Envelope: headerEnvelope([]byte("From: a@example.com\r\n\r\n"))}
	input, _, err = (&Supervisor{}).buildFetchedMessage(domain.Mailbox{ID: 1, AccountID: 1, UIDValidity: 1}, noReplyTo)
	if err != nil {
		t.Fatal(err)
	}
	if input.Message.ReplyToJSON != "[]" {
		t.Fatalf("reply_to without the header = %q, want []", input.Message.ReplyToJSON)
	}
}

// 2026-12-01 R14: the encoding of the part a download asks for comes from the
// message's structure, matched by the same path ingest stored.
func TestPartEncodingFindsThePartByPath(t *testing.T) {
	structure := &goimap.BodyStructureMultiPart{Subtype: "mixed", Children: []goimap.BodyStructure{
		&goimap.BodyStructureSinglePart{Type: "text", Subtype: "plain", Encoding: "quoted-printable"},
		&goimap.BodyStructureSinglePart{Type: "application", Subtype: "pdf", Encoding: "base64"},
	}}
	if encoding, ok := partEncoding(structure, []int{2}); !ok || encoding != "base64" {
		t.Fatalf("part 2 = %q, %v", encoding, ok)
	}
	if encoding, ok := partEncoding(structure, []int{1}); !ok || encoding != "quoted-printable" {
		t.Fatalf("part 1 = %q, %v", encoding, ok)
	}
	if _, ok := partEncoding(structure, []int{3}); ok {
		t.Fatal("a missing part was found")
	}
	if _, ok := partEncoding(nil, []int{1}); ok {
		t.Fatal("no structure found a part")
	}
}
