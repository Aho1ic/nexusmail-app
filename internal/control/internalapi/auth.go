// Package internalapi authenticates calls between the control plane and the gateway (§3.2, §13.5).
//
// The whole point of this package is that a request arriving on a private network is not thereby
// trusted. §3.2 separates the control plane and the data plane into distinct deployments with distinct
// databases, and a network boundary does not authenticate anything: anything that can reach the port
// can send headers. So authority is carried by a credential this service can verify, and a bare header
// — however it is spelled — is not one.
//
// The concrete failure this prevents: a gateway that trusted `X-Control-Tenant: someone-else` would let
// any caller read another account's entitlements by asserting them. The test for it is simply "forge
// the header and get nothing", which is why the header names are treated as advisory metadata rather
// than as identity.
package internalapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrUnauthenticated covers a missing or unverifiable caller credential.
	ErrUnauthenticated = errors.New("the internal caller is not authenticated")
	// ErrScopeMissing covers an authenticated caller that lacks the required scope.
	ErrScopeMissing = errors.New("the internal caller lacks the required scope")
	// ErrAudienceMismatch covers a credential minted for another service.
	ErrAudienceMismatch = errors.New("the credential is for another audience")
	// ErrCredentialExpired covers an expired caller credential.
	ErrCredentialExpired = errors.New("the internal credential expired")
	// ErrStaleVersion covers a routing/config version older than the one in force.
	ErrStaleVersion = errors.New("the version is older than the one in force")
)

// Scopes an internal caller can hold. They are separate so the gateway's ability to read entitlements
// does not imply the ability to acknowledge a config rollout.
const (
	ScopeEntitlementRead = "entitlement.read"
	ScopeConfigAck       = "config.ack"
	ScopeCommandReceipt  = "command.receipt"
	ScopeRouteRead       = "route.read"
	// ScopePersonalMailWake lets the official watcher ask for a personal-mail push. The watcher authenticates
	// with its own key and audience, so this is the only thing its credential can do here.
	ScopePersonalMailWake = "personal_mail.wake"
	// ScopeCallsReport lets the gateway deliver its request log rows; ScopeUsageReport lets it deliver its daily
	// committed counts. Both are write-only: neither lets the gateway read anything back.
	ScopeCallsReport = "calls.report"
	ScopeUsageReport = "usage.report"
)

// Caller is an authenticated internal caller.
type Caller struct {
	// Service names the caller, for logs and audit.
	Service string
	// Audience is who the credential was minted for. It must match this deployment, so a credential
	// stolen from another service cannot be replayed here.
	Audience    string
	Scopes      []string
	ExpiresAtMs int64
}

// HasScope reports whether the caller holds a scope.
func (c Caller) HasScope(scope string) bool {
	for _, held := range c.Scopes {
		if held == scope {
			return true
		}
	}
	return false
}

// Credential is the bearer value an internal caller presents.
//
// It is `base64(payload).base64(HMAC)`, keyed with a secret shared only with the gateway. Signing rather
// than table lookup means a rotation is a key swap rather than a migration, and it means the gateway
// does not need a network round trip to the control plane to authorize a call.
type Credential struct {
	Service     string   `json:"svc"`
	Audience    string   `json:"aud"`
	Scopes      []string `json:"scope"`
	IssuedAtMs  int64    `json:"iat"`
	ExpiresAtMs int64    `json:"exp"`
	// Nonce makes two credentials for the same service distinct, so one cannot be replayed as another.
	Nonce string `json:"jti"`
}

// Authenticator verifies internal caller credentials.
type Authenticator struct {
	key      []byte
	audience string
	now      func() time.Time
	// clockSkew tolerates small clock differences between the two deployments.
	clockSkew time.Duration
}

// NewAuthenticator builds the authenticator.
func NewAuthenticator(key []byte, audience string, now func() time.Time) (*Authenticator, error) {
	if len(key) < 32 {
		// The MAC is only as strong as the key; a short one can be guessed, which is the same as
		// having no authentication.
		return nil, errors.New("internal authentication requires a key of at least 32 bytes")
	}
	if audience == "" {
		// Without an audience a credential from any deployment is accepted here.
		return nil, errors.New("internal authentication requires an audience")
	}
	if now == nil {
		now = time.Now
	}
	return &Authenticator{key: key, audience: audience, now: now, clockSkew: 30 * time.Second}, nil
}

// Authenticate verifies a presented credential and returns the caller.
//
// Every failure is a refusal. There is no branch that returns a caller with default scopes, because a
// default is exactly what an attacker would aim for.
func (a *Authenticator) Authenticate(presented string) (Caller, error) {
	if strings.TrimSpace(presented) == "" {
		return Caller{}, ErrUnauthenticated
	}
	encoded, signature, ok := strings.Cut(presented, ".")
	if !ok || encoded == "" || signature == "" {
		return Caller{}, ErrUnauthenticated
	}
	expected := a.sign(encoded)
	if subtle.ConstantTimeCompare([]byte(signature), []byte(expected)) != 1 {
		return Caller{}, ErrUnauthenticated
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Caller{}, ErrUnauthenticated
	}
	var credential Credential
	if err := json.Unmarshal(payload, &credential); err != nil {
		return Caller{}, ErrUnauthenticated
	}
	if credential.Audience != a.audience {
		return Caller{}, ErrAudienceMismatch
	}
	now := a.now()
	if credential.ExpiresAtMs == 0 || now.After(time.UnixMilli(credential.ExpiresAtMs).Add(a.clockSkew)) {
		return Caller{}, ErrCredentialExpired
	}
	if credential.IssuedAtMs != 0 && time.UnixMilli(credential.IssuedAtMs).After(now.Add(a.clockSkew)) {
		// Issued in the future: not something this deployment just minted.
		return Caller{}, ErrUnauthenticated
	}
	return Caller{
		Service: credential.Service, Audience: credential.Audience,
		Scopes: credential.Scopes, ExpiresAtMs: credential.ExpiresAtMs,
	}, nil
}

// RequireScope authenticates and checks a scope in one step, so a handler cannot authenticate and then
// forget the scope check.
func (a *Authenticator) RequireScope(presented, scope string) (Caller, error) {
	caller, err := a.Authenticate(presented)
	if err != nil {
		return Caller{}, err
	}
	if !caller.HasScope(scope) {
		return Caller{}, fmt.Errorf("%w: %s", ErrScopeMissing, scope)
	}
	return caller, nil
}

// Issue mints a credential. It exists for the control plane's own outbound calls and for tests; the
// gateway only ever verifies.
func (a *Authenticator) Issue(service string, scopes []string, ttl time.Duration, nonce string) (string, error) {
	now := a.now()
	credential := Credential{
		Service: service, Audience: a.audience, Scopes: scopes,
		IssuedAtMs: now.UnixMilli(), ExpiresAtMs: now.Add(ttl).UnixMilli(), Nonce: nonce,
	}
	payload, err := json.Marshal(credential)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	return encoded + "." + a.sign(encoded), nil
}

// sign returns the base64url MAC over the encoded payload.
func (a *Authenticator) sign(encoded string) string {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(encoded))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// RouteBasePath is where the internal command surface is mounted on the control plane
// (§13.5). It is declared here, next to the credential format and the command shape, because the two
// deployments must agree on all three or the chain breaks in a way that looks like a credential
// failure: the control plane would mount a path the gateway never polls, and every grant would stay
// pending with nothing in either log saying why.
const RouteBasePath = "/internal/v1/commands"

// HeaderName is the header the credential is presented in.
//
// The name is explicit about what it holds so nobody is tempted to put an identity in a bare header:
// the value is a signed credential, not a claim about who the caller is.
const HeaderName = "X-NexusMail-Internal-Credential"

// TenantHeader is the advisory header naming the subject of a call.
//
// It is deliberately named "Hint" in its documentation and is never used for authorization: the
// subject comes from the authenticated credential's caller and the concrete resource being addressed.
// It exists so logs can correlate a call, which is why forging it changes nothing.
const TenantHeader = "X-NexusMail-Tenant-Hint"

// VerifyFromRequest is the shape a gateway handler uses: it extracts the credential header and
// verifies it, so no handler reads the credential itself and no handler can accidentally treat the
// tenant hint as identity.
func (a *Authenticator) VerifyFromRequest(header func(string) string, scope string) (Caller, error) {
	if header == nil {
		return Caller{}, ErrUnauthenticated
	}
	return a.RequireScope(header(HeaderName), scope)
}

// ContextKey is the context key an authenticated caller is stored under.
type ContextKey struct{}

// WithCaller returns a context carrying the caller.
func WithCaller(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, ContextKey{}, caller)
}

// CallerFrom returns the caller from a context.
func CallerFrom(ctx context.Context) (Caller, bool) {
	caller, ok := ctx.Value(ContextKey{}).(Caller)
	return caller, ok
}
