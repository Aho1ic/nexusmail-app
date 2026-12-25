package gatewayv2

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/controltoken"
	"nexusmail/internal/domain"
)

// OfficialPrincipalSource resolves the owner of an official request from the bearer token the
// Control plane issued (T57, DEC-28).
//
// Before this, the *only* principal source in the repository resolved every request to the
// embedded local owner on a single-user machine, and the official data plane had no mount at
// all. The consequence was not a subtle one: a request against the official gateway could not
// name a real account, so paid resources could not be created or read even if every other part
// of the chain had worked.
//
// The division of authority is deliberate and stated here because it is the security property
// a reader should check: this source answers *who* the caller is. It does not answer whether the
// account is active, and it does not read entitlement state. Those belong to Control, which
// alone can see a deletion or a suspension; a token proves identity for its short lifetime and
// nothing else. That is also why the token's TTL is minutes rather than hours.
type OfficialPrincipalSource struct {
	// Key is Control's public verification key. It is required: a source without a key could
	// only accept unsigned credentials, which is the same thing as accepting anyone. It is the
	// public half on purpose — this process can check a token and cannot mint one, so a
	// compromise of the data plane does not yield a credential Control would accept.
	Key ed25519.PublicKey
	// Deployment stamps the resolved principal, so policy decisions that hinge on
	// official-vs-self-hosted (the DEC-22 read lease) cannot be steered by a request.
	Deployment domain.GatewayDeployment
	// PolicyVersion is the policy snapshot a request is authorized against.
	PolicyVersion string
	// now is injectable so a test can drive expiry rather than wait for it.
	now func() time.Time
	// Revoked is the set of sessions Control reported as ended (the session.end command). Nil accepts every
	// verified credential, as before.
	Revoked *SessionRevocations
	// Entitlement resolves the account's live entitlement snapshot. It is an interface because
	// the Gateway must not read another service's database: the state comes from Control, and a
	// nil resolver means "identity only", which is reported as no paid capability rather than as
	// an assumed default.
	Entitlement EntitlementResolver
}

// EntitlementResolver supplies the entitlement snapshot for an official owner.
//
// It exists as a seam rather than a direct call so the dependency direction stays
// Gateway -> Control and never the reverse, and so the "no resolver configured" case is
// representable: an official deployment without it can authenticate a caller but must not
// invent an allowance for them.
type EntitlementResolver interface {
	// Entitlement returns the owner's snapshot. An unknown owner is not an error to invent
	// state for; the caller decides what an absent snapshot means.
	Entitlement(ctx context.Context, ownerID string, nowMs int64) (domain.EntitlementSnapshot, error)
}

// ErrNotConfigured is returned when the source has no key, so the mount can report a
// configuration fault rather than resolve an owner it never verified.
var ErrNotConfigured = errors.New("official principal source requires Control's Ed25519 public key")

// NewOfficialPrincipalSource builds the source, rejecting a key that is not an Ed25519 public key.
func NewOfficialPrincipalSource(key ed25519.PublicKey, deployment domain.GatewayDeployment, policyVersion string, entitlement EntitlementResolver, now func() time.Time) (*OfficialPrincipalSource, error) {
	if len(key) != ed25519.PublicKeySize {
		return nil, ErrNotConfigured
	}
	if now == nil {
		now = time.Now
	}
	return &OfficialPrincipalSource{
		Key: key, Deployment: deployment, PolicyVersion: policyVersion,
		Entitlement: entitlement, now: now,
	}, nil
}

// PrincipalForRequest extracts the bearer token and returns the subject it names.
func (s *OfficialPrincipalSource) PrincipalForRequest(c *gin.Context) (string, error) {
	presented := bearerToken(c.Request)
	if presented == "" {
		return "", ErrNoCredential
	}
	claims, err := controltoken.Verify(s.Key, presented, s.now())
	if err != nil {
		// The reason is not echoed: distinguishing "expired" from "bad signature" to an
		// unauthenticated caller tells an attacker which half of a guess was right, and tells a
		// legitimate client nothing it can act on beyond re-authenticating.
		return "", err
	}
	if s.Revoked != nil && s.Revoked.Ended(claims.Subject, claims.Session) {
		// Control has said this session ended (signed out, device revoked) or the account was deleted. The token
		// is still inside its clock, and this is what stops it acting here for the rest of it.
		return "", ErrSessionEnded
	}
	c.Set(credentialKey, credential{session: claims.Session, expiresAtMs: claims.ExpiresAt * 1000})
	return claims.Subject, nil
}

// ErrNoCredential is a request that presented no bearer credential.
var ErrNoCredential = errors.New("no bearer credential")

// ErrSessionEnded is a credential whose session Control reported as ended.
var ErrSessionEnded = errors.New("the credential's session has ended")

// credentialKey holds what PrincipalForRequest read from the credential, for ResolvePrincipal.
const credentialKey = "gateway_credential"

type credential struct {
	session     string
	expiresAtMs int64
}

// ResolvePrincipal builds the principal for a verified subject.
func (s *OfficialPrincipalSource) ResolvePrincipal(c *gin.Context, ownerID string) (domain.GatewayPrincipal, error) {
	principal, err := s.ResolveForOwner(context.Background(), ownerID, s.now().UnixMilli())
	if err != nil || c == nil {
		return principal, err
	}
	if value, ok := c.Get(credentialKey); ok {
		if read, ok := value.(credential); ok {
			principal.SessionID, principal.CredentialExpiresAtMs = read.session, read.expiresAtMs
		}
	}
	return principal, nil
}

// officialCapabilities is the capability set an official account is granted, and the decision it
// encodes is deliberate rather than a placeholder.
//
// Control's internal entitlement response carries a `capabilities` map (its vocabulary is
// export / share / outbound — see internal/control/entitlement/domain.go). The resolver
// deliberately does NOT read it into the principal, and the reasons are specific:
//
//  1. That map is the intersection "implemented ∩ approved plan terms ∩ this subject's grants"
//     over *commercial plan features*. No confirmed decision approves any of the three for the
//     official first phase: FreeDailyV1 sets AllowExport/AllowShare/AllowOutbound false, and
//     DEC-05 fixes the official first release as receive-only (官方首版只收信) — i.e. no
//     outbound. Honoring the map could therefore only ever *grant* something no decision
//     approves, which is exactly what this task forbids.
//  2. Control's `export` is not this surface's `raw_export`. Control's is the plan-gated export
//     job of §14.8 (`exports.create/download`); the gateway's `raw_export` is a self-only
//     download bounded by the read window, which §2.3 lists as 必须 for official free and §8.2's
//     capabilities example shows as `true`. Reading the former into the latter would revoke a
//     capability the spec requires.
//  3. `receive` and `extend` are product decisions, not plan fields: DEC-05/DEC-07 make receive
//     the free tier's capability and forbid extension (DEC-07; DEC-29 keeps paid the same). A
//     plan term must not be able to flip either, so they are never sourced from the map.
//
// The confirmed set is therefore: receive and raw_export on (DEC-05/DEC-07, §2.3/§8.2), send
// off (DEC-05 receive-only), extend off (DEC-07/DEC-29), shares off (§2.3: 官方默认禁用), and the
// owner-admin capabilities off (the official deployment has no owner of a receiving domain —
// internal/gatewayconfig.Config.ServesOwnerAdmin documents the same rule at the route level).
//
// When a later, confirmed decision approves a paid plan feature, the way to open it is to extend
// this set and cite that decision — not to start forwarding Control's map, which would open the
// three features at once without any of them being approved individually.
func officialCapabilities() domain.GatewayCapabilities {
	return domain.GatewayCapabilities{
		Receive:   true,
		RawExport: true,
	}
}

// ResolveForOwner builds the principal for an owner with the entitlement state looked up.
//
// It is exported so the entitlement lookup has one implementation shared by the transport and
// by tests, rather than each composing its own snapshot and disagreeing about what a
// subscription grants.
func (s *OfficialPrincipalSource) ResolveForOwner(ctx context.Context, ownerID string, nowMs int64) (domain.GatewayPrincipal, error) {
	principal := domain.GatewayPrincipal{
		OwnerID:       ownerID,
		Deployment:    s.Deployment,
		PolicyVersion: s.PolicyVersion,
		ServerTimeMs:  nowMs,
		// The capability set is the confirmed product decision, never an assumption: it is built
		// by officialCapabilities, whose comment states which decision each field rests on. The
		// resolver below only ever *adds* paid state to the snapshot; it never widens this.
		Capabilities: officialCapabilities(),
		Entitlement:  domain.EntitlementSnapshot{Day: utcDay(nowMs)},
	}
	if s.Entitlement == nil {
		// Identity without entitlement: the caller is authenticated, and paid state is
		// unknown, so nothing paid is granted. Receiving itself stays open because it is the
		// free tier's capability and does not depend on a subscription.
		return principal, nil
	}
	snapshot, err := s.Entitlement.Entitlement(ctx, ownerID, nowMs)
	if errors.Is(err, ErrEntitlementUnavailable) {
		// The sign-in is already verified (the token is the control plane's, checked here); only
		// the paid state is unknown. Reading mailboxes, messages and attachments the account
		// already has goes on; a create or a quota read answers 503 entitlement_unavailable
		// rather than guessing a plan. Failing every request as 401 during a control-plane blip
		// told the app the person was signed out.
		principal.Entitlement.Unavailable = true
		return principal, nil
	}
	if err != nil {
		return domain.GatewayPrincipal{}, err
	}
	// Carry the resolved snapshot through. The gateway's own ledger remains the authority for
	// what was consumed; this is what the request is authorized against.
	principal.Entitlement = snapshot
	if snapshot.Day == "" {
		principal.Entitlement.Day = utcDay(nowMs)
	}
	return principal, nil
}

// bearerToken reads the Authorization header.
func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	// A case-insensitive scheme match: RFC 7235 makes the scheme case-insensitive, and a client
	// sending "bearer" would otherwise fail authentication for a cosmetic reason.
	const prefix = "bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

// utcDay renders the UTC day an official principal must carry.
func utcDay(nowMs int64) string {
	return time.UnixMilli(nowMs).UTC().Format("2006-01-02")
}
