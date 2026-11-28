//go:build sqlite_fts5

package tempmail

import (
	"context"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func TestShareServiceLifecycle(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	dom := domain.TempDomain{
		Domain:     "shares.test",
		BaseDomain: "shares.test",
		Kind:       "exact",
		Status:     "active",
	}
	_ = repo.CreateTempDomain(ctx, &dom)

	exp := now + 1800000
	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "sharetarget",
		Address:   "sharetarget@shares.test",
		ExpiresAt: &exp,
	}
	_ = repo.CreateTempMailbox(ctx, &mb)

	blob, err := blobStore.Put(ctx, strings.NewReader("shared-bytes"), "durable")
	if err != nil {
		t.Fatal(err)
	}
	res, err := repo.IngestTempMessages(ctx, []ports.TempMessageInput{
		{
			Message: domain.TempMessage{
				MailboxID:  mb.ID,
				DedupeKey:  []byte("share-msg-1"),
				Recipients: mb.Address,
				Subject:    "Shared Secret",
				RawBlobID:  blob.ID,
				Ingress:    "webhook",
				ReceivedAt: now,
			},
		},
	})
	if err != nil || len(res) == 0 {
		t.Fatal(err)
	}
	msgID := res[0].MessageID

	shareSvc := NewShareService(repo, repo, repo, "https://nexusmail.local")

	// 1. Create message share
	ttl24h := 24
	shareRes, err := shareSvc.CreateShare(ctx, CreateShareInput{
		Kind:     "temp_message",
		TargetID: msgID,
		TTLHours: &ttl24h,
	})
	if err != nil {
		t.Fatalf("CreateShare: %v", err)
	}
	if !strings.HasPrefix(shareRes.ShareURL, "https://nexusmail.local/s/") {
		t.Fatalf("unexpected share url: %s", shareRes.ShareURL)
	}

	token := strings.TrimPrefix(shareRes.ShareURL, "https://nexusmail.local/s/")

	// 2. Lookup by plain token
	foundShare, err := shareSvc.GetByToken(ctx, token)
	if err != nil {
		t.Fatalf("GetByToken: %v", err)
	}
	if foundShare.ID != shareRes.Share.ID {
		t.Fatalf("expected share id %d, got %d", shareRes.Share.ID, foundShare.ID)
	}

	// 3. Rotate token
	rotateRes, err := shareSvc.RotateShare(ctx, shareRes.Share.ID)
	if err != nil {
		t.Fatalf("RotateShare: %v", err)
	}
	if rotateRes.ShareURL == shareRes.ShareURL {
		t.Fatal("rotated share URL must be different")
	}

	// Old token must no longer work
	_, err = shareSvc.GetByToken(ctx, token)
	if err == nil {
		t.Fatal("old token should be invalidated after rotation")
	}
}
