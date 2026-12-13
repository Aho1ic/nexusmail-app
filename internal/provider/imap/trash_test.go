//go:build sqlite_fts5

package imap

import (
	"context"
	"errors"
	"testing"
	"time"

	"nexusmail/internal/ports"
)

// TestMoveToTrashCreatesMissingMailbox is the trash form of the archive case: an
// account with no trash folder gets one, and the message leaves INBOX on the
// server, not only in the local database. A second trash of the same message is a
// no-op rather than a permanent delete.
func TestMoveToTrashCreatesMissingMailbox(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitConnected(t, h)
	h.deliver(t, "trash-me")
	messageID := waitForMessage(t, h)

	if _, err := h.repo.GetMailboxByRole(ctx, h.account.ID, "trash"); err == nil {
		t.Fatal("account already had a trash mailbox; the test proves nothing")
	}
	if err := h.supervisor.MoveToTrash(ctx, messageID); err != nil {
		t.Fatalf("trash: %v", err)
	}
	trash, err := h.repo.GetMailboxByRole(ctx, h.account.ID, "trash")
	if err != nil {
		t.Fatalf("trash mailbox still missing: %v", err)
	}
	if trash.RemoteName != "Trash" {
		t.Fatalf("trash remote name = %q, want Trash", trash.RemoteName)
	}
	if err := h.supervisor.MoveToTrash(ctx, messageID); err != nil {
		t.Fatalf("second trash: %v", err)
	}

	client := h.connect(t, ctx)
	defer client.Close()
	if uids := remoteUIDs(t, client, "Trash"); len(uids) != 1 {
		t.Fatalf("Trash holds %d messages remotely, want 1", len(uids))
	}
	if uids := remoteUIDs(t, client, "INBOX"); len(uids) != 0 {
		t.Fatalf("INBOX still holds %d messages remotely, want 0", len(uids))
	}
}

// TestMoveToMailboxMovesIntoAStoredFolder moves into a folder the catalog knows
// and answers not-found for an id the catalog does not hold.
func TestMoveToMailboxMovesIntoAStoredFolder(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitConnected(t, h)
	h.deliver(t, "file-me")
	messageID := waitForMessage(t, h)

	// The archive folder is created on first use, which also puts it in the
	// catalog; filing another message there is then an ordinary folder move.
	h.deliver(t, "make-archive")
	var other int64
	deadline := time.Now().Add(30 * time.Second)
	for other == 0 {
		if time.Now().After(deadline) {
			t.Fatal("second message never synced")
		}
		time.Sleep(50 * time.Millisecond)
		page, err := h.repo.ListMessages(ctx, ports.MessageFilter{AccountID: &h.account.ID, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			if item.ID != messageID {
				other = item.ID
			}
		}
	}
	if err := h.supervisor.Archive(ctx, other); err != nil {
		t.Fatalf("archive: %v", err)
	}
	archive, err := h.repo.GetMailboxByRole(ctx, h.account.ID, "archive")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.supervisor.MoveToMailbox(ctx, messageID, archive.ID); err != nil {
		t.Fatalf("move: %v", err)
	}
	client := h.connect(t, ctx)
	defer client.Close()
	if uids := remoteUIDs(t, client, "Archive"); len(uids) != 2 {
		t.Fatalf("Archive holds %d messages remotely, want 2", len(uids))
	}

	if err := h.supervisor.MoveToMailbox(ctx, messageID, archive.ID+1000); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("unknown mailbox: err = %v, want ErrNotFound", err)
	}
}
