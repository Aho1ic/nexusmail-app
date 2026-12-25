//go:build sqlite_fts5

package imap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
)

// restart gives the harness a supervisor of its own again after a Stop, as a restarted
// process would have.
func (h *harness) restart() {
	stopped := h.supervisor
	h.supervisor = NewSupervisor(h.repo, stopped.blobs, h.accounts, nil, h.events)
	h.supervisor.dial = stopped.dial
}

func bodyReady(h *harness, subject string) bool {
	page, err := h.repo.ListMessages(context.Background(), ports.MessageFilter{AccountID: &h.account.ID, Limit: 100})
	if err != nil {
		return false
	}
	for _, item := range page.Items {
		if item.Subject == subject {
			return item.BodyState == "ready"
		}
	}
	return false
}

// Deleting a folder elsewhere used to leave the account in backoff for good: SELECT on
// the stored name failed on every pass.
func TestFolderDeletedElsewhereIsRemovedAndTheAccountGoesOn(t *testing.T) {
	h := newHarness(t)
	if err := h.user.Create("Archive", nil); err != nil {
		t.Fatal(err)
	}
	appendDated(t, h, "Archive", "filed", time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitConnected(t, h)
	h.supervisor.Stop()
	archive := storedMailbox(t, h, "Archive")
	if err := h.user.Delete("Archive"); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.UpdateAccountStatus(ctx, h.account.ID, "disconnected", nil); err != nil {
		t.Fatal(err)
	}

	h.restart()
	h.deliver(t, "after the folder went")
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer h.supervisor.Stop()
	waitConnected(t, h)
	waitFor(t, 30*time.Second, func() bool { return bodyReady(h, "after the folder went") })
	if hasMailbox(t, h, "Archive") {
		t.Error("the deleted folder is still stored")
	}
	if h.hasMessage(t, "filed") {
		t.Error("the deleted folder's mail is still stored")
	}
	announced := false
	for _, event := range eventsOfType(h, "MESSAGE_UPDATED") {
		data, _ := event.Data.(map[string]any)
		announced = announced || (data["mailbox_removed"] == true && data["mailbox_id"] == archive.ID)
	}
	if !announced {
		t.Error("nothing told the clients that the folder is gone")
	}
}

// A folder LIST still names but the server will not open costs that folder, not the
// account.
func TestRefusedFolderDoesNotStopTheAccount(t *testing.T) {
	h := newHarness(t, withScript(&script{selecting: func(mailbox string) error {
		if mailbox == "Archive" {
			return refusal("Mailbox is damaged")
		}
		return nil
	}}))
	for _, name := range []string{"Archive", "Sent"} {
		if err := h.user.Create(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	appendDated(t, h, "Sent", "sent mail", time.Now())
	h.deliver(t, "in the inbox")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer h.supervisor.Stop()
	waitConnected(t, h)
	waitFor(t, 30*time.Second, func() bool { return bodyReady(h, "in the inbox") })
	if !hasMailbox(t, h, "Archive") {
		t.Error("a folder the provider still lists was removed")
	}
	// Opening it in the client asks for a sync of just that folder.
	logins := loginCount.Load()
	if err := h.supervisor.RequestMailbox(ctx, storedMailbox(t, h, "Archive").ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if again := loginCount.Load(); again != logins {
		t.Errorf("asking for the refused folder rebuilt the connection (%d logins)", again-logins)
	}
}

func TestInboxRefusalAndAccountErrorsStillEndThePass(t *testing.T) {
	for _, testCase := range []struct {
		name, mailbox string
		err           error
	}{
		{"the inbox", "INBOX", refusal("Mailbox is damaged")},
		{"a throttle", "Archive", refusal("System busy!")},
		{"a rejected credential", "Archive", &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeAuthenticationFailed, Text: "expired"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, withScript(&script{selecting: func(mailbox string) error {
				if mailbox == testCase.mailbox {
					return testCase.err
				}
				return nil
			}}))
			if err := h.user.Create("Archive", nil); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			rt, client := h.drainSetup(t, ctx)
			if err := h.supervisor.syncAllMailboxes(ctx, rt, client); err == nil {
				t.Error("the pass reported success")
			}
		})
	}
}

// Deleted while it has subfolders, a folder stays in LIST as a name that cannot be opened.
func TestFolderLeftAsAContainerIsRemoved(t *testing.T) {
	for _, gone := range []bool{true, false} {
		h := newHarness(t, withScript(&script{status: func(mailbox string) error {
			if gone && mailbox == "Archive" {
				return refusal("Mailbox doesn't exist: Archive")
			}
			return nil
		}}))
		if err := h.user.Create("Archive", nil); err != nil {
			t.Fatal(err)
		}
		if err := syncOnce(t, h, "Archive"); err != nil {
			t.Fatal(err)
		}
		filterResponses(h, func() func(string) (string, bool) {
			return func(line string) (string, bool) {
				if strings.HasPrefix(line, "* LIST ") && strings.Contains(line, "Archive") {
					return "* LIST (\\Noselect) \"/\" \"Archive\"\r\n", true
				}
				return line, true
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		h.drainSetup(t, ctx)
		cancel()
		if kept := hasMailbox(t, h, "Archive"); kept == gone {
			t.Errorf("gone = %v, kept = %v", gone, kept)
		}
	}
}

// Removing a folder removes its mail here, so LIST leaving it out is not enough.
func TestFolderMissingFromListIsKeptUnlessTheServerDeniesIt(t *testing.T) {
	missing := &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeNonExistent, Text: "No such mailbox"}
	for _, testCase := range []struct {
		name   string
		status error
		kept   bool
	}{
		{"STATUS still answers", nil, true},
		{"a throttle", refusal("System busy!"), true},
		{"locked", &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeInUse, Text: "locked"}, true},
		{"BAD", &goimap.Error{Type: goimap.StatusResponseTypeBad, Text: "what"}, true},
		{"does not exist", missing, false},
		{"does not exist, no code", refusal("Folder not exist!"), false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, withScript(&script{status: func(mailbox string) error {
				if mailbox == "Archive" {
					return testCase.status
				}
				return nil
			}}))
			if err := h.user.Create("Archive", nil); err != nil {
				t.Fatal(err)
			}
			if err := syncOnce(t, h, "Archive"); err != nil {
				t.Fatal(err)
			}
			filterResponses(h, func() func(string) (string, bool) {
				return func(line string) (string, bool) {
					if strings.HasPrefix(line, "* LIST ") && strings.Contains(line, "Archive") {
						return "", true
					}
					return line, true
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			h.drainSetup(t, ctx)
			if kept := hasMailbox(t, h, "Archive"); kept != testCase.kept {
				t.Errorf("kept = %v, want %v", kept, testCase.kept)
			}
		})
	}
}

// A mail older than the first import's window, moved into a folder where nothing recent
// was found, keeps its date and used to be missed by every later pass.
func TestOldMailMovedIntoAQuietFolderIsFound(t *testing.T) {
	old := time.Now().AddDate(0, 0, -60)
	for _, testCase := range []struct {
		name    string
		prepare func(t *testing.T, h *harness)
	}{
		{"an empty folder", func(*testing.T, *harness) {}},
		{"a folder with old mail only", func(t *testing.T, h *harness) { appendDated(t, h, "Archive", "always there", old) }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.user.Create("Archive", nil); err != nil {
				t.Fatal(err)
			}
			testCase.prepare(t, h)
			if err := syncOnce(t, h, "Archive"); err != nil {
				t.Fatal(err)
			}
			appendDated(t, h, "Archive", "moved in", old)
			if err := syncOnce(t, h, "Archive"); err != nil {
				t.Fatal(err)
			}
			if got := listedSubjects(t, h, "Archive"); len(got) != 1 || got[0] != "moved in" {
				t.Fatalf("the folder lists %v, want the mail that was moved in", got)
			}
		})
	}
}

// Rows written by earlier versions have synced, know UIDNEXT and hold a zero cursor.
func TestOldMailIsFoundInAFolderLeftWithoutACursor(t *testing.T) {
	h := newHarness(t)
	if err := h.user.Create("Archive", nil); err != nil {
		t.Fatal(err)
	}
	appendDated(t, h, "Archive", "always there", time.Now().AddDate(0, 0, -60))
	if err := syncOnce(t, h, "Archive"); err != nil {
		t.Fatal(err)
	}
	archive := storedMailbox(t, h, "Archive")
	uidNext, highest := uint32(2), uint64(0)
	if err := h.repo.UpdateMailboxCursor(context.Background(), archive.ID, archive.UIDValidity, 0, &uidNext, &highest); err != nil {
		t.Fatal(err)
	}
	appendDated(t, h, "Archive", "moved in", time.Now().AddDate(0, 0, -60))
	if err := syncOnce(t, h, "Archive"); err != nil {
		t.Fatal(err)
	}
	if got := listedSubjects(t, h, "Archive"); len(got) != 1 || got[0] != "moved in" {
		t.Fatalf("the folder lists %v, want the mail that was moved in", got)
	}
}

// Recent mail and an old message moved in before the first import: the second pass has
// to find the old one, so the cursor must not jump to UIDNEXT when mail was found.
func TestOldMailAboveTheFirstImportIsStillFound(t *testing.T) {
	h := newHarness(t)
	h.deliver(t, "recent")
	appendDated(t, h, "INBOX", "old", time.Now().AddDate(0, 0, -60))
	for range 2 {
		if err := syncOnce(t, h, "INBOX"); err != nil {
			t.Fatal(err)
		}
	}
	if got := listedSubjects(t, h, "INBOX"); len(got) != 2 {
		t.Fatalf("the inbox lists %v, want both", got)
	}
}

// Without COPYUID the row used to be left in no folder until the destination's first
// sync found the mail, which for mail older than 30 days was never.
func TestArchivedOldMailIsFiledWhenTheServerDoesNotSayWhere(t *testing.T) {
	h := newHarness(t, withoutMoveAndUIDPlus(), withScript(&script{noCopyUID: true}))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, client := h.offlineRuntime(t, ctx)
	h.deliver(t, "recent")
	syncInbox(t, h, ctx, client)
	appendDated(t, h, "INBOX", "old", time.Now().AddDate(0, 0, -60))
	syncInbox(t, h, ctx, client)

	page, err := h.repo.ListMessages(ctx, ports.MessageFilter{AccountID: &h.account.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var old domain.Message
	for _, item := range page.Items {
		if item.Subject == "old" {
			old = item
		}
	}
	if err := h.supervisor.Archive(ctx, old.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	archive, err := h.repo.GetMailboxByRole(ctx, h.account.ID, "archive")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := listedSubjects(t, h, archive.RemoteName); len(got) != 1 || got[0] != "old" {
			t.Fatalf("the archive lists %v, want the archived mail", got)
		}
		if err := syncOnce(t, h, archive.RemoteName); err != nil {
			t.Fatal(err)
		}
	}
}

// The move has happened by the time the lookup runs, so its failure is not the move's.
func TestMoveSucceedsWhenTheLookupFails(t *testing.T) {
	h := newHarness(t, withoutMoveAndUIDPlus(), withScript(&script{
		noCopyUID: true,
		search: func(criteria *goimap.SearchCriteria) error {
			if len(criteria.Header) > 0 {
				return refusal("no header search")
			}
			return nil
		},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, client := h.offlineRuntime(t, ctx)
	h.deliver(t, "recent")
	inbox := syncInbox(t, h, ctx, client)
	message := onlyMessage(t, h, ctx)
	if err := h.supervisor.Archive(ctx, message.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if count := localCount(t, h, inbox.ID); count != 0 {
		t.Errorf("the inbox still lists %d messages", count)
	}
	if _, err := h.repo.MessageLocation(ctx, message.ID); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("location = %v, want none recorded", err)
	}
}
