//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// InboundReceipt returns the recorded decision for an ingress delivery_id. A
// redelivery is answered from here rather than being counted again (§9.4).
func (s *Store) InboundReceipt(ctx context.Context, ownerID, deliveryID string) (domain.InboundReceipt, error) {
	var r domain.InboundReceipt
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT id, owner_id, delivery_id, mailbox_id, message_id, recipient_digest, body_digest, outcome, received_at_ms
		 FROM gw_inbound_receipts WHERE owner_id = ? AND delivery_id = ?`,
		ownerID, deliveryID,
	).Scan(&r.ID, &r.OwnerID, &r.DeliveryID, &r.MailboxID, &r.MessageID, &r.RecipientDig, &r.BodyDigest, &r.Outcome, &r.ReceivedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.InboundReceipt{}, ports.NotFoundf("delivery receipt not found")
	}
	if err != nil {
		return domain.InboundReceipt{}, err
	}
	return r, nil
}

// CommitInboundDelivery performs the whole three-message commit in one
// transaction: dedupe lookup, conditional counter bump, receipt, outbox event.
// SQLite serialises writers through writeMu, so the conditional UPDATE is the
// only concurrency guard needed; the PostgreSQL backend additionally takes the
// mailbox row lock.
func (s *Store) CommitInboundDelivery(ctx context.Context, d domain.InboundDelivery) (domain.InboundResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return domain.InboundResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, err := receiptTx(ctx, tx, d.OwnerID, d.DeliveryID); err != nil {
		return domain.InboundResult{}, err
	} else if existing != nil {
		// A same delivery_id with different content is an integrity conflict, not
		// a legitimate replay.
		if existing.RecipientDig != d.RecipientDig || existing.BodyDigest != d.BodyDigest {
			return domain.InboundResult{}, ports.Conflictf("delivery_id reused with different content")
		}
		mailbox, err := loadTenantMailboxTx(ctx, tx, d.OwnerID, existing.MailboxID)
		if err != nil {
			return domain.InboundResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return domain.InboundResult{}, err
		}
		return domain.InboundResult{
			Mailbox:   mailbox,
			MessageID: existing.MessageID,
			Accepted:  existing.Outcome == domain.ReceiptAccepted,
			Replayed:  true,
		}, nil
	}

	// Content dedup: the same message re-presented under a different delivery id is
	// one message, not a second slot (§9.4). It is checked after the delivery-id
	// receipt (which is the primary key) and before touching the counter.
	if d.DedupKey != "" {
		var existingMailboxID, existingMessageID int64
		err := tx.QueryRowContext(ctx,
			`SELECT mailbox_id, id FROM gw_messages WHERE mailbox_id = ? AND dedup_key = ?`,
			d.MailboxID, d.DedupKey,
		).Scan(&existingMailboxID, &existingMessageID)
		switch {
		case err == nil:
			mailbox, loadErr := loadTenantMailboxTx(ctx, tx, d.OwnerID, d.MailboxID)
			if loadErr != nil {
				return domain.InboundResult{}, loadErr
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return domain.InboundResult{}, commitErr
			}
			return domain.InboundResult{Mailbox: mailbox, MessageID: existingMessageID, Accepted: true, Replayed: true}, nil
		case errors.Is(err, sql.ErrNoRows):
			// Not seen by content: continue to the accept path.
		default:
			return domain.InboundResult{}, err
		}
	}

	// Conditional acceptance: the window must still be open, the mailbox must be
	// receiving, and the count must be below the limit. Advance the counter and
	// close reception when the third message lands, all in one statement.
	var count int
	err = tx.QueryRowContext(ctx,
		`UPDATE gw_mailboxes
		 SET accepted_message_count = accepted_message_count + 1,
		     status = CASE WHEN accepted_message_count + 1 >= max_messages THEN 'closed' ELSE status END
		 WHERE id = ? AND owner_id = ?
		   AND status = 'receiving'
		   AND accepted_message_count < max_messages
		   AND ? < accept_until_ms
		 RETURNING accepted_message_count`,
		d.MailboxID, d.OwnerID, d.ReceivedAtMs,
	).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		// The mailbox cannot receive: record the rejection so the delivery is not
		// retried forever, then return the current state.
		mailbox, loadErr := loadTenantMailboxTx(ctx, tx, d.OwnerID, d.MailboxID)
		if loadErr != nil {
			return domain.InboundResult{}, loadErr
		}
		if _, insErr := tx.ExecContext(ctx,
			`INSERT INTO gw_inbound_receipts
			 (owner_id, delivery_id, mailbox_id, message_id, recipient_digest, body_digest, outcome, received_at_ms)
			 VALUES (?, ?, ?, 0, ?, ?, 'rejected', ?)
			 ON CONFLICT (owner_id, delivery_id) DO NOTHING`,
			d.OwnerID, d.DeliveryID, d.MailboxID, d.RecipientDig, d.BodyDigest, d.ReceivedAtMs,
		); insErr != nil {
			return domain.InboundResult{}, insErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return domain.InboundResult{}, commitErr
		}
		return domain.InboundResult{Mailbox: mailbox, Accepted: false}, nil
	}
	if err != nil {
		return domain.InboundResult{}, err
	}

	var messageID int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO gw_messages
			 (owner_id, mailbox_id, dedup_key, from_addr, to_addr, subject, snippet, otp_codes,
			  attachments_json, body_text, body_html, received_at_ms, revision, raw_blob_id,
			  content_bytes)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?) RETURNING id`,
		d.OwnerID, d.MailboxID, messageDedupKey(d), d.FromAddr, d.ToAddr, d.Subject, d.Snippet,
		otpCodesJSON(d.OTPCodes), defaultJSONArray(d.AttachmentsJSON), d.BodyText, d.BodyHTML,
		d.ReceivedAtMs, d.RawBlobID, d.ContentBytes,
	).Scan(&messageID); err != nil {
		return domain.InboundResult{}, err
	}

	// Third message: closing reception shortens the read window to the actual
	// close point + the read-only window, never the original accept_until window.
	closed := count >= d.MaxMessages
	if closed {
		readUntil := d.ReceivedAtMs + d.ClosedReadOnlyMs
		if _, err := tx.ExecContext(ctx,
			`UPDATE gw_mailboxes
			 SET status = 'closed', read_until_ms = CASE WHEN read_until_ms > ? THEN ? ELSE read_until_ms END,
			     revision = revision + 1
			 WHERE id = ? AND owner_id = ?`,
			readUntil, readUntil, d.MailboxID, d.OwnerID,
		); err != nil {
			return domain.InboundResult{}, err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO gw_inbound_receipts
		 (owner_id, delivery_id, mailbox_id, message_id, recipient_digest, body_digest, outcome, received_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, 'accepted', ?)`,
		d.OwnerID, d.DeliveryID, d.MailboxID, messageID, d.RecipientDig, d.BodyDigest, d.ReceivedAtMs,
	); err != nil {
		return domain.InboundResult{}, err
	}

	// Durable outbox event in the same transaction: a broadcast can only follow a
	// committed accept, so the client never sees "third message arrived" for a
	// transaction that later rolled back (§9.4). The id comes back so the caller can
	// mark it delivered after it publishes, which is what keeps the fast in-process
	// broadcast and this durable row from announcing the same message twice.
	//
	// resource_revision carries the message id, not a mailbox revision: for an append-only
	// resource the newly appended item is the change, and it is what lets a replayed event
	// carry the same two identifiers a live one does (see domain.InboundEvent).
	var eventID int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO gw_event_outbox (owner_id, kind, resource_id, resource_revision, occurred_at_ms)
		 VALUES (?, ?, ?, ?, ?) RETURNING id`,
		d.OwnerID, eventKindReceived, d.MailboxID, messageID, d.ReceivedAtMs,
	).Scan(&eventID); err != nil {
		return domain.InboundResult{}, err
	}

	mailbox, err := loadTenantMailboxTx(ctx, tx, d.OwnerID, d.MailboxID)
	if err != nil {
		return domain.InboundResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.InboundResult{}, err
	}
	return domain.InboundResult{
		Mailbox:         mailbox,
		MessageID:       messageID,
		Accepted:        true,
		ClosedReception: closed,
		OutboxEventID:   eventID,
	}, nil
}

// eventKindReceived is the outbox event a committed inbound delivery appends.
// The outbox carries no content — only the resource identity and revision.
//
// The value is the name the client receives, not an internal one. It is the same
// constant the in-process broadcast publishes, because a replayed event that spelled the
// kind differently would be delivered and then filtered out by the client's allowlist —
// functionally the same as never delivering it, and much harder to notice.
const eventKindReceived = ports.EventNameMailReceived

func receiptTx(ctx context.Context, tx *sql.Tx, ownerID, deliveryID string) (*domain.InboundReceipt, error) {
	var r domain.InboundReceipt
	err := tx.QueryRowContext(ctx,
		`SELECT id, owner_id, delivery_id, mailbox_id, message_id, recipient_digest, body_digest, outcome, received_at_ms
		 FROM gw_inbound_receipts WHERE owner_id = ? AND delivery_id = ?`,
		ownerID, deliveryID,
	).Scan(&r.ID, &r.OwnerID, &r.DeliveryID, &r.MailboxID, &r.MessageID, &r.RecipientDig, &r.BodyDigest, &r.Outcome, &r.ReceivedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// QuotaLedger returns the owner's recorded consumption for a UTC day. Only
// sources with a real ledger row are returned, so "未记录" and "用量为 0" stay
// distinguishable (§16).
func (s *Store) QuotaLedger(ctx context.Context, ownerID, day string) ([]domain.QuotaLedgerRow, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT source, COALESCE(SUM(units), 0)
		 FROM gw_quota_ledger WHERE owner_id = ? AND day = ?
		 GROUP BY source ORDER BY source`,
		ownerID, day,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.QuotaLedgerRow
	for rows.Next() {
		row := domain.QuotaLedgerRow{OwnerID: ownerID, Day: day, Charged: true}
		if err := rows.Scan(&row.Source, &row.Used); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Capacity returns the aggregate counters for a scope, materialising the zero row
// when the scope has never been seen so the caller reads a number rather than
// treating absence as unlimited.
func (s *Store) Capacity(ctx context.Context, scope string) (domain.MailboxCapacity, error) {
	var c domain.MailboxCapacity
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT scope, active_count, active_bytes, version FROM gw_capacity_counters WHERE scope = ?`,
		scope,
	).Scan(&c.Scope, &c.ActiveCount, &c.ActiveBytes, &c.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MailboxCapacity{Scope: scope, Version: 1}, nil
	}
	if err != nil {
		return domain.MailboxCapacity{}, err
	}
	return c, nil
}

// ReleaseMailboxReservation returns a mailbox's reserved bytes to its scope once
// the read window has ended. It is idempotent: a reservation already released at
// an earlier timestamp is left alone, so a repeated cleanup tick cannot return the
// same bytes twice. It never deletes content.
//
// An empty scope releases under the scope the reservation recorded when it was made.
// That is what the reclaimer passes: recomputing the scope from the mailbox (the
// per-domain default) missed every reservation made under a configured shared scope,
// and those slots were never returned.
func (s *Store) ReleaseMailboxReservation(ctx context.Context, ownerID, scope string, mailboxID int64, nowMs int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := releaseReservationTx(ctx, tx, ownerID, scope, mailboxID, nowMs); err != nil {
		return err
	}
	return tx.Commit()
}

// releaseReservationTx gives a mailbox's capacity slot and bytes back inside an existing
// transaction. It is shared by the explicit release, the owner's delete and the purge,
// because the reservation row is removed by the mailbox's ON DELETE CASCADE: deleting a
// mailbox whose reservation was still held, without this, dropped the row and left the
// scope's counters charged forever.
func releaseReservationTx(ctx context.Context, tx *sql.Tx, ownerID, scope string, mailboxID int64, nowMs int64) error {
	var heldScope string
	var bytes int64
	err := tx.QueryRowContext(ctx,
		`UPDATE gw_capacity_reservations SET released_at_ms = ?
		 WHERE mailbox_id = ? AND owner_id = ? AND (? = '' OR scope = ?) AND released_at_ms IS NULL
		 RETURNING scope, bytes`,
		nowMs, mailboxID, ownerID, scope, scope,
	).Scan(&heldScope, &bytes)
	if errors.Is(err, sql.ErrNoRows) {
		// Already released (or never held): nothing to give back.
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE gw_capacity_counters
		 SET active_count = MAX(active_count - 1, 0),
		     active_bytes = MAX(active_bytes - ?, 0),
		     version = version + 1, updated_at_ms = ?
		 WHERE scope = ?`,
		bytes, nowMs, heldScope,
	)
	return err
}

// messageDedupKey picks the value stored in gw_messages.dedup_key: the
// content-derived key when configured, else the delivery id. The delivery id is
// what makes a retry of the *same* delivery idempotent; the content key is what
// makes the same *content* under a new id idempotent.
func messageDedupKey(d domain.InboundDelivery) string {
	if d.DedupKey != "" {
		return d.DedupKey
	}
	return d.DeliveryID
}

// ResolveRecipient maps a recipient address to its mailbox for the ingress path.
// The address column is globally unique, so this returns at most one row and
// leaks nothing about other owners beyond "an address exists" — which the sender
// already knows, having sent to it. Only routing columns are selected.
func (s *Store) ResolveRecipient(ctx context.Context, address string) (domain.TenantMailbox, error) {
	var m domain.TenantMailbox
	err := scanTenantMailbox(
		s.sqlDB.QueryRowContext(ctx,
			`SELECT `+gwMailboxColumns+` FROM gw_mailboxes WHERE address = ?`,
			strings.ToLower(strings.TrimSpace(address)),
		).Scan,
		&m,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TenantMailbox{}, ports.NotFoundf("recipient_unknown")
	}
	if err != nil {
		return domain.TenantMailbox{}, err
	}
	return m, nil
}
