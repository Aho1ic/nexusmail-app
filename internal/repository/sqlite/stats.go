package sqlite

import (
	"context"

	"nexusmail/internal/ports"
)

// storeCounts are what StoreStats counts, with the words for it.
var storeCounts = []struct{ name, query string }{
	{"messages", `SELECT COUNT(*) FROM messages`},
	{"drafts waiting to be sent", `SELECT COUNT(*) FROM drafts WHERE status IN ('queued', 'sending', 'retry_wait')`},
	{"drafts not sent", `SELECT COUNT(*) FROM drafts WHERE status = 'failed'`},
	{"drafts that may have been sent", `SELECT COUNT(*) FROM drafts WHERE status = 'unknown'`},
	{"temporary domains", `SELECT COUNT(*) FROM temp_domains`},
	{"temporary mailboxes", `SELECT COUNT(*) FROM temp_mailboxes`},
	{"temporary messages", `SELECT COUNT(*) FROM temp_messages`},
	{"rules switched on", `SELECT COUNT(*) FROM mail_policies WHERE enabled = 1`},
	{"rule actions to be tried again", `SELECT COUNT(*) FROM policy_retries`},
	{"shares", `SELECT COUNT(*) FROM public_shares`},
	{"sign-in codes", `SELECT COUNT(*) FROM sign_in_code`},
	{"access tokens", `SELECT COUNT(*) FROM api_tokens`},
}

func (s *Store) StoreStats(ctx context.Context) (ports.StoreStats, error) {
	var stats ports.StoreStats
	err := s.sqlDB.QueryRowContext(ctx, `SELECT (SELECT COALESCE(MAX(version), 0) FROM schema_migrations),
		(SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()),
		COUNT(*), COALESCE(SUM(size_bytes), 0) FROM blob_objects`).Scan(&stats.Schema, &stats.Bytes, &stats.Blobs, &stats.BlobBytes)
	if err != nil {
		return stats, err
	}
	for _, item := range storeCounts {
		count := ports.StoreCount{Name: item.name}
		if err := s.sqlDB.QueryRowContext(ctx, item.query).Scan(&count.Count); err != nil {
			return stats, err
		}
		stats.Counts = append(stats.Counts, count)
	}
	return stats, nil
}
