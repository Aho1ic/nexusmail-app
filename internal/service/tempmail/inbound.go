package tempmail

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
)

// InboundEnvelope describes recipient and sender metadata provided by the transport.
type InboundEnvelope struct {
	From    string
	To      []string
	Ingress string // webhook | deliver | lmtp
}

// InboundPipe processes incoming messages from webhook, deliver, or LMTP.
type InboundPipe struct {
	mailboxRepo     ports.TempMailboxRepo
	domainRepo      ports.TempDomainRepo
	messageRepo     ports.TempMessageRepo
	logRepo         ports.GatewayLogRepo
	blobStore       ports.BlobStore
	pub             ports.Publisher
	policyQueue     func(domain.TempMessage)
	maxInboundBytes int64
	instanceID      string
	defaultTTL      time.Duration

	// Concurrency and rate limiting
	sem       chan struct{}
	rateMu    sync.Mutex
	rateLimit map[string]*rateBucket
}

type rateBucket struct {
	tokens     float64
	lastRefill time.Time
}

func NewInboundPipe(
	mailboxRepo ports.TempMailboxRepo,
	domainRepo ports.TempDomainRepo,
	messageRepo ports.TempMessageRepo,
	logRepo ports.GatewayLogRepo,
	blobStore ports.BlobStore,
	pub ports.Publisher,
	policyQueue func(domain.TempMessage),
	maxInboundBytes int64,
	instanceID string,
	defaultTTL time.Duration,
) *InboundPipe {
	if maxInboundBytes <= 0 {
		maxInboundBytes = 10 << 20 // 10 MiB
	}
	if defaultTTL <= 0 {
		defaultTTL = 30 * time.Minute
	}
	return &InboundPipe{
		mailboxRepo:     mailboxRepo,
		domainRepo:      domainRepo,
		messageRepo:     messageRepo,
		logRepo:         logRepo,
		blobStore:       blobStore,
		pub:             pub,
		policyQueue:     policyQueue,
		maxInboundBytes: maxInboundBytes,
		instanceID:      instanceID,
		defaultTTL:      defaultTTL,
		sem:             make(chan struct{}, 8),
		rateLimit:       make(map[string]*rateBucket),
	}
}

func (p *InboundPipe) Accept(ctx context.Context, env InboundEnvelope, rawReader io.Reader) ([]ports.TempIngestResult, error) {
	now := time.Now().UnixMilli()

	// 1. Normalize recipients (max 50)
	recipients := make([]string, 0, min(len(env.To), 50))
	for _, addr := range env.To {
		cleaned := strings.TrimSpace(strings.ToLower(addr))
		cleaned = strings.Trim(cleaned, "<>")
		if cleaned != "" {
			recipients = append(recipients, cleaned)
		}
		if len(recipients) >= 50 {
			break
		}
	}
	if len(recipients) == 0 {
		return nil, ports.Invalidf("address_invalid: recipient required")
	}

	// 2. Read raw bytes up to maxInboundBytes+1 for limit check
	limitedReader := io.LimitReader(rawReader, p.maxInboundBytes+1)
	rawBytes, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, err
	}
	if int64(len(rawBytes)) > p.maxInboundBytes {
		return nil, ports.TooLargef("payload_too_large")
	}

	// 3. Acquire parse semaphore with context cancellation
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// 4. Rate limit check per recipient domain (default 600/min)
	for _, rcpt := range recipients {
		parts := strings.Split(rcpt, "@")
		if len(parts) == 2 {
			if !p.allowDomainRate(parts[1], 600, time.Minute) {
				// A full bucket is a reason to come back later, which is what 429 (and
				// LMTP 451) tells a sender; 409 read as a final answer about state.
				return nil, ports.Exhaustedf("rate_limited")
			}
		}
	}

	// 5. Lookup mailboxes or catch-all auto-create
	liveMap, err := p.mailboxRepo.LookupLiveTempMailboxes(ctx, recipients, now)
	if err != nil {
		return nil, err
	}

	matchedMailboxes := make(map[string]domain.TempMailbox)
	for _, rcpt := range recipients {
		if mb, ok := liveMap[rcpt]; ok {
			matchedMailboxes[rcpt] = mb
		} else {
			// Check domain catch-all
			parts := strings.Split(rcpt, "@")
			if len(parts) == 2 {
				dom, err := p.domainRepo.GetTempDomainByName(ctx, parts[1])
				if err == nil && catchAllOpen(dom) {
					// Auto create catch-all mailbox
					exp := now + p.defaultTTL.Milliseconds()
					newMb := domain.TempMailbox{
						DomainID:  dom.ID,
						LocalPart: parts[0],
						Address:   rcpt,
						Source:    "catch_all",
						Label:     "Catch-all auto",
						ExpiresAt: &exp,
						CreatedAt: now,
						UpdatedAt: now,
					}
					if createErr := p.mailboxRepo.CreateTempMailbox(ctx, &newMb); createErr == nil {
						matchedMailboxes[rcpt] = newMb
					} else {
						// Concurrent creation: reload
						if reloaded, reloadErr := p.mailboxRepo.GetTempMailboxByAddress(ctx, rcpt); reloadErr == nil {
							matchedMailboxes[rcpt] = reloaded
						}
					}
				}
			}
		}
	}

	if len(matchedMailboxes) == 0 {
		return nil, ports.NotFoundf("recipient_unknown")
	}

	// 6. Write to durable blob store
	blob, err := p.blobStore.Put(ctx, bytes.NewReader(rawBytes), "durable")
	if err != nil {
		return nil, fmt.Errorf("store raw blob: %w", err)
	}

	// Compute dedupe key
	h := sha256.Sum256(rawBytes)
	dedupeKey := h[:]

	// 7. Parse message, extract OTP, sanitize HTML, list attachments
	parsed, err := nexusmail.Parse(bytes.NewReader(rawBytes))
	if err != nil {
		// The sender's message is malformed, which no retry fixes: classified so
		// LMTP answers 554 rather than 451 and the webhook 400 rather than 500. The
		// parser's text is dropped because it can quote the offending header line.
		return nil, ports.Invalidf("malformed_mime")
	}

	otpCode, _ := nexusmail.DetectOTP(parsed.Subject, parsed.Text, parsed.HTML)
	var otpPtr *string
	if otpCode != "" {
		otpPtr = &otpCode
	}

	attachments, _ := nexusmail.ListAttachments(bytes.NewReader(rawBytes))
	// A nil slice marshals to "null", but attachment metadata is an array.
	if attachments == nil {
		attachments = []nexusmail.AttachmentHeader{}
	}
	attachmentsJSON, _ := json.Marshal(attachments)

	// Check loop header and auto-submitted
	rawStr := string(rawBytes)
	loopDetected := false
	if p.instanceID != "" && strings.Contains(rawStr, "X-NexusMail-Loop: "+p.instanceID) {
		loopDetected = true
	}

	fromJSON, _ := json.Marshal(parsed.From)
	// A From header the parser cannot read leaves the envelope sender as the
	// only address the message has. The fallback used to be the Subject, which
	// put subject text where sender filters and "from" policies look.
	sender := strings.TrimSpace(env.From)
	if len(parsed.From) > 0 {
		sender = parsed.From[0].String()
	}

	// 8. Prepare batch ingest
	inputs := make([]ports.TempMessageInput, 0, len(recipients))
	recipientOrder := make([]string, 0, len(recipients))

	for _, rcpt := range recipients {
		mb, ok := matchedMailboxes[rcpt]
		if !ok {
			continue
		}
		recipientOrder = append(recipientOrder, rcpt)
		var rfcID *string
		if parsed.MessageID != "" {
			rfcID = &parsed.MessageID
		}
		inputs = append(inputs, ports.TempMessageInput{
			Message: domain.TempMessage{
				MailboxID:       mb.ID,
				DedupeKey:       dedupeKey,
				RFCMessageID:    rfcID,
				EnvelopeFrom:    env.From,
				Sender:          sender,
				FromJSON:        string(fromJSON),
				Recipients:      rcpt,
				Subject:         parsed.Subject,
				Snippet:         parsed.Snippet,
				BodyText:        parsed.Text,
				BodyHTML:        parsed.HTML,
				OTPCode:         otpPtr,
				AttachmentsJSON: string(attachmentsJSON),
				HasAttachments:  len(attachments) > 0,
				RawBlobID:       blob.ID,
				SizeBytes:       int64(len(rawBytes)),
				Ingress:         env.Ingress,
				IsRead:          false,
				LoopDetected:    loopDetected,
				ReceivedAt:      now,
				CreatedAt:       now,
			},
		})
	}

	results, err := p.messageRepo.IngestTempMessages(ctx, inputs)
	if err != nil {
		return nil, err
	}

	// 9. Post-commit events and policy trigger
	for i, res := range results {
		if res.Status == "delivered" {
			rcpt := recipientOrder[i]
			mb := matchedMailboxes[rcpt]

			if p.pub != nil {
				p.pub.Publish(ports.Event{
					Type:       "TEMP_MAIL_RECEIVED",
					OccurredAt: now,
					Data: map[string]any{
						"mailbox_id":  mb.ID,
						"message_id":  res.MessageID,
						"address":     rcpt,
						"sender":      sender,
						"subject":     parsed.Subject,
						"otp_code":    otpPtr,
						"received_at": now,
					},
				})
			}

			// System log
			if p.logRepo != nil {
				_ = p.logRepo.AppendGatewayLog(ctx, &domain.GatewayLog{
					Module:    "inbound",
					Level:     "info",
					Action:    "accept",
					Status:    "ok",
					Target:    rcpt,
					Message:   fmt.Sprintf("Delivered msg %d", res.MessageID),
					RefType:   stringPtr("message"),
					RefID:     &res.MessageID,
					CreatedAt: now,
				})
			}

			// Enqueue to policy engine if loop not detected
			if !loopDetected && p.policyQueue != nil {
				msgCopy := inputs[i].Message
				msgCopy.ID = res.MessageID
				p.policyQueue(msgCopy)
			}
		}
	}

	return results, nil
}

// catchAllOpen reports whether a domain creates a mailbox for any address it is sent
// to. It is the one statement of the rule: Accept applies it when a recipient has no
// mailbox, and Deliverable applies it for a transport that has to answer for a
// recipient before the message arrives.
func catchAllOpen(dom domain.TempDomain) bool {
	return dom.CatchAll && dom.Status != "disabled"
}

// Deliverable reports whether Accept would take mail for address: a live mailbox
// holds it, or its domain is an enabled catch-all that would create one. An LMTP
// receiver has to answer RCPT before the message exists, and when it checked live
// mailboxes alone it refused every catch-all address the pipeline was built to take.
func (p *InboundPipe) Deliverable(ctx context.Context, address string, now int64) (bool, error) {
	address = strings.Trim(strings.TrimSpace(strings.ToLower(address)), "<>")
	live, err := p.mailboxRepo.LookupLiveTempMailboxes(ctx, []string{address}, now)
	if err != nil {
		return false, err
	}
	if _, ok := live[address]; ok {
		return true, nil
	}
	local, domainName, ok := strings.Cut(address, "@")
	if !ok || local == "" || strings.Contains(domainName, "@") {
		return false, nil
	}
	dom, err := p.domainRepo.GetTempDomainByName(ctx, domainName)
	if errors.Is(err, ports.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return catchAllOpen(dom), nil
}

// MaxInboundBytes is the largest raw message Accept takes, so a transport can stop
// reading at the same bound instead of buffering whatever a sender streams at it.
func (p *InboundPipe) MaxInboundBytes() int64 {
	return p.maxInboundBytes
}

func (p *InboundPipe) allowDomainRate(domain string, maxTokens float64, interval time.Duration) bool {
	p.rateMu.Lock()
	defer p.rateMu.Unlock()

	now := time.Now()
	b, ok := p.rateLimit[domain]
	if !ok {
		p.rateLimit[domain] = &rateBucket{
			tokens:     maxTokens - 1,
			lastRefill: now,
		}
		return true
	}

	// Refill tokens
	elapsed := now.Sub(b.lastRefill)
	refill := (float64(elapsed) / float64(interval)) * maxTokens
	b.tokens += refill
	if b.tokens > maxTokens {
		b.tokens = maxTokens
	}
	b.lastRefill = now

	if b.tokens >= 1 {
		b.tokens -= 1
		return true
	}
	return false
}

func InstanceID(masterKey []byte) string {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("nexusmail-instance"))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

func stringPtr(s string) *string {
	return &s
}
