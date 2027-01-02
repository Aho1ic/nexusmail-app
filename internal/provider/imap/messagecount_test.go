//go:build sqlite_fts5

package imap

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
)

var (
	uidNextAnswer  = regexp.MustCompile(`UIDNEXT \d+`)
	messagesAnswer = regexp.MustCompile(`MESSAGES (\d+)`)
)

// laggingServer makes the harness's server go on answering with the UIDNEXT it had when hold was set, in STATUS and in
// SELECT, as QQ has been seen doing. offset is added to the count STATUS gives.
func laggingServer(h *harness) (hold, offset *atomic.Uint32) {
	hold, offset = new(atomic.Uint32), new(atomic.Uint32)
	filterResponses(h, func() func(string) (string, bool) {
		return func(line string) (string, bool) {
			if old := hold.Load(); old != 0 {
				line = uidNextAnswer.ReplaceAllString(line, "UIDNEXT "+strconv.Itoa(int(old)))
			}
			if strings.HasPrefix(line, "* STATUS") {
				line = messagesAnswer.ReplaceAllStringFunc(line, func(answer string) string {
					count, _ := strconv.Atoi(strings.TrimPrefix(answer, "MESSAGES "))
					return "MESSAGES " + strconv.Itoa(count+int(offset.Load()))
				})
			}
			return line, true
		}
	})
	return hold, offset
}

func TestMailIsFoundWhileUIDNEXTStandsStill(t *testing.T) {
	h := newHarness(t)
	hold, _ := laggingServer(h)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	h.deliver(t, "before")
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	hold.Store(*storedMailbox(t, h, "INBOX").UIDNext)
	client := h.connect(t, ctx)
	t.Cleanup(func() { _ = client.Close() })
	rt := &runtime{account: h.account}
	probe := func() int64 {
		t.Helper()
		before := searchCount.Load()
		if err := h.supervisor.probeInbox(ctx, rt, client); err != nil {
			t.Fatal(err)
		}
		return searchCount.Load() - before
	}

	if searches := probe(); searches != 0 {
		t.Fatalf("a probe of a mailbox at rest searched %d times", searches)
	}
	h.deliver(t, "first")
	h.deliver(t, "second")
	probe()
	if got := listedSubjects(t, h, "INBOX"); len(got) != 3 || !slices.Contains(got, "first") || !slices.Contains(got, "second") {
		t.Fatalf("subjects = %q, want both new ones beside the old", got)
	}
	if searches := probe(); searches != 0 {
		t.Fatalf("the next probe searched %d times with nothing new", searches)
	}

	// Once the server catches up, nothing is fetched twice.
	hold.Store(0)
	probe()
	h.deliver(t, "third")
	probe()
	if got := listedSubjects(t, h, "INBOX"); len(got) != 4 || !slices.Contains(got, "third") {
		t.Fatalf("subjects = %q, want four", got)
	}
}

func TestAnotherFolderIsNotQuietWhenItsCountMoved(t *testing.T) {
	h := newHarness(t)
	hold, _ := laggingServer(h)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := h.user.Create("Quiet", nil); err != nil {
		t.Fatal(err)
	}
	if err := syncOnce(t, h, "Quiet"); err != nil {
		t.Fatal(err)
	}
	client := h.connect(t, ctx)
	t.Cleanup(func() { _ = client.Close() })
	stored := storedMailbox(t, h, "Quiet")
	if !h.supervisor.mailboxQuiet(client, stored) {
		t.Fatal("a folder at rest is not quiet")
	}
	hold.Store(*stored.UIDNext)
	if _, err := h.user.Append("Quiet", literal{strings.NewReader(rawMessage("moved in"))}, &goimap.AppendOptions{Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if h.supervisor.mailboxQuiet(client, stored) {
		t.Fatal("a folder that holds one more message was passed over")
	}
	if err := h.supervisor.syncMailbox(ctx, client, stored, false); err != nil {
		t.Fatal(err)
	}
	if got := listedSubjects(t, h, "Quiet"); !slices.Equal(got, []string{"moved in"}) {
		t.Fatalf("subjects = %q", got)
	}
}

// A server whose STATUS never agrees with its SELECT would otherwise be synced on every probe, every five seconds.
func TestCountsThatNeverAgreeAreSyncedOnce(t *testing.T) {
	h := newHarness(t)
	_, offset := laggingServer(h)
	offset.Store(2)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	client := h.connect(t, ctx)
	t.Cleanup(func() { _ = client.Close() })
	rt := &runtime{account: h.account}
	synced := func() *int64 { return storedMailbox(t, h, "INBOX").LastSyncAt }
	if err := h.supervisor.probeInbox(ctx, rt, client); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	before := synced()
	if err := h.supervisor.probeInbox(ctx, rt, client); err != nil {
		t.Fatal(err)
	}
	if after := synced(); before == nil || after == nil || *after != *before {
		t.Fatalf("synced again at %v after %v, with nothing changed", after, before)
	}
	h.deliver(t, "arrives")
	if err := h.supervisor.probeInbox(ctx, rt, client); err != nil {
		t.Fatal(err)
	}
	if got := listedSubjects(t, h, "INBOX"); !slices.Contains(got, "arrives") {
		t.Fatalf("subjects = %q", got)
	}
}
