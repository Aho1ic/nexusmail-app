package tempmail

import (
	"context"
	"crypto/rand"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// Official free-tier bounds (DEC-07, DEC-08, DEC-22). The values live here so the
// hosted mailbox template is built in one place rather than copied per caller.
const (
	FreeDailyLimit     = 1              // successful builds per official account per UTC day
	freeMaxMessages    = 3              // accepted messages before reception closes
	freeLifetimeMs     = 30 * 60 * 1000 // receiving window
	closedReadOnlyMs   = 10 * 60 * 1000 // read-only window after close
	maxOfficialLeaseMs = 60 * 1000      // DEC-22 offline read lease, official only
)

// ExemptFreeDailyLimit is the daily free allowance of an account the operator listed in
// NEXUSMAIL_GATEWAY_QUOTA_EXEMPT_OWNERS. It is a ceiling rather than "unlimited" so a leaked or
// misused exempt account still cannot exhaust the receiving capacity in one day; the per-mailbox
// limits (three messages, the receive window) are unchanged.
const ExemptFreeDailyLimit = 1000

// ClosedReadOnlyMillis is the read-only window after reception closes, exposed so
// the ingress path applies the service's policy rather than its own copy of the
// number (§9.2: the third message shortens read_until to close + 10 minutes).
const ClosedReadOnlyMillis = closedReadOnlyMs

// CreateOfficialMailboxInput is the caller-provided part of an official mailbox
// creation; the lifecycle windows are derived from the principal.
type CreateOfficialMailboxInput struct {
	Address        string
	DomainID       int64
	Source         domain.EntitlementKind
	IdempotencyKey string
	// FreeDailyLimit replaces the free daily allowance for this create when positive. The gateway
	// sets it for an operator-exempted account; zero keeps the deployment's own: FreeDailyLimit on
	// the official one, none on a self-hosted node.
	FreeDailyLimit int
	// AddressTaken is consulted when Address is empty, so the caller (which knows
	// which domains are live and which addresses already exist) can guarantee the
	// generated local part is not a collision. It may be nil, in which case one
	// candidate is generated and used.
	AddressTaken func(localPart string) (bool, error)
	// Capacity, when set, makes the create claim a slot in the given aggregate
	// scope. The embedded service leaves it nil; the hosted gateway fills it from
	// the receiving-domain capacity counter.
	Capacity *domain.CapacityCheck
	// ReadLeaseMs is the deployment's configured DEC-22 offline read window. Zero means the
	// 60-second default; a larger value is capped there, because DEC-22 fixes the ceiling.
	ReadLeaseMs int64
	// ReservedBytes is the content budget held for this mailbox. Defaults to
	// FreeReservedBytes when zero.
	ReservedBytes int64
	// PaidTerms, when set, describes the paid tier's lifecycle for a subscription-funded
	// create (DEC-24/DEC-32). It is passed in rather than looked up here because the plan is
	// control-plane data and this service must not depend on the control plane. A nil value
	// means no paid terms are configured, and a subscription create is then refused rather
	// than silently falling back to the free template with an unlimited allowance — the
	// pre-T57 shape, where the paid path granted the free limits with no cap at all.
	//
	// Only the fields DEC-24/29/32 approve are honoured: the receive window, per-mailbox
	// message limit, concurrent-mailbox allowance, reservation, subscription daily
	// allowance and whether extension is permitted. Everything else stays at the free-tier
	// behaviour, because §11.1 says a plan may not open a capability the build does not
	// implement.
	PaidTerms *PaidTierTerms
	// AddressRetired is consulted for a caller-supplied address so a retired address
	// is never issued a second time (§9.7). Left nil, the tenant store's tombstones
	// answer. Generated addresses skip the default: they carry 128 random bits, so a
	// collision with a retired address is not a scenario worth a query per attempt.
	AddressRetired func(address string) (bool, error)
}

// The free tier's byte ceilings (§9.1, DEC-32). They are named here because they are the defaults a
// mailbox row carries and the fallback the receive path applies when a row has no value, and because
// the paid tier is defined *relative* to them (4x the message bytes, 4x the attachment bytes).
const (
	// DefaultMaxMessageBytes is the free tier's per-message ceiling, enforced against the raw size
	// before parsing so an over-size message costs a comparison rather than a parse.
	DefaultMaxMessageBytes int64 = 2 << 20
	// DefaultMaxAttachmentBytes is the free tier's per-part ceiling, which bounds one decoded body
	// and therefore also stops a single attachment from consuming the whole message budget.
	DefaultMaxAttachmentBytes int64 = 1 << 20
)

// PaidTierTerms is the paid tier's lifecycle as approved (DEC-24 / DEC-29 / DEC-32).
//
// It exists as a small explicit struct rather than a map or the control plane's full Terms
// document because the gateway only needs the handful of fields it can actually enforce, and
// a wider input would invite a future caller to believe the untreated fields were being
// applied. Each field here has a reader in this package or in the transport; a field with no
// reader would be a promise the runtime does not keep.
type PaidTierTerms struct {
	// AcceptWindowMs is the receive window. DEC-24 keeps the 30-minute window for paid, so
	// this exists to state the value rather than to widen it.
	AcceptWindowMs int64
	// MessagesPerMailbox is the accepted-message limit before reception closes (3).
	MessagesPerMailbox int
	// ConcurrentMailboxes is how many receiving mailboxes the account may hold at once
	// (DEC-24: 1, across free and paid sources combined — the store enforces the combined
	// bound, this only states the per-plan value).
	ConcurrentMailboxes int
	// ReservedBytes is the per-mailbox content budget; DEC-32 sets 32 MiB for paid and the
	// doc-table ceiling at the documented launch bounds is 40.96 MiB, so this stays inside it.
	ReservedBytes int64
	// DailyCredits is the subscription daily allowance (DEC-24: 10 successful creations).
	DailyCredits int
	// MaxMessageBytes and MaxAttachmentBytes are the tier's byte ceilings (DEC-32). They are the
	// reason the paid tier exists at all in DEC-27's terms — more bytes — which is why they are part
	// of the terms rather than a constant: a global value is what made "paid" indistinguishable from
	// "free" on the receive path.
	MaxMessageBytes    int64
	MaxAttachmentBytes int64
	// AllowExtension is whether a mailbox created under these terms may be extended.
	// DEC-24 is explicit that paid does not buy longer retention, so the approved value is
	// false; the field exists so a future approved plan can turn it on without another
	// schema change, and so the mailboxes created today record the answer they were granted.
	AllowExtension bool
}

// PaidTierV1 is the approved paid tier (DEC-24, DEC-29, DEC-32).
//
// The byte values are deliberately the *approved* ones, not the maximum the capacity ceiling
// would allow: DEC-32 chose 4x free to stay inside 2 GiB / 50 mailboxes without changing the
// documented global bounds, and the daily traffic limit is absent because no per-owner byte
// counter exists yet (V13), so promising one would be a commitment the runtime cannot keep.
var PaidTierV1 = PaidTierTerms{
	AcceptWindowMs:      freeLifetimeMs,
	MessagesPerMailbox:  freeMaxMessages,
	ConcurrentMailboxes: 1,
	ReservedBytes:       32 << 20, // 32 MiB, 2x the free reservation (DEC-32)
	DailyCredits:        10,       // DEC-24
	MaxMessageBytes:     8 << 20,  // 8 MiB, 4x the free per-message ceiling (DEC-32)
	MaxAttachmentBytes:  4 << 20,  // 4 MiB, 4x the free per-part ceiling (DEC-32)
	AllowExtension:      false,    // DEC-24: paid does not buy a longer window
}

// OfficialFreeReservedBytes is the per-mailbox content reservation for the free
// tier (§9.1: at most 3 messages × 2 MiB raw, plus derived content). The
// reservation is held until the read window ends and then released; a mailbox is
// never admitted if its budget does not fit the scope's remaining capacity.
const OfficialFreeReservedBytes int64 = 16 << 20

// OfficialLocalPartLength is the length of a generated official address local
// part. Each character is drawn uniformly from OfficialLocalPartAlphabet (31
// symbols), so ten carry about 49.5 bits: short enough to read out and type, and
// still far beyond enumeration through the rate-limited ingress (§9.3). The
// address is not a credential: reading a mailbox takes its owner's bearer.
const OfficialLocalPartLength = 10

// OfficialLocalPartAlphabet is lowercase letters and digits without the ones
// that are easy to confuse when read aloud or retyped (0/o, 1/l/i).
const OfficialLocalPartAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

// NewOfficialAddress returns a fresh random local part for an official mailbox.
// It is not derived from any counter, address or owner, so an address cannot be
// guessed or enumerated (§9.3: 官方免费不允许猜测性短自定义名称).
func NewOfficialAddress() (string, error) {
	// Rejection sampling keeps every symbol equally likely: bytes at or above the
	// largest multiple of the alphabet size are discarded rather than folded.
	const size = len(OfficialLocalPartAlphabet)
	const limit = 256 - 256%size
	out := make([]byte, 0, OfficialLocalPartLength)
	buf := make([]byte, 2*OfficialLocalPartLength)
	for len(out) < OfficialLocalPartLength {
		if _, err := rand.Read(buf); err != nil {
			return "", ports.Unavailablef("address generation unavailable: %v", err)
		}
		for _, b := range buf {
			if int(b) >= limit || len(out) == OfficialLocalPartLength {
				continue
			}
			out = append(out, OfficialLocalPartAlphabet[int(b)%size])
		}
	}
	return string(out), nil
}

// CreateOfficialMailbox builds the DEC-07/08/22 lifecycle template from the
// principal and delegates the atomic allocation (idempotency + entitlement +
// ledger + capacity + insert) to the tenant store. The official free daily limit is
// enforced in the store, so 100 concurrent attempts with distinct keys still
// consume at most one free unit.
func (s *Service) CreateOfficialMailbox(
	ctx context.Context, principal domain.GatewayPrincipal, in CreateOfficialMailboxInput,
) (domain.CreateMailboxResult, error) {
	if s.tenantStore == nil {
		return domain.CreateMailboxResult{}, ports.Unavailablef("tenant store is not configured")
	}
	// The principal is validated before anything is allocated, using the same rules the resolver
	// path applies (RequirePrincipal -> ValidatePrincipal). This path takes the principal as a
	// parameter rather than resolving it, so without this check an empty OwnerID flowed straight
	// into the mailbox row — and, now that a create provisions its tenant, would have created a
	// gw_tenants row keyed on the empty string. That is the boundary every later handler trusts,
	// so it must not depend on a foreign key happening to reject it.
	principal, err := RequirePrincipal(&principal)
	if err != nil {
		return domain.CreateMailboxResult{}, err
	}
	address := in.Address
	if address == "" {
		// A client that omits the address gets a server-generated one; when the
		// caller can report collisions, retry a bounded number of times rather than
		// failing the request on an unlucky collision.
		const attempts = 5
		for range attempts {
			candidate, err := NewOfficialAddress()
			if err != nil {
				return domain.CreateMailboxResult{}, err
			}
			if in.AddressTaken == nil {
				address = candidate
				break
			}
			taken, err := in.AddressTaken(candidate)
			if err != nil {
				return domain.CreateMailboxResult{}, err
			}
			if !taken {
				address = candidate
				break
			}
		}
		if address == "" {
			return domain.CreateMailboxResult{}, ports.Unavailablef("could not allocate a unique address")
		}
	}
	key, err := NormalizeIdempotencyKey(in.IdempotencyKey)
	if err != nil {
		return domain.CreateMailboxResult{}, err
	}
	// An address is never re-issued (§9.7): if it was retired, a new mailbox under it
	// would receive mail intended for the previous owner. Generated addresses cannot
	// collide in practice, so this only bites the explicit-address path — which is
	// exactly the one a caller can steer.
	addressRetired := in.AddressRetired
	if addressRetired == nil && in.Address != "" {
		// The store's own record is the default. The HTTP create path used to pass
		// no callback, so on a self-hosted node, where an owner may name the
		// address, a purged address could be issued again (2026-12-18 R16).
		addressRetired = func(candidate string) (bool, error) {
			return s.tenantStore.AddressRetired(ctx, domain.AddressTombstoneDigest(candidate))
		}
	}
	if addressRetired != nil && address != "" {
		retired, err := addressRetired(address)
		if err != nil {
			return domain.CreateMailboxResult{}, err
		}
		if retired {
			return domain.CreateMailboxResult{}, ports.Conflictf("address_retired: this address cannot be issued again")
		}
	}
	now := principal.ServerTimeMs

	// The lifecycle template is chosen by source. A subscription create must not fall back
	// to the free template, because that is what made "paid" mean "free with no cap" before
	// T57: the free limits were applied unconditionally while the subscription counter was
	// never consulted. Now the paid source requires approved terms, and asking for paid
	// without them is refused rather than silently downgraded.
	windowMs := int64(freeLifetimeMs)
	maxMessages := freeMaxMessages
	allowExtension := false
	reserved := in.ReservedBytes
	subscriptionLimit := 0
	maxMessageBytes := DefaultMaxMessageBytes
	maxAttachmentBytes := DefaultMaxAttachmentBytes
	if in.Source == domain.EntitlementSubscription {
		if in.PaidTerms == nil {
			return domain.CreateMailboxResult{}, ports.Unavailablef("no paid terms are configured for this deployment")
		}
		terms := *in.PaidTerms
		if terms.AcceptWindowMs > 0 {
			windowMs = terms.AcceptWindowMs
		}
		if terms.MessagesPerMailbox > 0 {
			maxMessages = terms.MessagesPerMailbox
		}
		allowExtension = terms.AllowExtension
		subscriptionLimit = terms.DailyCredits
		if reserved <= 0 {
			reserved = terms.ReservedBytes
		}
		// The byte ceilings the tier promises. A zero term keeps the free default rather than
		// becoming unlimited, matching how the stored column is read.
		if terms.MaxMessageBytes > 0 {
			maxMessageBytes = terms.MaxMessageBytes
		}
		if terms.MaxAttachmentBytes > 0 {
			maxAttachmentBytes = terms.MaxAttachmentBytes
		}
	}
	if reserved <= 0 {
		reserved = OfficialFreeReservedBytes
	}

	acceptUntil := now + windowMs
	readUntil := acceptUntil + closedReadOnlyMs
	lease := readUntil
	if EnforcesReadLease(principal) {
		if candidate := now + OfficialReadLeaseWindow(in.ReadLeaseMs); candidate < lease {
			lease = candidate
		}
	}
	mailbox := domain.TenantMailbox{
		OwnerID:                 principal.OwnerID,
		DomainID:                in.DomainID,
		Address:                 address,
		Status:                  "receiving",
		AcceptedMessageCount:    0,
		MaxMessages:             maxMessages,
		CreatedAtMs:             now,
		AcceptUntilMs:           acceptUntil,
		ReadUntilMs:             readUntil,
		OfflineReadLeaseUntilMs: lease,
		PolicyVersion:           principal.PolicyVersion,
		EntitlementSource:       string(in.Source),
		Revision:                1,
		ReservedBytes:           reserved,
		AllowExtension:          allowExtension,
		MaxMessageBytes:         maxMessageBytes,
		MaxAttachmentBytes:      maxAttachmentBytes,
	}
	// §9.1: an official account holds one receiving mailbox at a time, on every source, so a paid
	// day's ten creations cannot all be receiving at once. The store counts under its own lock.
	maxReceiving := 0
	if principal.Deployment == domain.DeploymentOfficial {
		maxReceiving = 1
		if in.Source == domain.EntitlementSubscription && in.PaidTerms != nil && in.PaidTerms.ConcurrentMailboxes > 0 {
			maxReceiving = in.PaidTerms.ConcurrentMailboxes
		}
	}
	// DEC-07's one a day is the official service's. A self-hosted node reports free_limit 0, "not metered", and
	// its creates are held to that. The deployment decides, not the snapshot's FreeLimit: a zero there on an
	// official account must stay a refusal.
	freeLimit := FreeDailyLimit
	if principal.Deployment != domain.DeploymentOfficial {
		freeLimit = domain.UnmeteredFreeLimit
	}
	if in.FreeDailyLimit > 0 {
		freeLimit = in.FreeDailyLimit
	}
	req := domain.CreateMailboxRequest{
		Mailbox:           mailbox,
		Source:            in.Source,
		Day:               UTCDay(now),
		FreeLimit:         freeLimit,
		SubscriptionLimit: subscriptionLimit,
		IdempotencyKey:    key,
		NowMs:             now,
		// The deployment recorded on a tenant row this create provisions comes from the
		// principal, not from a constant here: the same service serves the official and
		// self-hosted deployments, and a row that named the wrong one would misreport which
		// invariants (notably the DEC-22 read lease) applied to that owner.
		Deployment:   string(principal.Deployment),
		MaxReceiving: maxReceiving,
	}
	if in.Capacity != nil {
		gate := *in.Capacity
		if gate.Reserve <= 0 {
			gate.Reserve = reserved
		}
		if gate.NowMs <= 0 {
			gate.NowMs = now
		}
		req.Capacity = &gate
	}
	return s.tenantStore.CreateMailboxWithEntitlement(ctx, req)
}

// CommitInboundDelivery forwards a parsed inbound delivery to the tenant store's
// atomic three-message commit, applying the official policy constants. The service
// adds the deadline/policy material the transport does not know; the store owns
// the transaction.
func (s *Service) CommitInboundDelivery(ctx context.Context, d domain.InboundDelivery) (domain.InboundResult, error) {
	if s.tenantStore == nil {
		return domain.InboundResult{}, ports.Unavailablef("tenant store is not configured")
	}
	if d.OwnerID == "" || d.MailboxID == 0 || d.DeliveryID == "" {
		return domain.InboundResult{}, ports.Invalidf("delivery requires owner, mailbox and delivery id")
	}
	if d.MaxMessages <= 0 {
		d.MaxMessages = freeMaxMessages
	}
	if d.ClosedReadOnlyMs <= 0 {
		d.ClosedReadOnlyMs = closedReadOnlyMs
	}
	return s.tenantStore.CommitInboundDelivery(ctx, d)
}

// DeliverInbound is the service-level entry a transport calls: it resolves the
// owner's principal, enforces the receive capability, and then commits the
// delivery. A principal without receive is refused before any transaction opens, so
// a restricted account cannot even attempt to occupy a mailbox slot.
func (s *Service) DeliverInbound(ctx context.Context, ownerID string, nowMs int64, d domain.InboundDelivery) (domain.InboundResult, error) {
	principal, err := s.CurrentPrincipal(ctx, ownerID, nowMs)
	if err != nil {
		return domain.InboundResult{}, err
	}
	if !Allows(principal, CapReceive) {
		return domain.InboundResult{}, ports.Conflictf("capability_not_allowed: receive is disabled for this account")
	}
	d.OwnerID = principal.OwnerID
	return s.CommitInboundDelivery(ctx, d)
}

// QuotaLedger returns the owner's recorded daily consumption, per source. The
// gateway ledger is the authority for remaining quota, not a client-side count.
func (s *Service) QuotaLedger(ctx context.Context, ownerID, day string) ([]domain.QuotaLedgerRow, error) {
	if s.tenantStore == nil {
		return nil, ports.Unavailablef("tenant store is not configured")
	}
	return s.tenantStore.QuotaLedger(ctx, ownerID, day)
}

// SpendableGrants returns the owner's gifts that can pay for a mailbox at nowMs, earliest expiry first.
func (s *Service) SpendableGrants(ctx context.Context, ownerID string, nowMs int64) ([]domain.SpendableGrant, error) {
	if s.tenantStore == nil {
		return nil, ports.Unavailablef("tenant store is not configured")
	}
	return s.tenantStore.SpendableGrants(ctx, ownerID, nowMs)
}

// Capacity reads a scope's aggregate counters so the entitlements endpoint can
// report how much of the global bound is in use.
func (s *Service) Capacity(ctx context.Context, scope string) (domain.MailboxCapacity, error) {
	if s.tenantStore == nil {
		return domain.MailboxCapacity{}, ports.Unavailablef("tenant store is not configured")
	}
	return s.tenantStore.Capacity(ctx, scope)
}

// ReleaseMailboxReservation is called once a mailbox's read window has ended, to
// return its reserved bytes to the scope. It never deletes content, so it is safe
// to call from a cleanup tick that races a reader.
func (s *Service) ReleaseMailboxReservation(ctx context.Context, ownerID, scope string, mailboxID, nowMs int64) error {
	if s.tenantStore == nil {
		return ports.Unavailablef("tenant store is not configured")
	}
	return s.tenantStore.ReleaseMailboxReservation(ctx, ownerID, scope, mailboxID, nowMs)
}

// OfficialReadLeaseWindow is the DEC-22 offline read window a deployment applies: the configured
// value, or the 60-second ceiling when it is unset or above the ceiling. The create path and the
// online renewal both use it, so a mailbox is never created with one window and renewed with another.
func OfficialReadLeaseWindow(configuredMs int64) int64 {
	if configuredMs <= 0 || configuredMs > maxOfficialLeaseMs {
		return maxOfficialLeaseMs
	}
	return configuredMs
}
