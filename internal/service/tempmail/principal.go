package tempmail

import (
	"context"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// LocalOwnerID is the fixed owner the embedded single-user instance resolves to.
// It is not an official account: the current Docker keeps working with no Sign in
// with Apple and no hosted registration.
const LocalOwnerID = "local-owner"

// Capability names used by Allows and by transport-layer gating. Kept as a closed
// set so a typo cannot silently grant something.
const (
	CapReceive          = "receive"
	CapSend             = "send"
	CapExtend           = "extend"
	CapRawExport        = "raw_export"
	CapShares           = "shares"
	CapOwnerDomainAdmin = "owner_domain_admin"
	CapOwnerPolicyAdmin = "owner_policy_admin"
)

// LocalOwnerPrincipal builds the principal for the embedded deployment: a single
// owner with full node-owner capabilities but no anonymous outbound, and an
// unmetered free entitlement (the embedded instance has no official daily quota).
func LocalOwnerPrincipal(nowMs int64) domain.GatewayPrincipal {
	return domain.GatewayPrincipal{
		OwnerID:    LocalOwnerID,
		Deployment: domain.DeploymentLocal,
		Capabilities: domain.GatewayCapabilities{
			Receive:          true,
			Send:             false,
			Extend:           true,
			RawExport:        true,
			Shares:           true,
			OwnerDomainAdmin: true,
			OwnerPolicyAdmin: true,
		},
		Entitlement: domain.EntitlementSnapshot{
			Day:                "local",
			FreeUsed:           0,
			FreeLimit:          0,
			SubscriptionActive: false,
		},
		PolicyVersion: "local_v1",
		ServerTimeMs:  nowMs,
	}
}

// ValidatePrincipal enforces the principal invariants: a non-empty owner, a known
// deployment and a positive server time. An official principal must additionally
// carry a quota day so a stale snapshot cannot be mistaken for an unmetered one.
func ValidatePrincipal(p domain.GatewayPrincipal) error {
	if p.OwnerID == "" {
		return ports.Invalidf("principal owner is required")
	}
	switch p.Deployment {
	case domain.DeploymentOfficial, domain.DeploymentSelfHosted, domain.DeploymentLocal:
	default:
		return ports.Invalidf("unknown deployment %q", string(p.Deployment))
	}
	if p.ServerTimeMs <= 0 {
		return ports.Invalidf("principal server time is required")
	}
	if p.Deployment == domain.DeploymentOfficial && p.Entitlement.Day == "" {
		return ports.Invalidf("official principal requires an entitlement day")
	}
	return nil
}

// RequirePrincipal rejects a missing principal: a public gateway resource is
// unreachable without one. A present principal is validated before use.
func RequirePrincipal(p *domain.GatewayPrincipal) (domain.GatewayPrincipal, error) {
	if p == nil {
		return domain.GatewayPrincipal{}, ports.Invalidf("principal required")
	}
	if err := ValidatePrincipal(*p); err != nil {
		return domain.GatewayPrincipal{}, err
	}
	return *p, nil
}

// SubscriptionGrantsAt reports whether the entitlement funds a paid mailbox at nowMs: the subscription is active
// or in grace, and its paid allocation has not ended. The deadline is checked at the request's own time because
// the status is a snapshot — fetched, cached, and recomputed by Control only when Apple or the reconcile says
// something — and a period that ended in between must stop allocating then, not at the next recomputation
// (2026-12-01 R37). A zero deadline is one Control did not state, and the status alone decides.
func SubscriptionGrantsAt(e domain.EntitlementSnapshot, nowMs int64) bool {
	if !e.SubscriptionActive {
		return false
	}
	return e.SubscriptionPaidUntilMs == 0 || nowMs < e.SubscriptionPaidUntilMs
}

// Allows reports whether the principal holds a capability.
func Allows(p domain.GatewayPrincipal, capability string) bool {
	switch capability {
	case CapReceive:
		return p.Capabilities.Receive
	case CapSend:
		return p.Capabilities.Send
	case CapExtend:
		return p.Capabilities.Extend
	case CapRawExport:
		return p.Capabilities.RawExport
	case CapShares:
		return p.Capabilities.Shares
	case CapOwnerDomainAdmin:
		return p.Capabilities.OwnerDomainAdmin
	case CapOwnerPolicyAdmin:
		return p.Capabilities.OwnerPolicyAdmin
	default:
		return false
	}
}

// EnforcesReadLease reports whether DEC-22's 60-second offline read lease applies.
// Only the official deployment imposes it; self-hosted and local do not.
func EnforcesReadLease(p domain.GatewayPrincipal) bool {
	return p.Deployment == domain.DeploymentOfficial
}

// LocalPrincipalResolver implements ports.PrincipalResolver for the embedded
// instance: every owner id resolves to the one local owner, with no account.
type LocalPrincipalResolver struct{}

func (LocalPrincipalResolver) ResolvePrincipal(_ context.Context, _ string, nowMs int64) (domain.GatewayPrincipal, error) {
	return LocalOwnerPrincipal(nowMs), nil
}

// Ensure the resolver satisfies the port.
var _ ports.PrincipalResolver = LocalPrincipalResolver{}
