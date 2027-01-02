//go:build sqlite_fts5

package imap

import (
	"context"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// leaveBrokenMove leaves in INBOX what a move by COPY leaves that lost its connection before the EXPUNGE: the message
// marked deleted, and with copied a copy of it in Archive.
func leaveBrokenMove(t *testing.T, h *harness, client *imapclient.Client, subject string, copied bool) {
	t.Helper()
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	found, err := searchMessageID(client, "<"+subject+"@example.com>")
	if err != nil || len(found) != 1 {
		t.Fatalf("%s: %v %v", subject, found, err)
	}
	if copied {
		if _, err := client.Copy(goimap.UIDSetNum(found...), "Archive").Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if err := markDeleted(client, goimap.StoreFlagsAdd, goimap.UIDSetNum(found...)); err != nil {
		t.Fatal(err)
	}
}

// remoteSubjects lists what a folder holds on the server, and which of it is marked deleted.
func remoteSubjects(t *testing.T, client *imapclient.Client, mailbox string) (subjects, marked []string) {
	t.Helper()
	if _, err := client.Select(mailbox, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	uids := remoteUIDsSelected(t, client)
	if len(uids) == 0 {
		return nil, nil
	}
	items, err := client.Fetch(goimap.UIDSetNum(uids...), &goimap.FetchOptions{UID: true, Flags: true, Envelope: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		subjects = append(subjects, item.Envelope.Subject)
		if hasFlag(item.Flags, goimap.FlagDeleted) {
			marked = append(marked, item.Envelope.Subject)
		}
	}
	return subjects, marked
}

// Without UIDPLUS a move is refused while other mail is marked deleted. One that lost its connection before the EXPUNGE
// left such a mark itself, and every later archive, delete and move in the folder was refused, its own second try among
// them.
func TestAMoveThatBrokeOffDoesNotBlockTheFolder(t *testing.T) {
	for _, tc := range []struct {
		name, archived string
		copied         bool
		inbox, archive string
	}{
		{"the same message", "first", true, "second", "first"},
		{"the same message, not copied yet", "first", false, "second", "first"},
		{"another message", "second", true, "", "first second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, withoutMoveAndUIDPlus())
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := h.user.Create("Archive", nil); err != nil {
				t.Fatal(err)
			}
			_, client := h.offlineRuntime(t, ctx)
			h.deliver(t, "first")
			h.deliver(t, "second")
			syncInbox(t, h, ctx, client)
			other := h.connect(t, ctx)
			defer other.Close()
			leaveBrokenMove(t, h, other, "first", tc.copied)

			page, err := h.repo.ListMessages(ctx, ports.MessageFilter{AccountID: &h.account.ID, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Items {
				if item.Subject == tc.archived {
					if err := h.supervisor.Archive(ctx, item.ID); err != nil {
						t.Fatalf("archive: %v", err)
					}
				}
			}
			for mailbox, want := range map[string]string{"INBOX": tc.inbox, "Archive": tc.archive} {
				subjects, marked := remoteSubjects(t, other, mailbox)
				if strings.Join(subjects, " ") != want {
					t.Errorf("%s holds %v, want %q", mailbox, subjects, want)
				}
				if len(marked) != 0 {
					t.Errorf("%s: %v are marked deleted", mailbox, marked)
				}
			}
		})
	}
}

// Scanners and scheduled scripts give every mail the same Message-ID: an older one in the archive does not make a marked
// message one that was moved there.
func TestAMarkedMessageIsNotFinishedForAnotherWithItsMessageID(t *testing.T) {
	h := newHarness(t, withoutMoveAndUIDPlus())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := h.user.Create("Archive", nil); err != nil {
		t.Fatal(err)
	}
	_, client := h.offlineRuntime(t, ctx)
	appendDated(t, h, "Archive", "scan", time.Now().AddDate(0, 0, -7))
	h.deliver(t, "scan")
	h.deliver(t, "second")
	syncInbox(t, h, ctx, client)
	other := h.connect(t, ctx)
	defer other.Close()
	leaveBrokenMove(t, h, other, "scan", false)
	page, err := h.repo.ListMessages(ctx, ports.MessageFilter{AccountID: &h.account.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.Subject == "second" {
			if err := h.supervisor.Archive(ctx, item.ID); err == nil {
				t.Error("an archive that erases what another client marked looked successful")
			}
		}
	}
	if subjects, _ := remoteSubjects(t, other, "INBOX"); len(subjects) != 2 {
		t.Errorf("INBOX holds %v", subjects)
	}
}
