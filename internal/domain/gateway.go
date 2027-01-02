package domain

// TempDomain is a configured domain name for receiving temporary mail.
type TempDomain struct {
	ID                  int64   `json:"id"`
	Domain              string  `json:"domain"`
	BaseDomain          string  `json:"base_domain"`
	Kind                string  `json:"kind"`    // exact | wildcard
	Ingress             string  `json:"ingress"` // direct | cloudflare
	Status              string  `json:"status"`  // pending | active | suspended | disabled
	SupportsSingle      bool    `json:"supports_single"`
	SupportsWildcard    bool    `json:"supports_wildcard"`
	CatchAll            bool    `json:"catch_all"`
	MXHostsJSON         string  `json:"mx_hosts_json" gorm:"column:mx_hosts_json"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	LastCheckedAt       *int64  `json:"last_checked_at,omitempty"`
	NextCheckAt         *int64  `json:"next_check_at,omitempty"`
	LastInboundAt       *int64  `json:"last_inbound_at,omitempty"`
	LastError           *string `json:"last_error,omitempty"`
	CreatedAt           int64   `json:"created_at"`
	UpdatedAt           int64   `json:"updated_at"`
}

func (TempDomain) TableName() string { return "temp_domains" }

// TempMailbox is an active or expired temporary inbox under a TempDomain.
type TempMailbox struct {
	ID            int64  `json:"id"`
	DomainID      int64  `json:"domain_id"`
	LocalPart     string `json:"local_part"`
	Address       string `json:"address"`
	Source        string `json:"source"` // manual | random | catch_all | api
	Label         string `json:"label"`
	ExpiresAt     *int64 `json:"expires_at"` // nil = pinned (long-term mailbox), serialised as null
	ExtendCount   int    `json:"extend_count"`
	LastMessageAt *int64 `json:"last_message_at,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
}

func (TempMailbox) TableName() string { return "temp_mailboxes" }

// TempMessage is an inbound message stored in a TempMailbox.
type TempMessage struct {
	ID              int64   `json:"id"`
	MailboxID       int64   `json:"mailbox_id"`
	DedupeKey       []byte  `json:"-"`
	RFCMessageID    *string `json:"rfc_message_id,omitempty" gorm:"column:rfc_message_id"`
	EnvelopeFrom    string  `json:"envelope_from"`
	Sender          string  `json:"sender"`
	FromJSON        string  `json:"from" gorm:"column:from_json"`
	Recipients      string  `json:"recipients"`
	Subject         string  `json:"subject"`
	Snippet         string  `json:"snippet"`
	BodyText        string  `json:"body_text,omitempty"`
	BodyHTML        string  `json:"body_html,omitempty" gorm:"column:body_html"`
	OTPCode         *string `json:"otp_code,omitempty" gorm:"column:otp_code"`
	AttachmentsJSON string  `json:"attachments_json" gorm:"column:attachments_json"`
	HasAttachments  bool    `json:"has_attachments"`
	RawBlobID       int64   `json:"-"`
	SizeBytes       int64   `json:"size_bytes"`
	Ingress         string  `json:"ingress"` // webhook | deliver | lmtp
	IsRead          bool    `json:"is_read"`
	LoopDetected    bool    `json:"loop_detected"`
	ReceivedAt      int64   `json:"received_at"`
	CreatedAt       int64   `json:"created_at"`
	// SignInLink and PasswordLink are found when one message is read, and never stored.
	SignInLink   string `json:"sign_in_link,omitempty" gorm:"-"`
	PasswordLink string `json:"password_link,omitempty" gorm:"-"`
}

func (TempMessage) TableName() string { return "temp_messages" }

// MailPolicy is an automated rule applied to inbound Gateway messages.
type MailPolicy struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	Enabled           bool   `json:"enabled"`
	Position          int    `json:"position"`
	ConditionMode     string `json:"condition_mode"` // all | any
	ConditionsJSON    string `json:"conditions_json" gorm:"column:conditions_json"`
	ActionsJSON       string `json:"actions_json" gorm:"column:actions_json"`
	SecretsCiphertext []byte `json:"-" gorm:"column:secrets_ciphertext"`
	StopOnMatch       bool   `json:"stop_on_match"`
	Revision          int    `json:"revision"`
	LastRunAt         *int64 `json:"last_run_at,omitempty"`
	CreatedAt         int64  `json:"created_at"`
	UpdatedAt         int64  `json:"updated_at"`
}

func (MailPolicy) TableName() string { return "mail_policies" }

// PublicShare is a shareable external link for a temp message or mailbox.
type PublicShare struct {
	ID            int64  `json:"id"`
	Kind          string `json:"kind"` // temp_message | temp_mailbox
	TokenHash     []byte `json:"-"`
	TokenPrefix   string `json:"token_prefix"`
	TempMessageID *int64 `json:"temp_message_id,omitempty"`
	TempMailboxID *int64 `json:"temp_mailbox_id,omitempty"`
	// ExpiresAt is null for a share without an expiry, which is how OpenAPI's PublicShare states it.
	ExpiresAt *int64 `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

func (PublicShare) TableName() string { return "public_shares" }

// GatewayLog records system actions in the tempmail and gateway pipelines.
type GatewayLog struct {
	ID        int64   `json:"id"`
	Module    string  `json:"module"` // inbound | mailbox | policy | domain | cleaner | share
	Level     string  `json:"level"`  // info | warn | error
	Action    string  `json:"action"`
	Status    string  `json:"status"`
	Target    string  `json:"target"`
	Message   string  `json:"message"`
	RefType   *string `json:"ref_type,omitempty" gorm:"column:ref_type"`
	RefID     *int64  `json:"ref_id,omitempty" gorm:"column:ref_id"`
	CreatedAt int64   `json:"created_at"`
}

func (GatewayLog) TableName() string { return "temp_system_logs" }

// PolicyRetry is one action of a policy that is to be tried again for one message.
type PolicyRetry struct {
	ID        int64
	MessageID int64
	PolicyID  int64
	ActionID  string
	// Target is the chat of a Telegram action, "" for the others.
	Target string
	// Attempts is how many tries were made.
	Attempts  int
	NextAt    int64
	StartedAt int64
	CreatedAt int64
}

// GatewayDeployment distinguishes the official multi-tenant gateway, a self-hosted
// node and the current embedded single-user instance. The deployment decides which
// invariants apply — notably whether the official DEC-22 read lease is enforced.
type GatewayDeployment string

const (
	DeploymentOfficial   GatewayDeployment = "official"
	DeploymentSelfHosted GatewayDeployment = "self_hosted"
	DeploymentLocal      GatewayDeployment = "local"
)

// GatewayCapabilities is the capability snapshot a principal carries. Owner-admin
// capabilities (domain/policy) are separate from ordinary mailbox use so a plain
// user can never reach node administration.
type GatewayCapabilities struct {
	Receive          bool `json:"receive"`
	Send             bool `json:"send"`
	Extend           bool `json:"extend"`
	RawExport        bool `json:"raw_export"`
	Shares           bool `json:"shares"`
	OwnerDomainAdmin bool `json:"owner_domain_admin"`
	OwnerPolicyAdmin bool `json:"owner_policy_admin"`
}

// EntitlementSnapshot is the point-in-time quota/subscription view bound to a
// principal at a specific server time. It is a copy, not a live handle: a stale
// snapshot cannot silently grant a renewed quota.
type EntitlementSnapshot struct {
	Day                string `json:"day"`
	FreeUsed           int    `json:"free_used"`
	FreeLimit          int    `json:"free_limit"`
	SubscriptionActive bool   `json:"subscription_active"`
	// SubscriptionPaidUntilMs is when the paid allocation ends, as Control computed it from Apple's facts; 0 when
	// Control did not say. A paid create at or after it is refused even while SubscriptionActive is cached (R37).
	SubscriptionPaidUntilMs int64 `json:"subscription_paid_until_ms"`
	ManualGrantRemaining    int   `json:"manual_grant_remaining"`
	// PlanVersionID is the plan version in force for this account (§11.1). It is carried so a
	// mailbox can record the version it was created under, and so a request is authorized against
	// the plan that actually granted it rather than against a deployment-wide default. Before T57
	// nothing produced it either, for the same reason nothing produced SubscriptionActive.
	PlanVersionID string `json:"plan_version_id"`
	// Unavailable is set when the control plane could not be asked: the account is signed in,
	// nothing paid is known, and nothing that consumes an entitlement may proceed. Reading what
	// the account already has does not depend on it.
	Unavailable bool `json:"-"`
}

// GatewayPrincipal is the explicit owner identity, policy snapshot and server time
// that every public gateway operation is authorized against. There is no implicit
// "current instance owner": an operation reached without a principal is rejected,
// which is what keeps the hosted data plane from ever acting ownerless.
type GatewayPrincipal struct {
	OwnerID       string              `json:"owner_id"`
	Deployment    GatewayDeployment   `json:"deployment"`
	Capabilities  GatewayCapabilities `json:"capabilities"`
	Entitlement   EntitlementSnapshot `json:"entitlement"`
	PolicyVersion string              `json:"policy_version"`
	ServerTimeMs  int64               `json:"server_time_ms"`
	// SessionID is the Control session the request's credential names (its sid), or "" when the credential names
	// none (self-hosted, or a token minted before sessions were named). It is what ties a Live Activity and an
	// event socket to the device that opened them, so ending the session ends them.
	SessionID string `json:"-"`
	// CredentialExpiresAtMs is when the request's credential expires, or 0 when it does not say. An event socket
	// opened with it closes then, and the client reconnects with a fresh one.
	CredentialExpiresAtMs int64 `json:"-"`
}
