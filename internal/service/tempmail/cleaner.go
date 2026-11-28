package tempmail

import (
	"context"
	"log/slog"
	"time"

	"nexusmail/internal/ports"
)

// Cleaner cleans expired temporary mailboxes, old retention messages, and stale logs.
type Cleaner struct {
	mailboxRepo ports.TempMailboxRepo
	messageRepo ports.TempMessageRepo
	shareRepo   ports.PublicShareRepo
	logRepo     ports.GatewayLogRepo
	pub         ports.Publisher
	interval    time.Duration
	retention   time.Duration
}

func NewCleaner(
	mailboxRepo ports.TempMailboxRepo,
	messageRepo ports.TempMessageRepo,
	shareRepo ports.PublicShareRepo,
	logRepo ports.GatewayLogRepo,
	pub ports.Publisher,
	interval time.Duration,
	retention time.Duration,
) *Cleaner {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	if retention <= 0 {
		retention = 720 * time.Hour // 30 days
	}
	return &Cleaner{
		mailboxRepo: mailboxRepo,
		messageRepo: messageRepo,
		shareRepo:   shareRepo,
		logRepo:     logRepo,
		pub:         pub,
		interval:    interval,
		retention:   retention,
	}
}

func (c *Cleaner) Run(ctx context.Context) {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.Tick(ctx)
		}
	}
}

func (c *Cleaner) Tick(ctx context.Context) {
	now := time.Now().UnixMilli()

	// 1. Delete expired temp mailboxes in batches of up to 200 (max 10 batches)
	for batch := 0; batch < 10; batch++ {
		if ctx.Err() != nil {
			return
		}
		deletedIDs, err := c.mailboxRepo.DeleteExpiredTempMailboxes(ctx, now, 200)
		if err != nil {
			slog.Warn("cleaner: delete expired mailboxes failed", "err", err)
			break
		}
		for _, id := range deletedIDs {
			if c.pub != nil {
				c.pub.Publish(ports.Event{
					Type:       "TEMP_MAILBOX_UPDATED",
					OccurredAt: now,
					Data: map[string]any{
						"mailbox_id": id,
						"change":     "expired",
					},
				})
			}
		}
		if len(deletedIDs) == 0 {
			break
		}
	}

	// 2. Delete expired public shares if repository is present
	if c.shareRepo != nil {
		if _, err := c.shareRepo.DeleteExpiredPublicShares(ctx, now); err != nil {
			slog.Warn("cleaner: delete expired shares failed", "err", err)
		}
	}

	// 3. Delete messages from permanent/pinned mailboxes older than retention
	if c.messageRepo != nil {
		retentionCutoff := now - c.retention.Milliseconds()
		for batch := 0; batch < 10; batch++ {
			if ctx.Err() != nil {
				return
			}
			n, err := c.messageRepo.DeleteExpiredTempMessages(ctx, retentionCutoff, 200)
			if err != nil {
				slog.Warn("cleaner: delete expired retention messages failed", "err", err)
				break
			}
			if n == 0 {
				break
			}
		}
	}

	// 4. Delete system logs older than 7 days
	if c.logRepo != nil {
		logCutoff := now - (7 * 24 * time.Hour).Milliseconds()
		if err := c.logRepo.DeleteGatewayLogsBefore(ctx, logCutoff); err != nil {
			slog.Warn("cleaner: delete old logs failed", "err", err)
		}
	}
}
