//go:build sqlite_fts5

package sqlite

import (
	"context"
	"errors"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func TestDeleteMailboxTakesOnlyItsOwnMail(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	account, inbox := seedAccountMailbox(t, store)
	ids := seedMessages(t, store, inbox.ID, 3)
	goneID := mailboxNamed(t, store, account.ID, "Archive", "archive")
	// Message 1 is in both folders, message 2 only in the one that goes.
	uid := uint32(9)
	if err := store.MoveMessageLocation(ctx, ids[1], inbox.ID, goneID, &uid); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Exec("INSERT INTO mailbox_messages(mailbox_id, message_id, uid, flags_json, internal_date) VALUES (?, ?, 10, '[]', 0)", goneID, ids[0]).Error; err != nil {
		t.Fatal(err)
	}
	draft := domain.Draft{
		AccountID: account.ID, RFCMessageID: "<d@example.com>", Revision: 1, ToJSON: "[]", CCJSON: "[]", BCCJSON: "[]",
		Subject: "kept", BodyText: "text", Status: "draft", RemoteSyncState: "dirty", CreatedAt: 1, UpdatedAt: 1,
	}
	if err := store.CreateDraft(ctx, &draft); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateDraftRemote(ctx, draft.ID, goneID, 7, 3, 1, "synced", nil); err != nil {
		t.Fatal(err)
	}
	before, _, err := store.GetDraft(ctx, draft.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteMailbox(ctx, goneID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMailbox(ctx, goneID); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("mailbox lookup = %v, want not found", err)
	}
	for index, want := range []bool{true, false, true} {
		_, _, err := store.GetMessage(ctx, ids[index])
		if exists := err == nil; exists != want {
			t.Errorf("message %d exists = %v, want %v", index+1, exists, want)
		}
	}
	stored, _, err := store.GetDraft(ctx, draft.ID)
	if err != nil {
		t.Fatalf("the draft went with the folder: %v", err)
	}
	if stored.RemoteMailboxID != nil || stored.RemoteUID != nil || stored.RemoteUIDValidity != nil {
		t.Errorf("the draft still names a copy: %v %v %v", stored.RemoteMailboxID, stored.RemoteUIDValidity, stored.RemoteUID)
	}
	if stored.BodyText != "text" || stored.UpdatedAt != before.UpdatedAt || stored.RemoteSyncState != "synced" {
		t.Errorf("the draft itself was changed: %+v", stored)
	}
}

// The folder comes back under another name with the draft's own copy in it. That copy has
// an attachment, which marks a copy as incomplete; the draft has the file here.
func TestDraftFindsItsCopyInTheRenamedFolder(t *testing.T) {
	for _, hasFile := range []bool{true, false} {
		store := openTestStore(t)
		ctx := context.Background()
		account, _ := seedAccountMailbox(t, store)
		draft := seedDraft(t, store, account.ID, "draft", 0, nil)
		if hasFile {
			blob := domain.BlobObject{SHA256: make([]byte, 32), StorageKey: "k", SizeBytes: 3, Durability: "durable", CreatedAt: 1, LastAccessedAt: 1}
			if err := store.CreateBlob(ctx, &blob); err != nil {
				t.Fatal(err)
			}
			if err := store.AddDraftAttachment(ctx, &domain.DraftAttachment{
				DraftID: draft.ID, BlobID: blob.ID, Filename: "a.pdf", ContentType: "application/pdf", SizeBytes: 3, CreatedAt: 1,
			}); err != nil {
				t.Fatal(err)
			}
		}
		oldID := mailboxNamed(t, store, account.ID, "Drafts", "drafts")
		if err := store.UpdateDraftRemote(ctx, draft.ID, oldID, 7, 5, 1, "synced", nil); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteMailbox(ctx, oldID); err != nil {
			t.Fatal(err)
		}
		newID, validity, uid, at := mailboxNamed(t, store, account.ID, "Entwürfe", "drafts"), uint32(7), uint32(5), draft.UpdatedAt+60_000
		remote := domain.Draft{
			AccountID: account.ID, RFCMessageID: draft.RFCMessageID, Revision: 1, ToJSON: "[]", CCJSON: "[]", BCCJSON: "[]",
			Status: "draft", RemoteSyncState: "synced", RemoteMailboxID: &newID, RemoteUIDValidity: &validity, RemoteUID: &uid,
			RemoteUpdatedAt: &at, RemoteIncomplete: true, CreatedAt: at, UpdatedAt: at,
		}
		if _, _, err := store.ReconcileRemoteDraft(ctx, &remote); err != nil {
			t.Fatal(err)
		}
		stored, _, err := store.GetDraft(ctx, draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.RemoteMailboxID == nil || *stored.RemoteMailboxID != newID || stored.RemoteUID == nil || *stored.RemoteUID != uid {
			t.Errorf("file %v: the draft does not name its copy", hasFile)
		}
		// Without a file here, the copy's is someone else's work.
		if stored.RemoteIncomplete == hasFile {
			t.Errorf("file %v: remote_incomplete = %v", hasFile, stored.RemoteIncomplete)
		}
	}
}

func TestDraftIsStoredWithoutASourceThatIsGone(t *testing.T) {
	store := openTestStore(t)
	account, inbox := seedAccountMailbox(t, store)
	ids := seedMessages(t, store, inbox.ID, 1)
	for source, kept := range map[int64]bool{ids[0]: true, 999_999: false} {
		draft := domain.Draft{
			AccountID: account.ID, RFCMessageID: "<s" + itoa(int(source)) + "@nexusmail.local>", Revision: 1, SourceMessageID: &source,
			ToJSON: "[]", CCJSON: "[]", BCCJSON: "[]", Status: "draft", RemoteSyncState: "dirty", CreatedAt: 1, UpdatedAt: 1,
		}
		if err := store.CreateDraft(context.Background(), &draft); err != nil {
			t.Fatalf("source %d: %v", source, err)
		}
		if (draft.SourceMessageID != nil) != kept {
			t.Errorf("source %d kept = %v, want %v", source, draft.SourceMessageID != nil, kept)
		}
	}
}
