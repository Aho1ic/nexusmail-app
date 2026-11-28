package mobilebridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
)

func TestDraftCopyReadsBackAsItWasWritten(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(image, []byte("png bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	rich := `{"version":1,"length":5,"spans":[{"start":0,"length":5,"style":{"rawValue":1}}],"images":[{"at":5,"id":"i1@nexusmail.local"}]}`
	raw, err := composeDraft("me@example.com", outgoingDraft{
		outgoingSubmission: outgoingSubmission{
			MessageID: "<0d9e-41@nexusmail.local>", To: "Zhang San <z@example.com>", BCC: "hidden@example.com",
			Subject: "周报草稿", Text: "hello", HTML: `<p><b>hello</b><img src="cid:i1@nexusmail.local"></p>`,
			Attachments: []outgoingAttachment{{Path: image, Filename: "photo.png", ContentType: "image/png", ContentID: "i1@nexusmail.local"}},
		},
		Rich: rich,
	})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := readDraft(raw, filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	if draft.MessageID != "<0d9e-41@nexusmail.local>" || draft.Subject != "周报草稿" || draft.Text != "hello" {
		t.Fatalf("draft = %+v", draft)
	}
	// A draft keeps its Bcc: it is read back by the author, never delivered as is.
	if !strings.Contains(draft.To, "z@example.com") || draft.BCC != "hidden@example.com" {
		t.Fatalf("recipients = %q / %q", draft.To, draft.BCC)
	}
	if draft.Rich != rich {
		t.Fatalf("rich = %q", draft.Rich)
	}
	if len(draft.Attachments) != 1 || draft.Attachments[0].ContentID != "i1@nexusmail.local" || draft.Attachments[0].Filename != "photo.png" {
		t.Fatalf("attachments = %+v", draft.Attachments)
	}
	if data, err := os.ReadFile(draft.Attachments[0].Path); err != nil || string(data) != "png bytes" {
		t.Fatalf("attachment bytes = %q, %v", data, err)
	}
}

func TestADraftNeedsNoRecipients(t *testing.T) {
	raw, err := composeDraft("me@example.com", outgoingDraft{outgoingSubmission: outgoingSubmission{
		MessageID: "<a1@nexusmail.local>", To: "still typing <", Subject: "想法", Text: "先记下来",
	}})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := readDraft(raw, t.TempDir())
	if err != nil || draft.Text != "先记下来" || draft.To != "" {
		t.Fatalf("draft = %+v, %v", draft, err)
	}
}

func TestOnlyTheAppsOwnDraftsTakePart(t *testing.T) {
	for id, want := range map[string]bool{
		"<a1@nexusmail.local>": true,
		"<A1@NexusMail.Local>": true,
		"<a1@example.com>":     false,
		"a1@nexusmail.local":   false,
		"<@nexusmail.local>":   false,
	} {
		if got := isAppDraftID(id); got != want {
			t.Errorf("isAppDraftID(%q) = %v", id, got)
		}
	}
	if _, err := readDraftOf(t, "<a1@example.com>"); err == nil {
		t.Fatal("another client's draft was read as the app's")
	}
}

func readDraftOf(t *testing.T, id string) (fetchedDraft, error) {
	t.Helper()
	raw := "Message-ID: " + id + "\r\nFrom: me@example.com\r\nSubject: x\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"
	return readDraft([]byte(raw), t.TempDir())
}

// TestTwoDevicesSavingTheSameDraftAtOnceLeaveACopy: phone and Mac append the same draft at the same moment and each
// sees both new copies. Each save removes only copies older than its own, so the newer copy always survives.
func TestTwoDevicesSavingTheSameDraftAtOnceLeaveACopy(t *testing.T) {
	copies := []goimap.UID{7, 10, 11} // 7 an earlier save; 10 the phone's; 11 the Mac's
	phoneKeep, phoneRemoves := draftCopiesToRemove(copies, 10)
	macKeep, macRemoves := draftCopiesToRemove(copies, 11)
	if phoneKeep != 10 || macKeep != 11 {
		t.Fatalf("kept %d and %d", phoneKeep, macKeep)
	}
	removed := map[goimap.UID]bool{}
	for _, uid := range append(phoneRemoves, macRemoves...) {
		removed[uid] = true
	}
	if removed[11] {
		t.Fatal("a save removed a newer copy than its own")
	}
	if !removed[7] || !removed[10] {
		t.Errorf("older copies left: removed %v", removed)
	}
	// Without a UID from the server, the newest copy is kept.
	if keep, older := draftCopiesToRemove(copies, 0); keep != 11 || len(older) != 2 {
		t.Errorf("no UIDPLUS: kept %d, removing %v", keep, older)
	}
	// A reported UID the listing does not show yet: the newest is kept, nothing newer removed.
	if keep, _ := draftCopiesToRemove([]goimap.UID{7, 9}, 12); keep != 9 {
		t.Errorf("unlisted UID: kept %d", keep)
	}
}
