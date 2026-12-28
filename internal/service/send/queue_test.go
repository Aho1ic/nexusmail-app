package send

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func TestQueueDraftDeliveryRefusesSendingAndMissing(t *testing.T) {
	h := newHarness(t, &backend{})
	ctx := context.Background()

	// A draft already claimed for delivery must not be re-queued under a stale
	// status check — that is the duplicate-send race.
	draft := h.newDraft(t, "race", "body")
	if err := h.repo.QueueDraftDelivery(ctx, draft.ID, 0); err != nil {
		t.Fatalf("initial queue: %v", err)
	}
	if err := h.repo.QueueDraftDelivery(ctx, draft.ID, 0); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("re-queue while queued returned %v, want conflict", err)
	}

	if err := h.repo.QueueDraftDelivery(ctx, draft.ID+9999, 0); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("missing draft returned %v, want not-found", err)
	}
}

// Another window can have added a file or changed the text since the user looked at the draft: the revision they saw is the
// one that goes out, and it moves with every file as with every edit.
func TestQueueDraftDeliveryRefusesADraftTheUserDidNotSee(t *testing.T) {
	h := newHarness(t, &backend{})
	ctx := context.Background()
	draft := h.newDraft(t, "seen", "body")
	revision := func() int64 {
		t.Helper()
		stored, _, err := h.repo.GetDraft(ctx, draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored.Revision
	}
	seen := revision()
	blob, err := h.blobs.Put(ctx, strings.NewReader("late"), "durable")
	if err != nil {
		t.Fatal(err)
	}
	attachment := domain.DraftAttachment{DraftID: draft.ID, BlobID: blob.ID, Filename: "late.pdf", ContentType: "application/pdf", SizeBytes: 4, CreatedAt: 1}
	if err := h.repo.AddDraftAttachment(ctx, &attachment); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != seen+1 {
		t.Fatalf("revision = %d after a file was added to %d", got, seen)
	}
	if err := h.worker.Queue(ctx, draft.ID, seen); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("queueing the draft without its new file returned %v, want conflict", err)
	}
	if err := h.repo.DeleteDraftAttachment(ctx, draft.ID, attachment.ID); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != seen+2 {
		t.Fatalf("revision = %d after the file was removed", got)
	}
	if err := h.worker.Queue(ctx, draft.ID, seen+2); err != nil {
		t.Fatalf("queueing the draft as it is: %v", err)
	}
}
