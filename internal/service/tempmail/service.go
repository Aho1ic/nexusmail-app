package tempmail

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"regexp"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

var validLocalPartRegex = regexp.MustCompile(`^[a-z0-9._-]+$`)

var reservedLocalParts = map[string]bool{
	"postmaster":    true,
	"abuse":         true,
	"admin":         true,
	"administrator": true,
	"root":          true,
	"mailer-daemon": true,
	"hostmaster":    true,
	"webmaster":     true,
	"security":      true,
	"support":       true,
	"noreply":       true,
	"no-reply":      true,
}

// ServiceConfig holds defaults and boundaries for temporary mailboxes.
type ServiceConfig struct {
	DefaultTTL    time.Duration
	ExtendStep    time.Duration
	MaxLifetime   time.Duration
	DefaultMXHost string
	ServerIPs     []string
}

// Service manages the lifecycle of temporary mailboxes.
type Service struct {
	domainRepo  ports.TempDomainRepo
	mailboxRepo ports.TempMailboxRepo
	pub         ports.Publisher
	cfg         ServiceConfig
	// principals resolves the owner a public operation is authorized against. The
	// embedded instance defaults to the single local owner; the hosted gateway
	// injects a per-account resolver. It is never nil, so a public path always has
	// an authority to consult rather than acting ownerless.
	principals ports.PrincipalResolver
	// tenantStore is the unified owner-scoped gateway store (SQLite or PostgreSQL)
	// used by the hosted/official create path. The embedded single-user service may
	// leave it nil; CreateOfficialMailbox reports unavailable when it is unset.
	tenantStore ports.GatewayTenantStore
}

func NewService(
	domainRepo ports.TempDomainRepo,
	mailboxRepo ports.TempMailboxRepo,
	pub ports.Publisher,
	cfg ServiceConfig,
) *Service {
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = 30 * time.Minute
	}
	if cfg.ExtendStep <= 0 {
		cfg.ExtendStep = 30 * time.Minute
	}
	if cfg.MaxLifetime < 0 {
		cfg.MaxLifetime = 24 * time.Hour
	}
	return &Service{
		domainRepo:  domainRepo,
		mailboxRepo: mailboxRepo,
		pub:         pub,
		cfg:         cfg,
		principals:  LocalPrincipalResolver{},
	}
}

type CreateMailboxInput struct {
	DomainID   *int64 `json:"domain_id,omitempty"`
	LocalPart  string `json:"local_part,omitempty"`
	Mode       string `json:"mode,omitempty"` // single | wildcard
	Subdomain  string `json:"subdomain,omitempty"`
	TTLMinutes *int   `json:"ttl_minutes,omitempty"`
	Pinned     *bool  `json:"pinned,omitempty"`
	Label      string `json:"label,omitempty"`
}

func (s *Service) CreateMailbox(ctx context.Context, input CreateMailboxInput) (domain.TempMailbox, error) {
	now := time.Now().UnixMilli()

	// 1. Resolve local part
	localPart := strings.TrimSpace(strings.ToLower(input.LocalPart))
	if localPart == "" {
		localPart = randomAlnum(8)
	} else {
		if len(localPart) > 64 || !validLocalPartRegex.MatchString(localPart) {
			return domain.TempMailbox{}, ports.Invalidf("address_invalid: invalid characters in local part")
		}
		if reservedLocalParts[localPart] {
			return domain.TempMailbox{}, ports.Invalidf("address_reserved")
		}
	}

	// 2. Resolve domain
	var dom domain.TempDomain
	if input.DomainID != nil {
		var err error
		dom, err = s.domainRepo.GetTempDomain(ctx, *input.DomainID)
		if err != nil {
			return domain.TempMailbox{}, err
		}
		if dom.Status == "disabled" {
			return domain.TempMailbox{}, ports.Conflictf("domain_inactive")
		}
	} else {
		domains, err := s.domainRepo.ListTempDomains(ctx)
		if err != nil {
			return domain.TempMailbox{}, err
		}
		var found bool
		for _, d := range domains {
			if d.Status != "disabled" {
				dom = d
				found = true
				break
			}
		}
		if !found {
			return domain.TempMailbox{}, ports.Conflictf("domain_inactive: no active domain available")
		}
	}

	// 3. Construct address
	mode := strings.ToLower(input.Mode)
	if mode == "" {
		if dom.Kind == "wildcard" {
			mode = "wildcard"
		} else {
			mode = "single"
		}
	}

	var address string
	if mode == "wildcard" {
		if !dom.SupportsWildcard && dom.Kind != "wildcard" {
			return domain.TempMailbox{}, ports.Conflictf("domain_not_wildcard")
		}
		sub := strings.TrimSpace(strings.ToLower(input.Subdomain))
		if sub == "" {
			sub = randomAlnum(6)
		} else {
			if len(sub) > 63 || !validLocalPartRegex.MatchString(sub) {
				return domain.TempMailbox{}, ports.Invalidf("address_invalid: invalid characters in subdomain")
			}
		}
		address = localPart + "@" + sub + "." + dom.BaseDomain
	} else {
		address = localPart + "@" + dom.Domain
	}

	// 4. Calculate expiration
	var expiresAt *int64
	if input.Pinned != nil && *input.Pinned {
		expiresAt = nil // permanent long-term mailbox
	} else {
		ttl := s.cfg.DefaultTTL
		if input.TTLMinutes != nil && *input.TTLMinutes > 0 {
			ttl = time.Duration(*input.TTLMinutes) * time.Minute
		}
		if s.cfg.MaxLifetime > 0 && ttl > s.cfg.MaxLifetime {
			ttl = s.cfg.MaxLifetime
		}
		exp := now + ttl.Milliseconds()
		expiresAt = &exp
	}

	source := "manual"
	if input.LocalPart == "" {
		source = "random"
	}

	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: localPart,
		Address:   address,
		Source:    source,
		Label:     strings.TrimSpace(input.Label),
		ExpiresAt: expiresAt,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := s.mailboxRepo.CreateTempMailbox(ctx, &mb); err != nil {
		return domain.TempMailbox{}, err
	}

	if s.pub != nil {
		s.pub.Publish(ports.Event{
			Type:       "TEMP_MAILBOX_UPDATED",
			OccurredAt: now,
			Data: map[string]any{
				"mailbox_id": mb.ID,
				"change":     "created",
				"expires_at": mb.ExpiresAt,
			},
		})
	}

	return mb, nil
}

func (s *Service) ExtendMailbox(ctx context.Context, id int64, minutes *int) (domain.TempMailbox, error) {
	step := s.cfg.ExtendStep
	if minutes != nil && *minutes > 0 {
		reqStep := time.Duration(*minutes) * time.Minute
		if reqStep <= s.cfg.ExtendStep {
			step = reqStep
		}
	}

	now := time.Now().UnixMilli()
	mb, err := s.mailboxRepo.ExtendTempMailbox(ctx, id, step, s.cfg.MaxLifetime, now)
	if err != nil {
		return domain.TempMailbox{}, err
	}

	if s.pub != nil {
		s.pub.Publish(ports.Event{
			Type:       "TEMP_MAILBOX_UPDATED",
			OccurredAt: now,
			Data: map[string]any{
				"mailbox_id": mb.ID,
				"change":     "extended",
				"expires_at": mb.ExpiresAt,
			},
		})
	}

	return mb, nil
}

type UpdateMailboxInput struct {
	Label            *string `json:"label,omitempty"`
	Pinned           *bool   `json:"pinned,omitempty"`
	RemainingSeconds *int64  `json:"remaining_seconds,omitempty"`
}

func (s *Service) UpdateMailbox(ctx context.Context, id int64, input UpdateMailboxInput) (domain.TempMailbox, error) {
	patch := ports.TempMailboxPatch{
		Label:  input.Label,
		Pinned: input.Pinned,
	}
	if input.Pinned != nil && !*input.Pinned {
		ttl := s.cfg.DefaultTTL
		if input.RemainingSeconds != nil && *input.RemainingSeconds > 0 {
			ttl = time.Duration(*input.RemainingSeconds) * time.Second
		}
		exp := time.Now().Add(ttl).UnixMilli()
		patch.ExpiresAt = &exp
	}
	mb, err := s.mailboxRepo.UpdateTempMailbox(ctx, id, patch)
	if err != nil {
		return domain.TempMailbox{}, err
	}

	if s.pub != nil {
		s.pub.Publish(ports.Event{
			Type:       "TEMP_MAILBOX_UPDATED",
			OccurredAt: time.Now().UnixMilli(),
			Data: map[string]any{
				"mailbox_id": mb.ID,
				"change":     "updated",
				"expires_at": mb.ExpiresAt,
			},
		})
	}

	return mb, nil
}

func (s *Service) DeleteMailbox(ctx context.Context, id int64) error {
	if err := s.mailboxRepo.DeleteTempMailbox(ctx, id); err != nil {
		return err
	}

	if s.pub != nil {
		s.pub.Publish(ports.Event{
			Type:       "TEMP_MAILBOX_UPDATED",
			OccurredAt: time.Now().UnixMilli(),
			Data: map[string]any{
				"mailbox_id": id,
				"change":     "deleted",
			},
		})
	}

	return nil
}

func (s *Service) ListMailboxes(ctx context.Context) ([]ports.TempMailboxSummary, error) {
	now := time.Now().UnixMilli()
	return s.mailboxRepo.ListTempMailboxes(ctx, now)
}

func (s *Service) GetMailbox(ctx context.Context, id int64) (domain.TempMailbox, error) {
	return s.mailboxRepo.GetTempMailbox(ctx, id)
}

// SetPrincipalResolver overrides the owner-resolution authority. The hosted
// gateway injects a per-account resolver; the embedded instance keeps the local
// owner. A nil resolver is ignored so the service is never left without one.
func (s *Service) SetPrincipalResolver(r ports.PrincipalResolver) {
	if r != nil {
		s.principals = r
	}
}

// SetTenantStore injects the unified gateway tenant store used by the official
// create path. The hosted composition root wires it; the embedded service may
// leave it unset.
func (s *Service) SetTenantStore(store ports.GatewayTenantStore) {
	s.tenantStore = store
}

// CurrentPrincipal resolves the owner for a public operation and enforces the
// principal invariants. A public gateway resource is unreachable when this fails,
// which is how an ownerless request is rejected rather than served.
func (s *Service) CurrentPrincipal(ctx context.Context, ownerID string, nowMs int64) (domain.GatewayPrincipal, error) {
	resolved, err := s.principals.ResolvePrincipal(ctx, ownerID, nowMs)
	if err != nil {
		return domain.GatewayPrincipal{}, err
	}
	return RequirePrincipal(&resolved)
}

func randomAlnum(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		if err != nil {
			b[i] = chars[0]
		} else {
			b[i] = chars[num.Int64()]
		}
	}
	return string(b)
}

func RandomToken(bytesCount int) (string, []byte) {
	raw := make([]byte, bytesCount)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw), raw
}
