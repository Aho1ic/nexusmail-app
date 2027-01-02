package send

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/mail"
	"time"

	"nexusmail/internal/domain"
	mailbuilder "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	smtpprovider "nexusmail/internal/provider/smtp"
	accountservice "nexusmail/internal/service/account"
)

type ForwardAccountStore interface {
	GetAccount(context.Context, int64) (domain.Account, error)
}

// Forwarder sends auto-forwarded messages through a configured user account's SMTP.
// It bypasses the drafts and outbox tables completely.
type Forwarder struct {
	accounts *accountservice.Service
	tokens   TokenProvider
	smtp     *smtpprovider.Client
	store    ForwardAccountStore
	maxBytes int64
}

func NewForwarder(
	accounts *accountservice.Service,
	tokens TokenProvider,
	smtp *smtpprovider.Client,
	store ForwardAccountStore,
	maxBytes int64,
) *Forwarder {
	if maxBytes <= 0 {
		maxBytes = 20 << 20
	}
	return &Forwarder{
		accounts: accounts,
		tokens:   tokens,
		smtp:     smtp,
		store:    store,
		maxBytes: maxBytes,
	}
}

// ForwardMayPass reports whether a forward that failed can be tried again later. Not when the provider refused it, when the
// account is gone, or when nobody knows whether it went out: a second copy is worse than a line in the log.
func ForwardMayPass(err error) bool {
	if err == nil || errors.Is(err, ports.ErrNotFound) || errors.Is(err, ports.ErrInvalidInput) || errors.Is(err, errForwardFinal) {
		return false
	}
	var delivery *smtpprovider.DeliveryError
	if errors.As(err, &delivery) {
		return delivery.Temporary && !delivery.Unknown
	}
	return true
}

// errForwardFinal marks what another try cannot change.
var errForwardFinal = errors.New("not to be tried again")

type ForwardInput struct {
	AccountID  int64
	To         []string
	Subject    string
	BodyText   string
	RawRFC822  []byte
	LoopHeader string
}

func (f *Forwarder) Forward(ctx context.Context, input ForwardInput) error {
	account, err := f.store.GetAccount(ctx, input.AccountID)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return ports.NotFoundf("account_missing")
		}
		return err
	}

	// 1. Resolve credentials
	credential, err := f.accounts.Credential(account)
	if err != nil {
		return fmt.Errorf("resolve account credential (%w): %w", errForwardFinal, err)
	}

	smtpCredential := smtpprovider.Credential{Password: credential.Password}
	if account.AuthType == "oauth2" {
		if f.tokens == nil {
			return fmt.Errorf("no token provider configured for oauth2 forward: %w", errForwardFinal)
		}
		smtpCredential.AccessToken, err = f.tokens.AccessToken(ctx, account, credential.RefreshToken)
		if err != nil {
			return fmt.Errorf("resolve oauth token: %w", err)
		}
	}

	// 2. Compose message
	recipients := make([]mail.Address, 0, len(input.To))
	recipientStrings := make([]string, 0, len(input.To))
	for _, addr := range input.To {
		recipients = append(recipients, mail.Address{Address: addr})
		recipientStrings = append(recipientStrings, addr)
	}

	extraHeaders := map[string]string{
		"Auto-Submitted": "auto-forwarded",
	}
	if input.LoopHeader != "" {
		extraHeaders["X-NexusMail-Loop"] = input.LoopHeader
	}

	var attachments []mailbuilder.OutgoingAttachment
	if len(input.RawRFC822) > 0 {
		attachments = append(attachments, mailbuilder.OutgoingAttachment{
			Filename:    "original-message.eml",
			ContentType: "message/rfc822",
			Data:        bytes.NewReader(input.RawRFC822),
		})
	}

	composed, err := mailbuilder.Compose(mailbuilder.Outgoing{
		From:         mail.Address{Address: account.Email},
		To:           recipients,
		Subject:      input.Subject,
		BodyText:     input.BodyText,
		ExtraHeaders: extraHeaders,
		Attachments:  attachments,
	})
	if err != nil {
		return fmt.Errorf("compose forward email (%w): %w", errForwardFinal, err)
	}

	if int64(len(composed)) > f.maxBytes {
		return ports.Invalidf("forward email exceeds max size limit")
	}

	// 3. Deliver via SMTP with retries on temporary failures
	maxAttempts := 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := 5 * time.Second
			if attempt == 2 {
				backoff = 30 * time.Second
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		err = f.smtp.Send(ctx, account, smtpCredential, account.Email, recipientStrings, int64(len(composed)), bytes.NewReader(composed))
		if err == nil {
			return nil
		}

		var delErr *smtpprovider.DeliveryError
		if errors.As(err, &delErr) {
			if delErr.Unknown {
				// The answer to a complete message was lost: do not retry to prevent duplication
				return fmt.Errorf("smtp unknown delivery outcome: %w", err)
			}
			if !delErr.Temporary {
				// Permanent failure: fail immediately
				return fmt.Errorf("smtp permanent failure: %w", err)
			}
		}
		lastErr = err
	}

	return lastErr
}
