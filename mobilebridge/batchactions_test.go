package mobilebridge

import (
	"testing"

	goimap "github.com/emersion/go-imap/v2"
)

var workBox = &goimap.ListData{Mailbox: "Work", Delim: '/'}

func TestClearSeenRemovesOnlyTheRequestedSeenFlags(t *testing.T) {
	session := roleSession(t, true, false)
	validity := actionValidity(t, session)
	if err := session.SetSeen("INBOX", validity, "[1,2]", nil); err != nil {
		t.Fatal(err)
	}
	if err := session.ClearSeen("INBOX", validity+1, "[1]", nil); err == nil {
		t.Fatal("stale validity was accepted")
	}
	if err := session.ClearSeen("INBOX", validity, "[1]", nil); err != nil {
		t.Fatal(err)
	}
	if hasFlag(t, session, 1, goimap.FlagSeen) || !hasFlag(t, session, 2, goimap.FlagSeen) {
		t.Fatal("\\Seen was not cleared on exactly the requested UID")
	}
	if err := session.ClearSeen("INBOX", validity, "[999]", nil); err == nil {
		t.Fatal("absent UID looked successful")
	}
}

func TestBatchMovesTakeEveryRequestedUIDOrNone(t *testing.T) {
	session := roleSession(t, true, false, trashBox, workBox)
	validity := actionValidity(t, session)
	if err := session.DeleteMessages("INBOX", validity, "[1,999]", nil); err == nil {
		t.Fatal("a batch with an absent UID looked successful")
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 2 {
		t.Fatalf("a rejected batch moved something: %v", got)
	}
	if err := session.DeleteMessages("INBOX", validity, "[1,2]", nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 0 {
		t.Fatalf("source after batch delete: %v", got)
	}
	if got := mailboxUIDs(t, session, "Bin"); len(got) != 2 {
		t.Fatalf("trash after batch delete: %v", got)
	}
}

func TestArchiveMessagesMovesTheWholeBatch(t *testing.T) {
	archive := &goimap.ListData{Mailbox: "Archive", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrArchive}}
	session := roleSession(t, false, true, archive)
	validity := actionValidity(t, session)
	if err := session.ArchiveMessages("INBOX", validity, "[1,2]", nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 0 {
		t.Fatalf("source after batch archive: %v", got)
	}
	if got := mailboxUIDs(t, session, "Archive"); len(got) != 2 {
		t.Fatalf("archive after batch archive: %v", got)
	}
}

func TestMoveMessagesGoesOnlyToAListedMailbox(t *testing.T) {
	session := roleSession(t, true, false, workBox)
	validity := actionValidity(t, session)
	for _, destination := range []string{"", "INBOX", "inbox", "Missing", "work"} {
		if err := session.MoveMessages("INBOX", validity, "[1]", destination, nil); err == nil {
			t.Fatalf("moved to %q", destination)
		}
	}
	if err := session.MoveMessages("INBOX", validity+1, "[1]", "Work", nil); err == nil {
		t.Fatal("stale validity was accepted")
	}
	if err := session.MoveMessages("INBOX", validity, "[2]", "Work", nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("source after move: %v", got)
	}
	if got := mailboxUIDs(t, session, "Work"); len(got) != 1 {
		t.Fatalf("destination after move: %v", got)
	}
}
