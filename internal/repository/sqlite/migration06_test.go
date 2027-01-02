//go:build sqlite_fts5

package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestMigration000006RevertAndReapply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "migration06.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("initial open: %v", err)
	}

	// Verify foreign keys are valid initially.
	var fkErrors []string
	if err := store.db.Raw("PRAGMA foreign_key_check").Scan(&fkErrors).Error; err != nil {
		t.Fatalf("foreign key check: %v", err)
	}
	if len(fkErrors) > 0 {
		t.Fatalf("foreign key violations found: %v", fkErrors)
	}

	// Revert migration 6, and first 32, whose table refers to what 6 made.
	revert(t, store, 32)
	revert(t, store, 6)
	if err := store.Close(); err != nil {
		t.Fatalf("close after revert: %v", err)
	}

	// Re-open: migration 6 should re-apply.
	store, err = Open(path)
	if err != nil {
		t.Fatalf("re-open and re-apply migration 6: %v", err)
	}
	defer store.Close()

	if err := store.db.Raw("PRAGMA foreign_key_check").Scan(&fkErrors).Error; err != nil {
		t.Fatalf("foreign key check after re-apply: %v", err)
	}
	if len(fkErrors) > 0 {
		t.Fatalf("foreign key violations after re-apply: %v", fkErrors)
	}
}

func TestMigration000006FTSIntegrityAndTriggers(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// 1. Insert a temp domain.
	res, err := store.sqlDB.ExecContext(ctx, `INSERT INTO temp_domains
		(domain, base_domain, kind, ingress, status, created_at, updated_at)
		VALUES ('example.com', 'example.com', 'exact', 'direct', 'active', ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("insert temp domain: %v", err)
	}
	domainID, _ := res.LastInsertId()

	// 2. Insert a temp mailbox.
	res, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_mailboxes
		(domain_id, local_part, address, source, label, expires_at, created_at, updated_at)
		VALUES (?, 'test', 'test@example.com', 'manual', 'Test Mailbox', ?, ?, ?)`,
		domainID, now+1800000, now, now)
	if err != nil {
		t.Fatalf("insert temp mailbox: %v", err)
	}
	mailboxID, _ := res.LastInsertId()

	// 3. Put a blob.
	blob := putBlob(t, store, "durable")

	// 4. Insert a temp message.
	res, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_messages
		(mailbox_id, dedupe_key, rfc_message_id, envelope_from, sender, from_json, recipients, subject, snippet, body_text, body_html, raw_blob_id, size_bytes, ingress, is_read, loop_detected, received_at, created_at)
		VALUES (?, X'01020304', '<msg1@example.com>', 'from@example.com', 'Sender Name', '[]', 'test@example.com', 'Hello Subject', 'Hello snippet', 'Body text content', '<p>Body html</p>', ?, 100, 'webhook', 0, 0, ?, ?)`,
		mailboxID, blob.ID, now, now)
	if err != nil {
		t.Fatalf("insert temp message: %v", err)
	}
	messageID, _ := res.LastInsertId()

	// Check FTS integrity for temp_message_fts
	var integrity string
	if err := store.sqlDB.QueryRowContext(ctx, "INSERT INTO temp_message_fts(temp_message_fts) VALUES('integrity-check')").Scan(&integrity); err != nil && err.Error() != "sql: no rows in result set" {
		t.Fatalf("temp_message_fts integrity-check: %v", err)
	}

	// Update message text to trigger temp_messages_fts_au
	_, err = store.sqlDB.ExecContext(ctx, `UPDATE temp_messages SET subject = 'Updated Subject' WHERE id = ?`, messageID)
	if err != nil {
		t.Fatalf("update temp message: %v", err)
	}

	if err := store.sqlDB.QueryRowContext(ctx, "INSERT INTO temp_message_fts(temp_message_fts) VALUES('integrity-check')").Scan(&integrity); err != nil && err.Error() != "sql: no rows in result set" {
		t.Fatalf("temp_message_fts integrity-check after update: %v", err)
	}

	// 5. Insert system log.
	res, err = store.sqlDB.ExecContext(ctx, `INSERT INTO temp_system_logs
		(module, level, action, status, target, message, created_at)
		VALUES ('inbound', 'info', 'accept', 'ok', 'test@example.com', 'Delivered message', ?)`, now)
	if err != nil {
		t.Fatalf("insert temp system log: %v", err)
	}

	// Check FTS integrity for temp_system_log_fts
	if err := store.sqlDB.QueryRowContext(ctx, "INSERT INTO temp_system_log_fts(temp_system_log_fts) VALUES('integrity-check')").Scan(&integrity); err != nil && err.Error() != "sql: no rows in result set" {
		t.Fatalf("temp_system_log_fts integrity-check: %v", err)
	}

	// 6. Delete mailbox (cascade to message, which triggers temp_messages_fts_ad).
	_, err = store.sqlDB.ExecContext(ctx, `DELETE FROM temp_mailboxes WHERE id = ?`, mailboxID)
	if err != nil {
		t.Fatalf("delete temp mailbox: %v", err)
	}

	if err := store.sqlDB.QueryRowContext(ctx, "INSERT INTO temp_message_fts(temp_message_fts) VALUES('integrity-check')").Scan(&integrity); err != nil && err.Error() != "sql: no rows in result set" {
		t.Fatalf("temp_message_fts integrity-check after cascade delete: %v", err)
	}

	// Foreign keys check
	var fkCount int
	row := store.sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check")
	if err := row.Scan(&fkCount); err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	if fkCount > 0 {
		t.Fatalf("foreign key violations after delete: %d", fkCount)
	}
}
