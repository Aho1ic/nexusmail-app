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

// Drafts written here are stored with the brackets of their Message-ID, imported ones used to be without. The two never
// matched, so a draft that had lost its place in the folder came back a second time (2026-12-28 B-01).
func TestACopyOfOurDraftMatchesItHoweverItsIDIsSpelled(t *testing.T) {
	ctx := context.Background()
	remoteCopy := func(accountID, mailboxID int64, rfcID string, uid uint32, at int64) *domain.Draft {
		validity := uint32(7)
		return &domain.Draft{
			AccountID: accountID, RFCMessageID: rfcID, Revision: 1, ToJSON: "[]", CCJSON: "[]", BCCJSON: "[]",
			Status: "draft", RemoteSyncState: "synced", RemoteMailboxID: &mailboxID, RemoteUIDValidity: &validity, RemoteUID: &uid,
			RemoteUpdatedAt: &at, CreatedAt: at, UpdatedAt: at,
		}
	}
	for _, spelled := range []struct{ local, remote string }{
		{"<mine@nexusmail.local>", "<mine@nexusmail.local>"},
		{"mine@nexusmail.local", "<mine@nexusmail.local>"}, // imported before the ids were stored alike
	} {
		store := openTestStore(t)
		account, _ := seedAccountMailbox(t, store)
		folder := mailboxNamed(t, store, account.ID, "Drafts", "drafts")
		draft := domain.Draft{
			AccountID: account.ID, RFCMessageID: spelled.local, Revision: 1, ToJSON: "[]", CCJSON: "[]", BCCJSON: "[]",
			Status: "draft", RemoteSyncState: "synced", CreatedAt: 1_000_000, UpdatedAt: 1_000_000,
		}
		if err := store.CreateDraft(ctx, &draft); err != nil {
			t.Fatal(err)
		}
		matched, changed, err := store.ReconcileRemoteDraft(ctx, remoteCopy(account.ID, folder, spelled.remote, 5, 2_000_000))
		if err != nil || changed || matched.ID != draft.ID || matched.RemoteUID == nil || *matched.RemoteUID != 5 {
			t.Errorf("%s: matched %+v, changed %v, %v", spelled.local, matched, changed, err)
		}
		if drafts, err := store.ListDrafts(ctx, ""); err != nil || len(drafts) != 1 {
			t.Errorf("%s: %d drafts, %v, want one", spelled.local, len(drafts), err)
		}
	}
}

// Whoever has such a pair already keeps syncing: the copy belongs to the row that holds it, and giving its place to the
// other one breaks the unique index on every round.
func TestADuplicateDraftFromBeforeKeepsItsOwnCopy(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	account, _ := seedAccountMailbox(t, store)
	folder, validity, uid, at := mailboxNamed(t, store, account.ID, "Drafts", "drafts"), uint32(7), uint32(5), int64(1_000_000)
	row := func(rfcID string) domain.Draft {
		return domain.Draft{
			AccountID: account.ID, RFCMessageID: rfcID, Revision: 1, ToJSON: "[]", CCJSON: "[]", BCCJSON: "[]",
			Status: "draft", RemoteSyncState: "synced", CreatedAt: at, UpdatedAt: at,
		}
	}
	ours, imported := row("<mine@nexusmail.local>"), row("mine@nexusmail.local")
	imported.RemoteMailboxID, imported.RemoteUIDValidity, imported.RemoteUID, imported.RemoteUpdatedAt = &folder, &validity, &uid, &at
	for _, draft := range []*domain.Draft{&ours, &imported} {
		if err := store.CreateDraft(ctx, draft); err != nil {
			t.Fatal(err)
		}
	}
	remote := row("<mine@nexusmail.local>")
	remote.RemoteMailboxID, remote.RemoteUIDValidity, remote.RemoteUID, remote.RemoteUpdatedAt = &folder, &validity, &uid, &at
	matched, changed, err := store.ReconcileRemoteDraft(ctx, &remote)
	if err != nil || changed || matched.ID != imported.ID {
		t.Fatalf("matched %d (ours %d, imported %d), changed %v, %v", matched.ID, ours.ID, imported.ID, changed, err)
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
