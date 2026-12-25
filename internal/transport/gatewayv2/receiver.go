package gatewayv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"
)

// Receiver turns a verified ingress delivery into a committed message. It owns
// the ordering that makes the accept durable and idempotent (§9.4): bound and hash
// the bytes, write a staging blob and confirm durability, resolve the recipient,
// then commit the message, counter, receipt and outbox in one transaction. Only
// after the commit does it broadcast, so a client can never see a message that a
// later rollback erased.
type Receiver struct {
	verifier    *Verifier
	tenants     ports.GatewayTenantStore
	blobs       ports.BlobStore
	pub         OwnerEventSink
	maxBodySize int64
	// outbox marks the durable event row as delivered once the in-process broadcast has
	// gone out. Without it the row would stay pending and the dispatcher would announce
	// the same message a second time on its next pass, so every event would be delivered
	// twice in the common case.
	outbox ports.OutboxMark
	// liveActivities updates the temporary-mailbox Live Activity after a delivery; nil pushes nothing.
	liveActivities *LiveActivities
	// dedupSecret derives the content-dedup key for a message. It is deliberately
	// not the ingress signing secret (§9.5: 去重派生密钥与传输签名密钥分离): rotating
	// the transport key must not change the dedup key of a delivery already in the
	// spool, and a leaked dedup key must not yield the ability to sign deliveries.
	dedupSecret []byte
	// probeAddress is the inbound self-test's recipient, "" when there is none, and probe keeps when its last
	// message arrived.
	probeAddress string
	probe        InboundProbeStore
}

// InboundProbeStore keeps when the last inbound self-test message arrived: one time, across restarts.
type InboundProbeStore interface {
	RecordInboundProbe(ctx context.Context, atMs int64) error
	// InboundProbeAt returns the last arrival in Unix milliseconds, or 0 when none has arrived.
	InboundProbeAt(ctx context.Context) (int64, error)
}

// ReceiverConfig carries the receiving limits.
type ReceiverConfig struct {
	// MaxBodyBytes bounds the raw message before it is parsed or staged. Defaults
	// to 10 MiB when unset.
	MaxBodyBytes int64
	// DedupSecret derives the content-dedup key. When empty, content dedup is
	// disabled and only the ingress delivery id deduplicates a message — the
	// delivery id is still the primary key either way.
	DedupSecret []byte
	// Outbox is the durable queue the commit appends to. When it is set, the receiver
	// marks the event delivered after publishing it, so the in-process broadcast and the
	// crash-recovery dispatcher do not both announce the same message. Leaving it nil
	// keeps the previous single-delivery behaviour and means the dispatcher will re-announce
	// every event, which is why production composition always supplies it.
	Outbox ports.OutboxMark
	// LiveActivities, when set, is told of every committed delivery so the mailbox's Live Activity follows it.
	LiveActivities *LiveActivities
	// ProbeAddress is the inbound self-test's recipient: mail to exactly this address proves the way in works and is
	// not kept. Empty turns the self-test off. Probe is required with it.
	ProbeAddress string
	Probe        InboundProbeStore
}

// NewReceiver builds a receiver. The tenant store is required: an ingress with
// nowhere to commit must fail loudly at construction rather than accept and drop.
// A nil blob store is allowed only for tests, and it is recorded as such in the
// message: the raw bytes then have no durable home, which is why production
// composition always supplies one.
func NewReceiver(
	verifier *Verifier,
	tenants ports.GatewayTenantStore,
	blobs ports.BlobStore,
	pub OwnerEventSink,
	cfg ReceiverConfig,
) (*Receiver, error) {
	if verifier == nil {
		return nil, errors.New("ingress verifier is required")
	}
	if tenants == nil {
		return nil, errors.New("gateway tenant store is required")
	}
	if cfg.ProbeAddress != "" && cfg.Probe == nil {
		return nil, errors.New("the inbound self-test requires a store for its arrival time")
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 10 << 20
	}
	return &Receiver{
		verifier:       verifier,
		tenants:        tenants,
		blobs:          blobs,
		pub:            pub,
		outbox:         cfg.Outbox,
		liveActivities: cfg.LiveActivities,
		maxBodySize:    cfg.MaxBodyBytes,
		dedupSecret:    cfg.DedupSecret,
		probeAddress:   cfg.ProbeAddress,
		probe:          cfg.Probe,
	}, nil
}

// DeliverResult reports the outcome of one delivery.
type DeliverResult struct {
	DeliveryID string
	MailboxID  int64
	MessageID  int64
	// Accepted is false when the mailbox had already closed or filled; that is a
	// final decision for this delivery, not a failure to retry.
	Accepted bool
	// Replayed is true when the delivery id was answered from its existing receipt.
	Replayed bool
}

// Precheck refuses a delivery whose headers cannot verify, before the caller reads its body, and
// reports whether the headers alone authenticated it (see Verifier.Precheck).
func (r *Receiver) Precheck(headers Headers) (authenticated bool, err error) {
	return r.verifier.Precheck(headers)
}

// Deliver verifies the signed headers and commits the delivery atomically.
// A verification failure is returned before any storage is touched.
func (r *Receiver) Deliver(ctx context.Context, headers Headers, body []byte, nowMs int64) (DeliverResult, error) {
	if int64(len(body)) > r.maxBodySize {
		return DeliverResult{}, ports.TooLargef("payload_too_large: message exceeds %d bytes", r.maxBodySize)
	}
	req, err := r.verifier.Verify(headers, body)
	if err != nil {
		return DeliverResult{}, err
	}

	// The self-test ends here, verified like any delivery. It has no mailbox, so nothing of it reaches a quota, a
	// receipt, a blob or the counts, and only its arrival time is kept. An arrival that cannot be written down is an
	// error, so the sender tries again rather than the self-test failing in silence.
	if r.probeAddress != "" && strings.EqualFold(req.Recipient, r.probeAddress) {
		if err := r.probe.RecordInboundProbe(ctx, nowMs); err != nil {
			return DeliverResult{}, fmt.Errorf("record the inbound self-test: %w", err)
		}
		return DeliverResult{DeliveryID: req.DeliveryID, Accepted: true}, nil
	}

	mailbox, err := r.tenants.ResolveRecipient(ctx, req.Recipient)
	if err != nil {
		return DeliverResult{}, err
	}

	// A closed or full mailbox is a decision, and it is recorded as one: the
	// receipt is written so a redelivery of this exact id is answered from it
	// rather than re-evaluated, and no staging blob is written for a message that
	// will not be stored.
	if !canReceive(mailbox, nowMs) {
		result, err := r.commit(ctx, mailbox, req, deliveryMeta{}, nowMs)
		if err != nil {
			return DeliverResult{}, err
		}
		return r.finish(ctx, req.DeliveryID, result, nowMs), nil
	}

	// The mailbox's own byte ceiling decides whether this message is receivable (§9.1, DEC-32). It is
	// checked against the raw size before parsing, so an over-size message costs a comparison rather
	// than a full parse — and so the refusal is reportable with the ceiling that caused it, which is
	// what lets a sender understand why a paid tier's larger limit still refused their message.
	//
	// This is the ceiling that made DEC-32 unimplemented before: the tier promises 8 MiB for paid
	// against 2 MiB for free, and a single global parser constant delivered the same limit to both.
	maxMessage := mailbox.MaxMessageBytes
	if maxMessage <= 0 {
		// An unwritten ceiling on a mailbox row (pre-migration, or a partial write) falls back to the
		// service default rather than to "unlimited": an absent bound must not become a way to bypass
		// it, which is the same rule the stored columns and the parser's Limits follow.
		maxMessage = tempmail.DefaultMaxMessageBytes
	}
	if int64(len(body)) > maxMessage {
		// 413 rather than 400: the sender must read this as a final answer about the message's size. A 400
		// reads as "your request was malformed", and the ingress Worker spooled and retried those.
		return DeliverResult{}, ports.TooLargef("message_too_large: message exceeds %d bytes", maxMessage)
	}

	// Parse before staging, so a message that cannot be parsed is refused without
	// leaving an unreferenced blob behind. The parse error is neither echoed nor
	// logged: the MIME libraries quote the offending line, which can be the very
	// line carrying the OTP or Subject. Only the stage that failed is recorded.
	parsed, err := nexusmail.ParseWithLimits(bytes.NewReader(body), nexusmail.Limits{
		MessageBytes: maxMessage,
		PartBytes:    maxAttachmentBytesOf(mailbox),
	})
	if err != nil {
		slog.Warn("gateway ingress rejected a malformed message",
			"delivery_id", req.DeliveryID, "code", "malformed_mime", "stage", nexusmail.ParseStage(err))
		return DeliverResult{}, ports.Invalidf("malformed_mime")
	}

	// The parser skips attachment bodies, so their decoded sizes are measured here, against the
	// mailbox's per-attachment ceiling and, with the text and HTML, its per-message content budget
	// (§9.1). A message over either is refused as a final answer, like an oversized raw message.
	attachments, _ := nexusmail.ListAttachments(bytes.NewReader(body))
	contentBytes, err := checkDecodedContent(parsed, attachments, maxMessage, maxAttachmentBytesOf(mailbox))
	if err != nil {
		return DeliverResult{}, err
	}
	meta := contentMeta(req, parsed, attachments)
	meta.contentBytes = contentBytes
	if r.blobs != nil {
		blob, err := r.blobs.Put(ctx, bytes.NewReader(body), "durable")
		if err != nil {
			return DeliverResult{}, fmt.Errorf("stage inbound blob: %w", err)
		}
		meta.blobID = blob.ID
	}

	result, err := r.commit(ctx, mailbox, req, meta, nowMs)
	if err != nil {
		return DeliverResult{}, err
	}
	delivered := r.finish(ctx, req.DeliveryID, result, nowMs)
	if result.Accepted && !result.Replayed && r.liveActivities != nil {
		code := ""
		if len(meta.otpCodes) > 0 {
			code = meta.otpCodes[0]
		}
		r.liveActivities.Arrived(result.Mailbox, meta.sender, code)
	}
	return delivered, nil
}

// deliveryMeta is what the parse yields for the stored message, plus the staging blob it names. The body,
// snippet, codes and attachment list are derived here once, at accept time, because the read path serves them
// from the row and never parses the blob. Before they were carried, every message read back with an empty body.
type deliveryMeta struct {
	subject   string
	sender    string
	recipient string
	snippet   string
	text      string
	// html is the parser's sanitized HTML: scripts, handlers and remote resources are already gone.
	html            string
	otpCodes        []string
	attachmentsJSON string
	blobID          int64
	// contentBytes is the decoded size of the parsed message, measured rather than assumed.
	// It is recorded on the delivery so the stored mailbox reports what it actually holds;
	// before this it was always zero, which left occupancy unmeasurable even though §9.1
	// bounds it and the paid tier's whole value proposition is bytes.
	contentBytes int64
}

// maxAttachmentBytesOf is the mailbox's per-part ceiling, falling back to the service default for an
// unwritten value. The parser's part ceiling bounds one decoded body, so this is also what stops a
// single attachment from consuming the whole message budget.
// maxAttachmentsPerMessage is §9.1's attachment count per message.
const maxAttachmentsPerMessage = 10

// checkDecodedContent returns the decoded bytes a message occupies (text, HTML and attachments),
// or a too-large error when one attachment is over the mailbox's ceiling, there are more than
// maxAttachmentsPerMessage, or the total is over the message budget.
func checkDecodedContent(parsed nexusmail.Parsed, attachments []nexusmail.AttachmentHeader, maxMessage, maxAttachment int64) (int64, error) {
	if len(attachments) > maxAttachmentsPerMessage {
		return 0, ports.TooLargef("too_many_attachments: a message may carry at most %d attachments", maxAttachmentsPerMessage)
	}
	total := parsed.DecodedBytes
	for _, attachment := range attachments {
		if attachment.SizeBytes > maxAttachment {
			return 0, ports.TooLargef("attachment_too_large: an attachment exceeds %d bytes", maxAttachment)
		}
		total += attachment.SizeBytes
	}
	if total > maxMessage {
		return 0, ports.TooLargef("message_too_large: decoded content exceeds %d bytes", maxMessage)
	}
	return total, nil
}

func maxAttachmentBytesOf(mailbox domain.TenantMailbox) int64 {
	if mailbox.MaxAttachmentBytes > 0 {
		return mailbox.MaxAttachmentBytes
	}
	return tempmail.DefaultMaxAttachmentBytes
}

// canReceive reports whether the mailbox would accept a new message right now,
// using the same conditions the store's conditional update enforces. It exists to
// avoid staging a blob for a message that will be refused, not to replace the
// store's check — the store re-evaluates under its own lock.
func canReceive(mailbox domain.TenantMailbox, nowMs int64) bool {
	return mailbox.Status == "receiving" &&
		nowMs < mailbox.AcceptUntilMs &&
		mailbox.AcceptedMessageCount < mailbox.MaxMessages
}

// commit runs the single atomic store transaction for this delivery.
func (r *Receiver) commit(ctx context.Context, mailbox domain.TenantMailbox, req IngressRequest, meta deliveryMeta, nowMs int64) (domain.InboundResult, error) {
	dedupKey := ""
	if len(r.dedupSecret) > 0 {
		// A derivation failure is a configuration fault (a short secret), and it must
		// not silently downgrade to delivery-id-only dedup: the caller asked for
		// content dedup by configuring a secret.
		key, err := tempmail.DeriveDedupKey(r.dedupSecret, mailbox.ID, req.Recipient, req.BodyHash)
		if err != nil {
			return domain.InboundResult{}, err
		}
		dedupKey = key
	}
	return r.tenants.CommitInboundDelivery(ctx, domain.InboundDelivery{
		OwnerID:    mailbox.OwnerID,
		MailboxID:  mailbox.ID,
		DeliveryID: req.DeliveryID,
		BodyDigest: req.BodyHash,
		// The recipient digest is derived from the resolved address, so a delivery
		// id re-presented for a different recipient is a conflict rather than a
		// replay.
		RecipientDig: RecipientDigest(req.Recipient),
		DedupKey:     dedupKey,
		MaxMessages:  mailbox.MaxMessages,
		// The read-only window is the service's policy, not the caller's: the
		// ingress must not be able to widen how long a closed mailbox stays readable.
		ClosedReadOnlyMs: tempmail.ClosedReadOnlyMillis,
		ReceivedAtMs:     nowMs,
		FromAddr:         meta.sender,
		ToAddr:           meta.recipient,
		Subject:          meta.subject,
		Snippet:          meta.snippet,
		OTPCodes:         meta.otpCodes,
		BodyText:         meta.text,
		BodyHTML:         meta.html,
		AttachmentsJSON:  meta.attachmentsJSON,
		RawBlobID:        meta.blobID,
		ContentBytes:     meta.contentBytes,
	})
}

// contentMeta derives what is stored for a parsed delivery. The sender shown is the From header when the
// message has one: the envelope sender of forwarded mail is often a bounce address, and it stays the fallback.
func contentMeta(req IngressRequest, parsed nexusmail.Parsed, attachments []nexusmail.AttachmentHeader) deliveryMeta {
	sender := strings.TrimSpace(req.Sender)
	if len(parsed.From) > 0 && parsed.From[0] != nil {
		sender = parsed.From[0].String()
	}
	var codes []string
	if code, ok := nexusmail.DetectOTP(parsed.Subject, parsed.Text, parsed.HTML); ok && code != "" {
		codes = []string{code}
	}
	return deliveryMeta{
		subject:         parsed.Subject,
		sender:          sender,
		recipient:       req.Recipient,
		snippet:         parsed.Snippet,
		text:            parsed.Text,
		html:            parsed.HTML,
		otpCodes:        codes,
		attachmentsJSON: attachmentsJSONFor(attachments),
		contentBytes:    parsed.DecodedBytes,
	}
}

// attachmentsJSONFor lists a message's attachments in the shape the read path serves. The id is the position,
// which is the index the download extracts by (AttachmentBodies walks the parts in the same order).
func attachmentsJSONFor(headers []nexusmail.AttachmentHeader) string {
	items := make([]attachmentJSON, 0, len(headers))
	for i, h := range headers {
		items = append(items, attachmentJSON{
			ID: strconv.Itoa(i), Filename: h.Filename, ContentType: h.ContentType, SizeBytes: h.SizeBytes, CID: h.ContentID,
		})
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// finish broadcasts only after a successful commit and maps the store result to
// the transport-facing shape.
func (r *Receiver) finish(ctx context.Context, deliveryID string, result domain.InboundResult, nowMs int64) DeliverResult {
	if result.Accepted && !result.Replayed && r.pub != nil {
		// The event carries identifiers and time only: an event with no content cannot leak
		// it through a log, a queue or a stale subscriber. It is built by the shared
		// constructor so the live broadcast and a replayed one carry the same payload.
		//
		// The owner is the mailbox the commit just touched, taken from the store's own result
		// rather than from the constructor: the receiver learns who owns the mailbox only once
		// the delivery has resolved it. An empty owner is dropped by publishToOwner, so the
		// fail-closed rule still holds — an event that cannot name its owner is never broadcast.
		publishToOwner(r.pub, result.Mailbox.OwnerID,
			ports.InboundEvent(result.Mailbox.ID, result.MessageID, nowMs))
		// The mark comes after the publish, never before. The durable row exists so a
		// crash between the commit and this point is recoverable, so the window must
		// stay on the side that costs a duplicate: marking first would let a process
		// that died before publishing leave a row that claims it had been announced.
		if r.outbox != nil && result.OutboxEventID != 0 {
			if err := r.outbox.MarkOutboxDispatched(ctx, result.OutboxEventID, nowMs); err != nil {
				// Not fatal to the delivery: the event has already reached the owner, and
				// the dispatcher will re-announce it after the lease, which a client
				// recovers from. Logged because a store that cannot record delivery is a
				// problem on its own.
				slog.Warn("gateway ingress published an event but could not mark it delivered",
					"mailbox_id", result.Mailbox.ID, "event_id", result.OutboxEventID, "err", err)
			}
		}
	}
	if result.ClosedReception {
		slog.Info("gateway ingress closed mailbox reception at the message limit",
			"mailbox_id", result.Mailbox.ID, "accepted", result.Mailbox.AcceptedMessageCount)
	}
	return DeliverResult{
		DeliveryID: deliveryID,
		MailboxID:  result.Mailbox.ID,
		MessageID:  result.MessageID,
		Accepted:   result.Accepted,
		Replayed:   result.Replayed,
	}
}

// RecipientDigest is a stable, non-reversible digest of a routing recipient, so a
// receipt records which address a delivery id was for without storing the address
// twice.
func RecipientDigest(address string) string {
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:])
}
