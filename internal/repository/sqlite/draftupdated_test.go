//go:build sqlite_fts5

package sqlite

import (
	"context"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/migrations"
)

// Where the remote copy is, or which sent message came of it, is not an edit: updated_at
// stays, and stays in milliseconds.
func TestRecordingTheRemoteCopyKeepsTheEditTime(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	account, mailbox := seedAccountMailbox(t, store)
	draft := seedDraft(t, store, account.ID, "draft", 0, nil)
	check := func(step string) {
		t.Helper()
		stored, _, err := store.GetDraft(ctx, draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.UpdatedAt != draft.UpdatedAt {
			t.Fatalf("%s: updated_at = %d, want %d", step, stored.UpdatedAt, draft.UpdatedAt)
		}
	}
	if err := store.RecordDraftPush(ctx, draft.ID, draft.UpdatedAt, mailbox.ID, 7, 11, draft.UpdatedAt+5); err != nil {
		t.Fatal(err)
	}
	check("push")
	if err := store.UpdateDraftRemote(ctx, draft.ID, mailbox.ID, 7, 12, draft.UpdatedAt+6, "synced", nil); err != nil {
		t.Fatal(err)
	}
	check("remote")
	message := sentMessageFor(account.ID, draft.RFCMessageID)
	if err := store.CreateSentMessage(ctx, &message, draft.ID); err != nil {
		t.Fatal(err)
	}
	check("sent message")
}

func TestDraftTimesInSecondsAreRepaired(t *testing.T) {
	store := openTestStore(t)
	account, _ := seedAccountMailbox(t, store)
	draft := seedDraft(t, store, account.ID, "draft", 0, nil)
	fine := seedDraft(t, store, account.ID, "draft", 0, nil)
	pushed := draft.CreatedAt + 60_000
	if err := store.db.Model(&domain.Draft{}).Where("id = ?", draft.ID).
		UpdateColumns(map[string]any{"updated_at": pushed / 1000, "remote_updated_at": pushed}).Error; err != nil {
		t.Fatal(err)
	}
	up, err := migrations.FS.ReadFile("000030_draft_update_times.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.db.Exec(string(up)).Error; err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]int64{draft.ID: pushed, fine.ID: fine.UpdatedAt} {
		stored, _, err := store.GetDraft(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if stored.UpdatedAt != want {
			t.Errorf("draft %d: updated_at = %d, want %d", id, stored.UpdatedAt, want)
		}
	}
}
