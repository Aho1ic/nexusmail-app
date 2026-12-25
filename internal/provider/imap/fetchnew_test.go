//go:build sqlite_fts5

package imap

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
)

func sorted(values []string) []string {
	values = slices.Clone(values)
	slices.Sort(values)
	return values
}

func deliverNumbered(t *testing.T, h *harness, count int) {
	t.Helper()
	for index := range count {
		h.deliver(t, fmt.Sprintf("m%d", index+1))
	}
}

// A message whose FETCH the server refuses must not keep the rest of the account from
// syncing, neither the mail around it nor the mail that comes after it.
func TestRefusedMessageDoesNotStopTheAccount(t *testing.T) {
	h := newHarness(t, withScript(&script{fetch: func(uids goimap.UIDSet, _ *goimap.FetchOptions) error {
		if uids.Contains(2) {
			return refusal("Some messages could not be FETCHed")
		}
		return nil
	}}))
	deliverNumbered(t, h, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer h.supervisor.Stop()
	waitConnected(t, h)
	if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, []string{"m1", "m3"}) {
		t.Fatalf("stored %v, want the two messages the server hands over", got)
	}
	h.deliver(t, "m4")
	waitFor(t, 30*time.Second, func() bool { return h.hasMessage(t, "m4") })
}

// Skipping is final, so the cursor stays below the message for a few passes and moves
// on only then.
func TestRefusedMessageIsAskedForAgainBeforeItIsLeftOut(t *testing.T) {
	var refused atomic.Bool
	refused.Store(true)
	h := newHarness(t, withScript(&script{fetch: func(uids goimap.UIDSet, _ *goimap.FetchOptions) error {
		if refused.Load() && uids.Contains(2) {
			return refusal("Some messages could not be FETCHed")
		}
		return nil
	}}))
	deliverNumbered(t, h, 3)
	for pass := 1; pass < maxFetchAttempts; pass++ {
		if err := syncOnce(t, h, "INBOX"); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if cursor := storedMailbox(t, h, "INBOX").LastUID; cursor != 1 {
			t.Fatalf("after pass %d the cursor is %d, want 1, below the message still owed", pass, cursor)
		}
	}
	refused.Store(false)
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("stored %v after the server recovered, want all three", got)
	}
	if cursor := storedMailbox(t, h, "INBOX").LastUID; cursor != 3 {
		t.Fatalf("cursor = %d, want 3", cursor)
	}
}

// The first message of a mailbox leaves no UID below it for the cursor to stop at.
func TestRefusedFirstMessageIsNotForgotten(t *testing.T) {
	var refused atomic.Bool
	refused.Store(true)
	h := newHarness(t, withScript(&script{fetch: func(uids goimap.UIDSet, _ *goimap.FetchOptions) error {
		if refused.Load() && uids.Contains(1) {
			return refusal("cannot open message")
		}
		return nil
	}}))
	deliverNumbered(t, h, 2)
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	refused.Store(false)
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("stored %v, want both messages", got)
	}
}

func TestMessageRefusedForGoodIsPassed(t *testing.T) {
	h := newHarness(t, withScript(&script{fetch: func(uids goimap.UIDSet, _ *goimap.FetchOptions) error {
		if uids.Contains(2) {
			return refusal("Some messages could not be FETCHed")
		}
		return nil
	}}))
	deliverNumbered(t, h, 3)
	for pass := 1; pass <= maxFetchAttempts; pass++ {
		if err := syncOnce(t, h, "INBOX"); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if cursor := storedMailbox(t, h, "INBOX").LastUID; cursor != 3 {
		t.Fatalf("cursor = %d, want 3", cursor)
	}
	h.supervisor.fetchTroubles.Range(func(key, _ any) bool {
		t.Errorf("%+v is still remembered after the cursor passed it", key)
		return true
	})
}

// A server that refuses only the structure still hands over the header, which is all
// the list needs.
func TestMessageWithoutStructureIsStoredAsUsual(t *testing.T) {
	h := newHarness(t, withScript(&script{fetch: func(uids goimap.UIDSet, options *goimap.FetchOptions) error {
		if uids.Contains(2) && options.BodyStructure != nil {
			return refusal("BODYSTRUCTURE failed")
		}
		return nil
	}}))
	deliverNumbered(t, h, 3)
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("stored %v, want all three", got)
	}
}

// What a draft holds beside its text is not known then, so it is shown and never saved
// over: the copy that replaced it would be without its files.
func TestDraftWithoutStructureIsNotEditable(t *testing.T) {
	h, _ := draftsHarness(t, withScript(&script{fetch: func(_ goimap.UIDSet, options *goimap.FetchOptions) error {
		if options.BodyStructure != nil {
			return refusal("BODYSTRUCTURE failed")
		}
		return nil
	}}))
	appendDated(t, h, "Drafts", "with a file", time.Now())
	if err := syncOnce(t, h, "Drafts"); err != nil {
		t.Fatal(err)
	}
	drafts, err := h.repo.ListDrafts(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 || !drafts[0].RemoteIncomplete {
		t.Fatalf("drafts = %+v, want one marked incomplete", drafts)
	}
}

// A throttle is about the account, not about a message. Its usual wording is known;
// one that is not is recognised by the server refusing every other question as well.
func TestThrottleLeavesNoMessageOut(t *testing.T) {
	for _, text := range []string{"System busy!", "come back when it is quieter"} {
		t.Run(text, func(t *testing.T) {
			var throttled atomic.Bool
			throttled.Store(true)
			var fetches atomic.Int32
			h := newHarness(t, withScript(&script{fetch: func(goimap.UIDSet, *goimap.FetchOptions) error {
				if throttled.Load() {
					fetches.Add(1)
					return refusal(text)
				}
				return nil
			}}))
			deliverNumbered(t, h, 40)
			for range maxFetchAttempts + 2 {
				if err := syncOnce(t, h, "INBOX"); err == nil {
					t.Fatal("a pass the server refused throughout reported success")
				}
			}
			if perPass := fetches.Load() / (maxFetchAttempts + 2); perPass > 15 {
				t.Errorf("a refusing server was sent %d fetches a pass", perPass)
			}
			throttled.Store(false)
			if err := syncOnce(t, h, "INBOX"); err != nil {
				t.Fatal(err)
			}
			if got := len(listedSubjects(t, h, "INBOX")); got != 40 {
				t.Errorf("%d of 40 messages are stored after the throttle", got)
			}
		})
	}
}

// fetchOf returns the UID a FETCH response line is about, and whether it is one.
func fetchOf(line string) (uid int, ok bool) {
	var number int
	if _, err := fmt.Sscanf(line, "* %d FETCH (", &number); err != nil {
		return 0, false
	}
	// Nothing is expunged in these tests, so the sequence number is the UID.
	return number, true
}

// A structure the client cannot parse closes the connection without saying which
// message it belonged to, so it takes the next connections to find out.
func TestUnreadableStructureCostsOnlyTheAttachments(t *testing.T) {
	h := newHarness(t)
	filterResponses(h, func() func(string) (string, bool) {
		current := 0
		return func(line string) (string, bool) {
			if uid, ok := fetchOf(line); ok {
				current = uid
			}
			if current == 2 {
				line = strings.Replace(line, "BODYSTRUCTURE (", "BODYSTRUCTURE )", 1)
			}
			return line, true
		}
	})
	deliverNumbered(t, h, 3)
	var err error
	passes := 0
	for passes < 5 {
		passes++
		if err = syncOnce(t, h, "INBOX"); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("still failing after %d passes: %v", passes, err)
	}
	if passes < 2 {
		t.Fatal("the broken structure broke nothing; the test does not test what it means to")
	}
	if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("stored %v, want all three", got)
	}
}

// Two bad messages in different blocks must not undo what was learnt about each other.
func TestUnreadableStructuresInTwoBlocks(t *testing.T) {
	h := newHarness(t)
	filterResponses(h, func() func(string) (string, bool) {
		current := 0
		return func(line string) (string, bool) {
			if uid, ok := fetchOf(line); ok {
				current = uid
			}
			if current == 2 || current == 105 {
				line = strings.Replace(line, "BODYSTRUCTURE (", "BODYSTRUCTURE )", 1)
			}
			return line, true
		}
	})
	fillMailbox(t, h, "INBOX", 110)
	for range 8 {
		if syncOnce(t, h, "INBOX") == nil {
			if count := localCount(t, h, storedMailbox(t, h, "INBOX").ID); count != 110 {
				t.Fatalf("%d of 110 messages are stored", count)
			}
			return
		}
	}
	t.Fatal("the mailbox never got past its two bad messages")
}

// A message the server answers for without its header is kept with its date and size
// rather than dropped in silence, but not before it was asked for again.
func TestMessageWithoutHeaderIsStoredBare(t *testing.T) {
	h := newHarness(t)
	filterResponses(h, func() func(string) (string, bool) {
		current, dropping := 0, false
		return func(line string) (string, bool) {
			if uid, ok := fetchOf(line); ok {
				current = uid
				if at := strings.Index(line, " BODY[HEADER]"); at >= 0 && current == 2 {
					dropping = true
					return line[:at], true
				}
			}
			if dropping {
				// The header ends with an empty line; what follows closes the response.
				dropping = line != "\r\n"
				return "", true
			}
			return line, true
		}
	})
	deliverNumbered(t, h, 3)
	for pass := 1; pass <= maxFetchAttempts; pass++ {
		if err := syncOnce(t, h, "INBOX"); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		want := []string{"m1", "m3"}
		if pass == maxFetchAttempts {
			want = []string{"", "m1", "m3"}
		}
		if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, want) {
			t.Fatalf("after pass %d the folder lists %q, want %q", pass, got, want)
		}
	}
	if cursor := storedMailbox(t, h, "INBOX").LastUID; cursor != 3 {
		t.Fatalf("cursor = %d, want 3", cursor)
	}
}

// A connection that drops while a message is on its way says nothing about it,
// however often it happens at the same one.
func TestDroppedConnectionLeavesNoMessageOut(t *testing.T) {
	h := newHarness(t)
	var dropping atomic.Bool
	dropping.Store(true)
	filterResponses(h, func() func(string) (string, bool) {
		return func(line string) (string, bool) {
			if uid, ok := fetchOf(line); ok && uid == 2 && dropping.Load() {
				return "", false
			}
			return line, true
		}
	})
	deliverNumbered(t, h, 3)
	for range maxFetchAttempts + 3 {
		if err := syncOnce(t, h, "INBOX"); err == nil {
			t.Fatal("a pass whose connection dropped reported success")
		}
	}
	dropping.Store(false)
	if err := syncOnce(t, h, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if got := sorted(listedSubjects(t, h, "INBOX")); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("stored %v, want all three", got)
	}
}
