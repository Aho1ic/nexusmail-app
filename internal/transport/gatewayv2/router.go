// Package gatewayv2 serves the hosted Gateway data plane (/api/gateway/v2).
//
// Every route below is owner-scoped: the handler resolves a principal from the
// authenticated request and passes the owner into the store, so a resource id from
// another tenant matches no row. The package deliberately owns its own routing rather
// than reusing the v1 handlers, because the v1 surface is the embedded single-user
// API and its promises cannot be tightened without breaking existing clients.
package gatewayv2

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/control/calllog"
	"nexusmail/internal/control/config"
	"nexusmail/internal/controltoken"
	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/realtime"
	"nexusmail/internal/service/tempmail"
)

// OwnedHub is the owner-scoped fan-out, aliased so callers of this package do not
// need to import the realtime package to construct the router.
type OwnedHub = realtime.OwnedHub

// NewOwnedHub constructs the owner-scoped hub, for callers that build a router.
func NewOwnedHub() *OwnedHub { return realtime.NewOwnedHub() }

// errorsIs is errors.Is, kept as a local name so the error mapping below reads as a
// single table rather than alternating with a package prefix.
func errorsIs(err, target error) bool { return errors.Is(err, target) }

// PrincipalSource resolves the owner a request is authorized as, plus the
// deployment's policy snapshot. The transport does not decide the owner: with
// cookie sessions the owner comes from the session, and with a hosted bearer token
// it comes from the token's subject. Both go through this one seam so neither can
// invent an owner by passing a field in the payload.
type PrincipalSource interface {
	// PrincipalForRequest returns the authenticated owner for this request, or an
	// error the middleware turns into 401. An empty owner is never valid.
	PrincipalForRequest(c *gin.Context) (string, error)
	// ResolvePrincipal returns the policy snapshot and server time for that owner.
	ResolvePrincipal(c *gin.Context, ownerID string) (domain.GatewayPrincipal, error)
}

// RouterDeps is what the v2 routes need. Only the tenant store and a principal
// source are required; the rest degrade to a clear error rather than a nil panic.
type RouterDeps struct {
	Tenants    ports.GatewayTenantStore
	Service    *tempmail.Service
	DomainRepo ports.TempDomainRepo
	Blobs      ports.BlobStore
	Principal  PrincipalSource
	// EnforceReadLease reports whether the official DEC-22 window applies. It is
	// injected rather than derived from the principal so a self-hosted deployment
	// cannot be talked into enforcing (or skipping) it by a policy field.
	EnforceReadLease bool
	// ReadLeaseMs is the configured DEC-22 window (capped at 60s). Zero means the default.
	ReadLeaseMs int64
	// InstanceID is what /capabilities reports as instance_id.
	InstanceID string
	// Events is the owner-scoped hub. Nil disables the stream with a clear error
	// rather than falling back to an unscoped broadcast.
	Events *OwnedHub
	// MailboxEvents receives the mailbox-change announcements. Nil uses Events; a test sets it to
	// observe them without a WebSocket.
	MailboxEvents OwnerEventSink
	// CapacityMessages and CapacityBytes are the global receiving ceilings a create is
	// gated on (§9.1), and CapacityScope names the scope they are counted in. They are
	// injected rather than read from a global so a deployment states its own bound, and they
	// are passed at all because leaving the gate unarmed was how the documented ceilings came
	// to be enforced nowhere.
	//
	// A zero value means unlimited and is the caller's explicit choice; the composition roots
	// fill these from configuration, whose defaults are the spec's launch bounds.
	CapacityMessages int
	CapacityBytes    int64
	// CapacityScope is the counter scope, e.g. "domain:1". Empty derives one per receiving
	// domain so two domains cannot exhaust each other's budget.
	CapacityScope string
	// PurchaseEnabled is the deployment's sales switch (§11.2). It is reported by
	// /capabilities so a client can hide the store entry point, and it is read from
	// configuration whose loader refuses to start with sales on before the paid chain can
	// authenticate a buyer — the response field is the *report* of that decision, never the
	// place the decision is made.
	PurchaseEnabled bool
	// OwnerAdmin mounts the owner-domain management surface. It is false on the official
	// deployment, where nobody owns a receiving domain: the platform does. It is a
	// constructor flag rather than a per-request check because the decision is a property
	// of the deployment, and a route that is never registered cannot be reached by a
	// capability mistake.
	OwnerAdmin bool
	// Config is the stale-configuration refusal a create consults (§17.3, §13.5). A zero value
	// means this node follows no published configuration — the self-hosted shape, where there is
	// no control plane to publish one — and the gate then does nothing.
	Config ConfigGate
	// TemporaryMail reports the temporary_mail section of the routes document this node applied, and false while the
	// document has none (ConfigClient.TemporaryMail). Nil means this node follows no published configuration.
	TemporaryMail func() (config.TemporaryMail, bool)
	// ReservedLocalPart is the name no mailbox may have, on any domain: the inbound self-test's. Empty reserves none.
	ReservedLocalPart string
	// QuotaExemptOwners are the accounts whose free daily allowance is tempmail.ExemptFreeDailyLimit
	// (NEXUSMAIL_GATEWAY_QUOTA_EXEMPT_OWNERS). Nil exempts nobody.
	QuotaExemptOwners map[string]bool
	// LiveActivities pushes the temporary-mailbox Live Activity's updates over APNs. Nil (no APNs key configured)
	// answers the registration with 501 and pushes nothing.
	LiveActivities *LiveActivities
}

// freeDailyLimit is the allowance a create for this owner is held to; zero means the service default.
func (rt *Router) freeDailyLimit(ownerID string) int {
	if rt.deps.QuotaExemptOwners[ownerID] {
		return tempmail.ExemptFreeDailyLimit
	}
	return 0
}

// reportedFreeLimit is the free_limit a quota response states, so an exempt account is not shown an
// exhausted allowance it is not held to.
func (rt *Router) reportedFreeLimit(principal domain.GatewayPrincipal) int {
	if rt.deps.QuotaExemptOwners[principal.OwnerID] {
		return tempmail.ExemptFreeDailyLimit
	}
	return principal.Entitlement.FreeLimit
}

// Router mounts the v2 routes on a group.
type Router struct {
	router *gin.RouterGroup
	deps   RouterDeps
}

// Register mounts every v2 endpoint under /api/gateway/v2 on a router that has
// already authenticated the request.
//
// Authentication is a prerequisite, not something this package performs: the caller
// installs its session or bearer middleware first, and PrincipalForRequest is only
// meaningful afterwards. Splitting it that way means the hosted and embedded
// deployments can use different credential systems without either of them being able
// to skip the principal resolution that follows.
//
// The ping is the exception: it is on the group itself, so a probe needs no account.
func Register(group *gin.RouterGroup, deps RouterDeps) *Router {
	group.GET(pingPath, ping)
	scoped := group.Group("")
	scoped.Use(requirePrincipal(deps.Principal))
	rt := &Router{router: scoped, deps: deps}
	rt.mount()
	return rt
}

func (rt *Router) mount() {
	rt.router.GET("/capabilities", rt.getCapabilities)
	rt.router.GET("/me/entitlements", rt.getEntitlements)
	rt.router.GET("/domains", rt.listDomains)

	rt.router.GET("/mailboxes", rt.listMailboxes)
	rt.router.POST("/mailboxes", rt.createMailbox)
	rt.router.GET("/mailboxes/:id", rt.getMailbox)
	rt.router.DELETE("/mailboxes/:id", rt.deleteMailbox)
	rt.router.POST("/mailboxes/:id/extend", rt.extendMailbox)
	rt.router.PUT("/mailboxes/:id/live-activity", rt.registerLiveActivity)
	rt.router.DELETE("/mailboxes/:id/live-activity", rt.unregisterLiveActivity)
	rt.router.GET("/mailboxes/:id/messages", rt.listMessages)
	// The idempotency-key lookup is how a client that lost the response to a create learns what
	// happened to its key, rather than replaying the create and hoping. The create is synchronous,
	// so a key that is recorded is a completed task and a key that is not is unknown: the
	// contract's `pending`/`failed` states are unreachable here by construction and the response
	// reports `completed` only for a mailbox the store can actually produce.
	rt.router.GET("/operations/:key", rt.getOperation)

	rt.router.GET("/messages/:id", rt.getMessage)
	rt.router.PATCH("/messages/:id", rt.patchMessage)
	rt.router.DELETE("/messages/:id", rt.deleteMessage)
	rt.router.GET("/messages/:id/raw", rt.getRawMessage)
	rt.router.GET("/messages/:id/attachments/:attachment_id", rt.getAttachment)
	// The event stream needs the raw connection, so it is mounted with the same
	// principal middleware but its own upgrade handler.
	rt.router.GET("/events", rt.serveEvents(rt.deps.Events))
	// Owner management exists only on a deployment that has an owner. The handler also
	// checks the capability, but the route is not registered at all when the deployment
	// is the official one: two independent reasons the surface is unreachable is the
	// right number when the alternative is exposing another deployment's domains.
	if rt.deps.OwnerAdmin {
		rt.router.GET(ownerDomainsPath, rt.listOwnerDomains)
	}
}

// principalKey is the context key holding the resolved principal.
const principalKey = "gateway_principal"

// requirePrincipal rejects a request that has no authenticated owner before any
// handler runs, so no route can act ownerless. It also resolves the policy snapshot
// once, so a handler cannot consult a different snapshot than the one the request was
// authorized against.
func requirePrincipal(source PrincipalSource) gin.HandlerFunc {
	return func(c *gin.Context) {
		if source == nil {
			fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway principal source is not configured")
			return
		}
		ownerID, err := source.PrincipalForRequest(c)
		if err != nil || ownerID == "" {
			calllog.MarkReason(c, refusalReason(err))
			fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
			return
		}
		principal, err := source.ResolvePrincipal(c, ownerID)
		if err != nil {
			fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
			return
		}
		// A resolved principal must be internally consistent; a broken one would give
		// the handler an authority it cannot reason about.
		if _, err := tempmail.RequirePrincipal(&principal); err != nil {
			fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
			return
		}
		c.Set(principalKey, principal)
		c.Next()
	}
}

// refusalReason is the request log's word for why a credential was refused, or "" for an error that says nothing
// about the credential. The answer to the caller is the same for all of them.
func refusalReason(err error) string {
	switch {
	case errors.Is(err, ErrNoCredential):
		return calllog.ReasonNoCredential
	case errors.Is(err, controltoken.ErrExpired):
		return calllog.ReasonCredentialExpired
	case errors.Is(err, ErrSessionEnded):
		return calllog.ReasonSessionEnded
	case errors.Is(err, controltoken.ErrMalformed), errors.Is(err, controltoken.ErrBadSignature),
		errors.Is(err, controltoken.ErrMissingSubject):
		return calllog.ReasonCredentialInvalid
	default:
		return ""
	}
}

// ping answers a probe that asks whether this entry reaches the gateway. It reads nothing, so it stays up while a
// dependency is down; /readyz is what checks those.
func ping(c *gin.Context) {
	// An answer kept by something in between would hide an outage.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// principalOf returns the principal the middleware resolved. The boolean is false
// only if a handler is mounted outside the middleware, which is a wiring bug: the
// caller then fails the request rather than treating it as anonymous.
func principalOf(c *gin.Context) (domain.GatewayPrincipal, bool) {
	value, ok := c.Get(principalKey)
	if !ok {
		return domain.GatewayPrincipal{}, false
	}
	principal, ok := value.(domain.GatewayPrincipal)
	return principal, ok
}

// fail writes the uniform error envelope. The v2 surface uses one shape so a client
// parses errors once.
func fail(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{
		"code":       code,
		"message":    message,
		"request_id": c.GetString("request_id"),
	}})
}

// writeServiceError maps the ports sentinel vocabulary to statuses. The mapping is
// explicit rather than sniffed from the message, and an unclassified error is
// redacted: only a class the producer declared may reach the client.
func writeServiceError(c *gin.Context, err error) {
	switch {
	case errorsIs(err, ports.ErrNotFound):
		fail(c, http.StatusNotFound, "resource_not_found", "resource not found")
	case errorsIs(err, ports.ErrGone):
		fail(c, http.StatusGone, "content_expired", "content expired")
	case errorsIs(err, ports.ErrActiveMailboxExists):
		fail(c, http.StatusConflict, "active_mailbox_exists", "the account already has a mailbox receiving mail")
	case errorsIs(err, ports.ErrConflict):
		fail(c, http.StatusConflict, "conflict", err.Error())
	case errorsIs(err, ports.ErrUnauthorized):
		fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
	case errorsIs(err, ports.ErrInvalidInput):
		fail(c, http.StatusBadRequest, "invalid_request", err.Error())
	case errorsIs(err, ports.ErrExhausted):
		fail(c, http.StatusTooManyRequests, "quota_exhausted", err.Error())
	case errorsIs(err, ports.ErrUnavailable):
		fail(c, http.StatusServiceUnavailable, "capacity_unavailable", err.Error())
	case errorsIs(err, ports.ErrTooLarge):
		fail(c, http.StatusRequestEntityTooLarge, "message_too_large", err.Error())
	default:
		fail(c, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}
