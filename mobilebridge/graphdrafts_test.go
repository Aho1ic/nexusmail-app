package mobilebridge

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A draft kept over Graph is the same document SaveDraft appends over IMAP, and reads back the same way: Message-ID,
// Bcc and the formatting record included, so another device opens it as it was written.
func TestAGraphDraftReadsBackAsItWasWritten(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(image, []byte("png bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	rich := `{"version":1,"length":5,"spans":[],"images":[{"at":5,"id":"i1@nexusmail.local"}]}`
	input := outgoingDraft{
		outgoingSubmission: outgoingSubmission{
			MessageID: "<g1@nexusmail.local>", To: "z@example.com", BCC: "hidden@example.com",
			Subject: "草稿", Text: "hello", HTML: `<p>hello<img src="cid:i1@nexusmail.local"></p>`,
			Attachments: []outgoingAttachment{{Path: image, Filename: "photo.png", ContentType: "image/png", ContentID: "i1@nexusmail.local"}},
		},
		Rich: rich,
	}
	encoded, _ := json.Marshal(input)
	out, err := ComposeGraphSavedDraft("me@example.test", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	var draft graphDraft
	if err := json.Unmarshal([]byte(out), &draft); err != nil {
		t.Fatal(err)
	}
	// Small enough for one request: the attachment rides in the document, nothing is left to add.
	if len(draft.Attachments) != 0 || len(draft.BCC) != 1 || draft.BCC[0] != "hidden@example.com" {
		t.Fatalf("attachments %+v bcc %v", draft.Attachments, draft.BCC)
	}
	read, err := ReadGraphDraftJSON(draft.MIME, filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	var back fetchedDraft
	if err := json.Unmarshal([]byte(read), &back); err != nil {
		t.Fatal(err)
	}
	if back.MessageID != "<g1@nexusmail.local>" || back.Subject != "草稿" || back.Rich != rich || back.From != "me@example.test" ||
		back.BCC != "hidden@example.com" {
		t.Fatalf("draft %+v", back)
	}
	if len(back.Attachments) != 1 || back.Attachments[0].ContentID != "i1@nexusmail.local" {
		t.Fatalf("attachments %+v", back.Attachments)
	}
	if _, err := ReadGraphDraftJSON(draft.MIME, "relative"); err == nil {
		t.Fatal("a relative directory was accepted")
	}

	// Only the app's own drafts.
	input.MessageID = "<g1@example.com>"
	encoded, _ = json.Marshal(input)
	if _, err := ComposeGraphSavedDraft("me@example.test", string(encoded)); err == nil {
		t.Fatal("another client's Message-ID passed")
	}
}

// A draft too large for one request is composed without its attachments, which are listed to be added one by one.
func TestALargeGraphDraftListsItsAttachments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 3_500_000), 0o600); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(outgoingDraft{outgoingSubmission: outgoingSubmission{
		MessageID: "<g2@nexusmail.local>", BCC: "hidden@example.com", Subject: "大附件", Text: "see attached",
		Attachments: []outgoingAttachment{{Path: path, Filename: "big.bin", ContentType: "application/octet-stream"}},
	}})
	out, err := ComposeGraphSavedDraft("me@example.test", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	var draft graphDraft
	if err := json.Unmarshal([]byte(out), &draft); err != nil {
		t.Fatal(err)
	}
	if len(draft.Attachments) != 1 || draft.Attachments[0].Size != 3_500_000 || draft.Attachments[0].Path != path {
		t.Fatalf("attachments %+v", draft.Attachments)
	}
	if bytes.Contains(draft.MIME, []byte("big.bin")) || len(draft.MIME) > 100_000 {
		t.Fatal("the document carries the attachment")
	}
	if len(draft.BCC) != 1 || draft.BCC[0] != "hidden@example.com" || !bytes.Contains(draft.MIME, []byte("hidden@example.com")) {
		t.Fatalf("bcc %v", draft.BCC)
	}
}
