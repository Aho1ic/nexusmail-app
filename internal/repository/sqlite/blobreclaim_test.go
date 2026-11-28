//go:build sqlite_fts5

package sqlite

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"nexusmail/internal/domain"
)

func putBlob(t *testing.T, store *Store, durability string) domain.BlobObject {
	t.Helper()
	now := time.Now().UnixMilli()
	digest := sha256.Sum256([]byte(t.Name() + itoa(int(now)) + itoa(int(time.Now().UnixNano()))))
	blob := domain.BlobObject{
		StorageKey: "ab/" + hex8(digest[:]), SHA256: digest[:], SizeBytes: 8,
		Durability: durability, LastAccessedAt: now, CreatedAt: now,
	}
	if err := store.CreateBlob(context.Background(), &blob); err != nil {
		t.Fatal(err)
	}
	return blob
}

func hex8(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 16)
	for i := range 8 {
		out[i*2] = digits[b[i]>>4]
		out[i*2+1] = digits[b[i]&0xf]
	}
	return string(out)
}

func attachToDraft(t *testing.T, store *Store, draftID, blobID int64) {
	t.Helper()
	att := domain.DraftAttachment{
		DraftID: draftID, BlobID: blobID, Filename: "a.bin", ContentType: "application/octet-stream",
		SizeBytes: 8, CreatedAt: time.Now().UnixMilli(),
	}
	if err := store.AddDraftAttachment(context.Background(), &att); err != nil {
		t.Fatal(err)
	}
}

func listed(blobs []domain.BlobObject, id int64) bool {
	for _, blob := range blobs {
		if blob.ID == id {
			return true
		}
	}
	return false
}

func unreferenced(t *testing.T, store *Store) []domain.BlobObject {
	t.Helper()
	// createdBefore far in the future so the grace period does not hide anything
	// these tests are trying to observe; the grace itself is covered separately.
	blobs, err := store.UnreferencedDurableBlobs(context.Background(), time.Now().Add(time.Hour).UnixMilli(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return blobs
}

// TestUnreferencedDurableBlobsReclaimsALoneDraftAttachment is the leak the
// maintenance pass exists to close: a draft is deleted, its attachment rows
// cascade away, and the durable blob they pointed at is now nobody's.
func TestUnreferencedDurableBlobsReclaimsALoneDraftAttachment(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	account, _ := seedAccountMailbox(t, store)
	draft := seedDraft(t, store, account.ID, "draft", 0, nil)
	blob := putBlob(t, store, "durable")
	attachToDraft(t, store, draft.ID, blob.ID)

	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob still referenced by a draft attachment was offered for reclaim")
	}
	if err := store.DeleteDraft(ctx, draft.ID); err != nil {
		t.Fatal(err)
	}
	if !listed(unreferenced(t, store), blob.ID) {
		t.Fatal("deleting the only draft that referenced a blob did not make it reclaimable")
	}
}

// Content-addressed storage means two drafts can share one blob. Deleting one
// of them must not take the other's bytes with it.
func TestUnreferencedDurableBlobsKeepsASharedBlob(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	account, _ := seedAccountMailbox(t, store)
	first := seedDraft(t, store, account.ID, "draft", 0, nil)
	second := seedDraft(t, store, account.ID, "draft", 0, nil)
	blob := putBlob(t, store, "durable")
	attachToDraft(t, store, first.ID, blob.ID)
	attachToDraft(t, store, second.ID, blob.ID)

	if err := store.DeleteDraft(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob still referenced by a second draft was offered for reclaim")
	}
	if err := store.DeleteDraft(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if !listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob with no remaining draft attachments was not offered for reclaim")
	}
}

// 'unknown' is terminal and the bytes it needed to send may already have been
// accepted by the server, so they have to stay on disk for a human to inspect
// or resend. The draft_attachments row lives as long as the draft does.
func TestUnreferencedDurableBlobsKeepsUnknownDraftBytes(t *testing.T) {
	store := openTestStore(t)
	account, _ := seedAccountMailbox(t, store)
	draft := seedDraft(t, store, account.ID, "unknown", 0, nil)
	blob := putBlob(t, store, "durable")
	attachToDraft(t, store, draft.ID, blob.ID)

	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob referenced by an 'unknown' draft was offered for reclaim")
	}
}

// attachments.blob_id is ON DELETE SET NULL. A reclaim that only checked
// draft_attachments would succeed, the database would silently null the
// attachment's blob_id, the file would be gone, and a later download of that
// inbox attachment would fail with nothing in the log pointing at the sweep.
func TestUnreferencedDurableBlobsKeepsInboxAttachmentBytes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	account, mailbox := seedAccountMailbox(t, store)
	now := time.Now().UnixMilli()
	messageID := seedMessage(t, store, account.ID, mailbox.ID, 1, "with file", "incoming", false, now)
	blob := putBlob(t, store, "durable")
	blobID := blob.ID
	att := domain.Attachment{
		MessageID: messageID, PartID: "1", Filename: "a.bin", ContentType: "application/octet-stream",
		Disposition: "attachment", SizeBytes: 8, FetchState: "ready", BlobID: &blobID,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := store.BatchUpsertAttachments(ctx, []domain.Attachment{att}); err != nil {
		t.Fatal(err)
	}

	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob referenced by attachments.blob_id was offered for reclaim")
	}
}

// messages.raw_blob_id is the same SET NULL trap, for the raw RFC822 copy.
func TestUnreferencedDurableBlobsKeepsRawMessageBytes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	account, mailbox := seedAccountMailbox(t, store)
	now := time.Now().UnixMilli()
	messageID := seedMessage(t, store, account.ID, mailbox.ID, 1, "raw body", "incoming", false, now)
	blob := putBlob(t, store, "durable")
	blobID := blob.ID
	if err := store.UpdateMessageBody(ctx, messageID, "text", "<p>html</p>", "snip", &blobID); err != nil {
		t.Fatal(err)
	}

	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob referenced by messages.raw_blob_id was offered for reclaim")
	}
}

func TestUnreferencedDurableBlobsIgnoresTheCacheTier(t *testing.T) {
	store := openTestStore(t)
	cached := putBlob(t, store, "cache")
	if listed(unreferenced(t, store), cached.ID) {
		t.Fatal("a cache-tier blob was offered to the durable reclaim pass")
	}
}

func TestUnreferencedDurableBlobsHonoursTheGraceWindow(t *testing.T) {
	store := openTestStore(t)
	blob := putBlob(t, store, "durable")
	// createdBefore in the past of the blob's created_at: the grace window has
	// not elapsed, so even an unreferenced durable blob is not yet a candidate.
	blobs, err := store.UnreferencedDurableBlobs(context.Background(), blob.CreatedAt, 100)
	if err != nil {
		t.Fatal(err)
	}
	if listed(blobs, blob.ID) {
		t.Fatal("a blob created at the cutoff was offered for reclaim; the predicate is created_at < cutoff")
	}
}

func TestUnreferencedDurableBlobsCapsTheBatch(t *testing.T) {
	store := openTestStore(t)
	for range 5 {
		putBlob(t, store, "durable")
	}
	blobs, err := store.UnreferencedDurableBlobs(context.Background(), time.Now().Add(time.Hour).UnixMilli(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(blobs) != 2 {
		t.Fatalf("limit 2 returned %d blobs", len(blobs))
	}
}

func TestUnreferencedDurableBlobsKeepsTempMessageBytes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	res, err := store.sqlDB.ExecContext(ctx, `INSERT INTO temp_domains
		(domain, base_domain, kind, ingress, status, created_at, updated_at)
		VALUES ('example.com', 'example.com', 'exact', 'direct', 'active', ?, ?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	domainID, _ := res.LastInsertId()

	res, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_mailboxes
		(domain_id, local_part, address, source, label, expires_at, created_at, updated_at)
		VALUES (?, 'test', 'test@example.com', 'manual', 'Test', ?, ?, ?)`,
		domainID, now+1800000, now, now)
	if err != nil {
		t.Fatal(err)
	}
	mailboxID, _ := res.LastInsertId()

	blob := putBlob(t, store, "durable")
	_, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_messages
		(mailbox_id, dedupe_key, rfc_message_id, envelope_from, sender, from_json, recipients, subject, snippet, body_text, body_html, raw_blob_id, size_bytes, ingress, is_read, loop_detected, received_at, created_at)
		VALUES (?, X'aabbccdd', '<t1@example.com>', 'from@example.com', 'Sender', '[]', 'test@example.com', 'Subject', 'Snippet', 'Text', '<p>Html</p>', ?, 100, 'webhook', 0, 0, ?, ?)`,
		mailboxID, blob.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}

	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("a blob referenced by temp_messages.raw_blob_id was offered for reclaim")
	}
}

func TestDeleteUnreferencedBlobAtomicallySkipsIfReferenced(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	blob := putBlob(t, store, "durable")

	// Candidate was selected before reference was added. Now reference it in temp_messages.
	res, err := store.sqlDB.ExecContext(ctx, `INSERT INTO temp_domains
		(domain, base_domain, kind, ingress, status, created_at, updated_at)
		VALUES ('example.com', 'example.com', 'exact', 'direct', 'active', ?, ?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	domainID, _ := res.LastInsertId()

	res, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_mailboxes
		(domain_id, local_part, address, source, label, expires_at, created_at, updated_at)
		VALUES (?, 'test', 'test@example.com', 'manual', 'Test', ?, ?, ?)`,
		domainID, now+1800000, now, now)
	if err != nil {
		t.Fatal(err)
	}
	mailboxID, _ := res.LastInsertId()

	_, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_messages
		(mailbox_id, dedupe_key, rfc_message_id, envelope_from, sender, from_json, recipients, subject, snippet, body_text, body_html, raw_blob_id, size_bytes, ingress, is_read, loop_detected, received_at, created_at)
		VALUES (?, X'11223344', '<t2@example.com>', 'from@example.com', 'Sender', '[]', 'test@example.com', 'Subject', 'Snippet', 'Text', '<p>Html</p>', ?, 100, 'webhook', 0, 0, ?, ?)`,
		mailboxID, blob.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}

	deleted, err := store.DeleteUnreferencedBlob(ctx, blob.ID)
	if err != nil {
		t.Fatalf("DeleteUnreferencedBlob returned error: %v", err)
	}
	if deleted {
		t.Fatal("DeleteUnreferencedBlob returned true for a newly-referenced blob")
	}

	// Ensure blob row still exists in DB
	stored, err := store.GetBlob(ctx, blob.ID)
	if err != nil {
		t.Fatalf("GetBlob failed: %v", err)
	}
	if stored.ID != blob.ID {
		t.Fatalf("expected stored blob id %d, got %d", blob.ID, stored.ID)
	}
}

// TestOrphanSweepKeepsAGatewayMessageBlob is the regression guard for a real hazard:
// the unified tenant gateway records its raw MIME blob id in gw_messages, and the
// orphan sweep predates that table. Without the gw_messages clause the sweep sees a
// live gateway message's blob as unreferenced, deletes the row, then the file — the
// message row survives and its download 404s.
func TestOrphanSweepKeepsAGatewayMessageBlob(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	blob := putBlob(t, store, "durable")

	if err := store.EnsureTenant(ctx, "gw-owner", "official", now); err != nil {
		t.Fatal(err)
	}
	mailbox := domain.TenantMailbox{
		OwnerID: "gw-owner", DomainID: 1, Address: "gw@temp.example", Status: "receiving",
		MaxMessages: 3, CreatedAtMs: now, AcceptUntilMs: now + 1000, ReadUntilMs: now + 2000,
		OfflineReadLeaseUntilMs: now + 1000, PolicyVersion: "p", EntitlementSource: "free_daily", Revision: 1,
	}
	created, err := store.CreateTenantMailbox(ctx, mailbox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitInboundDelivery(ctx, domain.InboundDelivery{
		OwnerID: "gw-owner", MailboxID: created.ID, DeliveryID: "d1",
		BodyDigest: "digest", RecipientDig: "rcpt", MaxMessages: 3, ClosedReadOnlyMs: 600000,
		ReceivedAtMs: now, RawBlobID: blob.ID,
	}); err != nil {
		t.Fatal(err)
	}

	// Age the blob past the grace window the sweep applies.
	if _, err := store.sqlDB.ExecContext(ctx,
		"UPDATE blob_objects SET created_at = ? WHERE id = ?", now-2*int64(time.Hour/time.Millisecond), blob.ID,
	); err != nil {
		t.Fatal(err)
	}
	if listed(unreferenced(t, store), blob.ID) {
		t.Fatal("the sweep offered a blob referenced by a live gateway message for reclamation")
	}
	if deleted, err := store.DeleteUnreferencedBlob(ctx, blob.ID); err != nil {
		t.Fatal(err)
	} else if deleted {
		t.Fatal("DeleteUnreferencedBlob removed a blob a gateway message still references")
	}
}
