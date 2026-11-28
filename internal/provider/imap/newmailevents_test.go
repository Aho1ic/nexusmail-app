//go:build sqlite_fts5

package imap

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
)

// The realtime hub gives each socket a 64-event buffer and drops a client that
// overruns it, and the browser raises a desktop notification for every NEW_EMAIL.
// One NEW_EMAIL per ingested row was right for mail arriving one at a time and
// wrong for everything else a sync ingests: a first import of a 30-day inbox, a
// UIDVALIDITY rebuild, or the backlog after downtime arrived as hundreds of events
// in one burst, the socket of the client watching was cut, and the user got a
// notification for every old message.

func eventsOfType(h *harness, kind string) []ports.Event {
	var matched []ports.Event
	for _, event := range h.events.snapshot() {
		if event.Type == kind {
			matched = append(matched, event)
		}
	}
	return matched
}

func bulkCount(event ports.Event) (int, bool) {
	data, ok := event.Data.(map[string]any)
	if !ok || data["bulk"] != true {
		return 0, false
	}
	count, ok := data["count"].(int)
	return count, ok
}

func deliverMany(t *testing.T, h *harness, prefix string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		h.deliver(t, fmt.Sprintf("%s %d", prefix, i))
	}
}

// TestFirstImportIsOneQuietEvent: existing mail is not new mail. The first import
// refreshes the list once per batch and raises no notification.
func TestFirstImportIsOneQuietEvent(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	deliverMany(t, h, "already there", 30)
	_, client := h.offlineRuntime(t, ctx)
	syncInbox(t, h, ctx, client)

	if got := eventsOfType(h, "NEW_EMAIL"); len(got) != 0 {
		t.Fatalf("the first import published %d NEW_EMAIL events, want none for existing mail", len(got))
	}
	updates := eventsOfType(h, "MESSAGE_UPDATED")
	if len(updates) != 1 {
		t.Fatalf("the first import published %d MESSAGE_UPDATED events, want one for the batch", len(updates))
	}
	if count, ok := bulkCount(updates[0]); !ok || count != 30 {
		t.Fatalf("the batch event is %+v, want bulk with count 30", updates[0].Data)
	}
}

// TestRebuildIsOneQuietEvent: a UIDVALIDITY rebuild re-ingests every message the
// mailbox holds, none of which is new to the user.
func TestRebuildIsOneQuietEvent(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	deliverMany(t, h, "kept", 12)
	_, client := h.offlineRuntime(t, ctx)
	inbox := syncInbox(t, h, ctx, client)

	before := len(h.events.snapshot())
	rewriteUIDValidity(t, h, inbox.ID, inbox.UIDValidity+1)
	stale, err := h.repo.GetMailboxByRole(ctx, h.account.ID, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.supervisor.syncMailbox(ctx, client, stale, true); err != nil {
		t.Fatal(err)
	}
	for _, event := range h.events.snapshot()[before:] {
		if event.Type == "NEW_EMAIL" {
			t.Fatalf("the rebuild published NEW_EMAIL %+v for mail the user already had", event.Data)
		}
	}
}

// TestNewMailBacklogIsOneNotification: mail that piled up while the app was away
// is new, so it is announced — once, not once per message.
func TestNewMailBacklogIsOneNotification(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	h.deliver(t, "seed")
	_, client := h.offlineRuntime(t, ctx)
	syncInbox(t, h, ctx, client)

	before := h.events.count("NEW_EMAIL")
	deliverMany(t, h, "while away", 25)
	syncInbox(t, h, ctx, client)
	fresh := eventsOfType(h, "NEW_EMAIL")[before:]
	if len(fresh) != 1 {
		t.Fatalf("a 25-message backlog published %d NEW_EMAIL events, want one", len(fresh))
	}
	if count, ok := bulkCount(fresh[0]); !ok || count != 25 {
		t.Fatalf("the backlog event is %+v, want bulk with count 25", fresh[0].Data)
	}

	// Mail arriving at the ordinary pace is still announced message by message.
	before = h.events.count("NEW_EMAIL")
	deliverMany(t, h, "one by one", 2)
	syncInbox(t, h, ctx, client)
	if got := h.events.count("NEW_EMAIL") - before; got != 2 {
		t.Fatalf("two new messages published %d NEW_EMAIL events, want one each", got)
	}
}

// TestFreshCodeInABatchIsStillAnnounced: a verification code is time-sensitive
// whatever else arrived with it. Adding an account to receive a code is the
// ordinary case, and the code lands in the first import.
func TestFreshCodeInABatchIsStillAnnounced(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	deliverMany(t, h, "older", 20)
	const subject = "【示例服务】验证码 604183"
	if _, err := h.user.Append("INBOX", literal{strings.NewReader(otpMessage(subject, "604183", 0))}, &goimap.AppendOptions{Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, client := h.offlineRuntime(t, ctx)
	syncInbox(t, h, ctx, client)

	announced := eventsOfType(h, "NEW_EMAIL")
	if len(announced) != 1 {
		t.Fatalf("the import published %d NEW_EMAIL events, want exactly the code's", len(announced))
	}
	data, _ := announced[0].Data.(map[string]any)
	if data["otp_code"] != "604183" {
		t.Fatalf("the code's event is %+v, want otp_code 604183", data)
	}
}
