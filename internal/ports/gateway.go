package ports

import (
	"context"
	"time"

	"nexusmail/internal/domain"
)

// DomainCheckResult captures the outcome of a domain DNS / MX inspection.
//
// POST /api/v1/gateway/domains/{id}/check answers with it, so its names are the TempDomain
// resource's. Without tags the response carried Go field names (`Status`, `SupportsSingle`).
type DomainCheckResult struct {
	Status              string  `json:"status"` // pending | active | suspended | disabled
	SupportsSingle      bool    `json:"supports_single"`
	SupportsWildcard    bool    `json:"supports_wildcard"`
	MXHostsJSON         string  `json:"mx_hosts_json"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	CheckedAt           int64   `json:"last_checked_at"`
	NextCheckAt         int64   `json:"next_check_at"`
	LastError           *string `json:"last_error"`
}

// TempDomainPatch updates domain status or catch-all configuration.
type TempDomainPatch struct {
	Status   *string
	CatchAll *bool
}

// TempDomainRepo manages temp domain records.
type TempDomainRepo interface {
	CreateTempDomain(context.Context, *domain.TempDomain) error
	ListTempDomains(context.Context) ([]domain.TempDomain, error)
	GetTempDomain(context.Context, int64) (domain.TempDomain, error)
	GetTempDomainByName(context.Context, string) (domain.TempDomain, error)
	DueTempDomains(context.Context, int64, int) ([]domain.TempDomain, error)
	RecordTempDomainCheck(context.Context, int64, DomainCheckResult) error
	UpdateTempDomainSettings(context.Context, int64, TempDomainPatch) error
	DeleteTempDomain(context.Context, int64) error
}

// TempMailboxSummary pairs mailbox metadata with message counters and latest OTP.
type TempMailboxSummary struct {
	Mailbox      domain.TempMailbox `json:"mailbox"`
	MessageCount int                `json:"message_count"`
	UnreadCount  int                `json:"unread_count"`
	LatestOTP    *string            `json:"latest_otp,omitempty"`
}

// TempMailboxPatch updates mailbox label, pinned state or expiration.
type TempMailboxPatch struct {
	Label     *string
	Pinned    *bool
	ExpiresAt *int64
}

// TempMailboxRepo manages temporary mailboxes and expiration.
type TempMailboxRepo interface {
	CreateTempMailbox(context.Context, *domain.TempMailbox) error
	ListTempMailboxes(context.Context, int64) ([]TempMailboxSummary, error)
	GetTempMailbox(context.Context, int64) (domain.TempMailbox, error)
	GetTempMailboxByAddress(context.Context, string) (domain.TempMailbox, error)
	LookupLiveTempMailboxes(context.Context, []string, int64) (map[string]domain.TempMailbox, error)
	ExtendTempMailbox(context.Context, int64, time.Duration, time.Duration, int64) (domain.TempMailbox, error)
	UpdateTempMailbox(context.Context, int64, TempMailboxPatch) (domain.TempMailbox, error)
	DeleteTempMailbox(context.Context, int64) error
	DeleteExpiredTempMailboxes(context.Context, int64, int) ([]int64, error)
}

// TempMessageInput is a parsed incoming message ready for ingestion.
type TempMessageInput struct {
	Message domain.TempMessage
}

// TempIngestResult reports delivery status for one recipient envelope.
type TempIngestResult struct {
	Recipient string
	Status    string // delivered | duplicate | expired | unknown
	MessageID int64
}

// TempMessageFilter specifies query parameters for temp message listings.
type TempMessageFilter struct {
	MailboxID *int64
	// MailboxIDs are the mailboxes the list may have at all, nil for every one. MailboxID narrows within it.
	MailboxIDs []int64
	Query      string
	Cursor     string
	Limit      int
}

// TempMessagePage represents a page of temp messages with cursor.
type TempMessagePage struct {
	Items      []domain.TempMessage `json:"items"`
	NextCursor string               `json:"next_cursor,omitempty"`
}

// TempMessageRepo handles persistence, queries, and deduplication of temp messages.
type TempMessageRepo interface {
	IngestTempMessages(context.Context, []TempMessageInput) ([]TempIngestResult, error)
	ListTempMessages(context.Context, TempMessageFilter) (TempMessagePage, error)
	GetTempMessage(context.Context, int64) (domain.TempMessage, error)
	SetTempMessageRead(context.Context, int64, bool) error
	DeleteTempMessage(context.Context, int64) error
	DeleteExpiredTempMessages(context.Context, int64, int) (int64, error)
}

// GatewayLogFilter specifies filtering for system logs.
type GatewayLogFilter struct {
	Module string
	Level  string
	Query  string
	Cursor string
	Limit  int
}

// GatewayLogPage is a cursor-paginated list of system logs.
type GatewayLogPage struct {
	Items      []domain.GatewayLog `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

// GatewayLogRepo persists and queries operational gateway logs.
type GatewayLogRepo interface {
	AppendGatewayLog(context.Context, *domain.GatewayLog) error
	ListGatewayLogs(context.Context, GatewayLogFilter) (GatewayLogPage, error)
	DeleteGatewayLogsBefore(context.Context, int64) error
}

// MailPolicyRepo handles CRUD and reordering for inbound gateway policies.
type MailPolicyRepo interface {
	CreateMailPolicy(context.Context, *domain.MailPolicy) error
	ListMailPolicies(context.Context) ([]domain.MailPolicy, error)
	GetMailPolicy(context.Context, int64) (domain.MailPolicy, error)
	UpdateMailPolicy(context.Context, *domain.MailPolicy, int) error
	ReorderMailPolicies(context.Context, []int64) error
	DeleteMailPolicy(context.Context, int64) error
}

// PolicyRetryRepo keeps the actions of policies that are to be tried again.
type PolicyRetryRepo interface {
	// AddPolicyRetry keeps one, unless limit are waiting already: it reports whether it did. One that is there for the same
	// action of the same message stays as it is.
	AddPolicyRetry(ctx context.Context, retry domain.PolicyRetry, limit int) (bool, error)
	// DuePolicyRetries lists what is due at now, the longest waiting first.
	DuePolicyRetries(ctx context.Context, now int64, limit int) ([]domain.PolicyRetry, error)
	// InterruptedPolicyRetries lists those a try of which never ended.
	InterruptedPolicyRetries(context.Context) ([]domain.PolicyRetry, error)
	// StartPolicyRetry marks a try as begun; EndPolicyRetry as over, with when the next one is due.
	StartPolicyRetry(ctx context.Context, id, at int64) error
	EndPolicyRetry(ctx context.Context, id int64, attempts int, nextAt int64) error
	DeletePolicyRetry(context.Context, int64) error
}

// PublicShareRepo manages external share tokens for messages and mailboxes.
type PublicShareRepo interface {
	CreatePublicShare(context.Context, *domain.PublicShare) error
	ListPublicShares(context.Context) ([]domain.PublicShare, error)
	GetPublicShareByTokenHash(context.Context, []byte, int64) (domain.PublicShare, error)
	UpdatePublicShareExpiry(context.Context, int64, *int64) error
	RotatePublicShareToken(context.Context, int64, []byte, string) error
	DeletePublicShare(context.Context, int64) error
	DeleteExpiredPublicShares(context.Context, int64) (int64, error)
}

// PrincipalResolver maps an owner identity to its current policy snapshot. The
// embedded single-user deployment resolves one fixed local owner without any
// official account; the hosted gateway resolves per Apple-account owner. This is
// the single seam the service authorizes against, so there is one receive/quota
// authority rather than three copies across the embedded, self-hosted and hosted
// code paths.
type PrincipalResolver interface {
	ResolvePrincipal(ctx context.Context, ownerID string, nowMs int64) (domain.GatewayPrincipal, error)
}
