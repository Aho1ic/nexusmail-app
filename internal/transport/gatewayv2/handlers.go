package gatewayv2

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/control/config"
	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"
)

// serverTimeMs is the clock the responses report. It is the process clock, and the
// read decision does not depend on it — the store's stored deadlines are what the
// read path compares, so a skewed process clock can only misreport the time, never
// extend access.
func serverTimeMs() int64 { return time.Now().UnixMilli() }

// mailboxJSON renders a mailbox in the contract's shape. Ids are strings because the
// contract types them as opaque identifiers: a client that treated them as numbers
// would start doing arithmetic on them, and the official ids are not sequential
// per-owner values a client should reason about.
func mailboxJSON(m domain.TenantMailbox) gin.H {
	return gin.H{
		"id":                       strconv.FormatInt(m.ID, 10),
		"address":                  m.Address,
		"status":                   m.Status,
		"accepted_message_count":   m.AcceptedMessageCount,
		"max_messages":             m.MaxMessages,
		"created_at":               m.CreatedAtMs,
		"accept_until":             m.AcceptUntilMs,
		"read_until":               m.ReadUntilMs,
		"offline_read_lease_until": m.OfflineReadLeaseUntilMs,
		"policy_version":           m.PolicyVersion,
		"entitlement_source":       m.EntitlementSource,
		"revision":                 m.Revision,
	}
}

func (rt *Router) getCapabilities(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusInternalServerError, "internal_error", "principal missing")
		return
	}
	caps := principal.Capabilities
	// The shape is api/gateway-v2.openapi.yaml's GatewayCapabilities, which the native client and the
	// shared contract fixture decode. It used to be a flat object without instance_id, api_version,
	// auth_methods or the nested capabilities, so every conforming client failed to decode it and
	// treated the gateway as incompatible.
	document := gin.H{
		"instance_id":  rt.deps.InstanceID,
		"api_version":  APIVersion,
		"deployment":   wireDeployment(principal.Deployment),
		"auth_methods": authMethodsOf(principal.Deployment),
		"capabilities": gin.H{
			"receive":            caps.Receive,
			"send":               caps.Send,
			"extend":             caps.Extend,
			"raw_export":         caps.RawExport,
			"shares":             caps.Shares,
			"owner_domain_admin": caps.OwnerDomainAdmin,
			"owner_policy_admin": caps.OwnerPolicyAdmin,
		},
		"limits_version":   1,
		"server_time_ms":   serverTimeMs(),
		"purchase_enabled": rt.deps.PurchaseEnabled,
	}
	// `receive` stays true while creation is closed: the mailboxes that exist go on receiving, and an app that read
	// false would hide them.
	if section, published := rt.temporaryMail(principal); published {
		document["maintenance"] = gin.H{"accept_new": section.AcceptNew, "notice": section.Notice}
	}
	c.JSON(http.StatusOK, document)
}

// temporaryMail is the published temporary_mail section, for an account of the official service. It is false where
// the section says nothing: on a node of someone's own, and while the applied document has none.
func (rt *Router) temporaryMail(principal domain.GatewayPrincipal) (config.TemporaryMail, bool) {
	if rt.deps.TemporaryMail == nil || principal.Deployment != domain.DeploymentOfficial {
		return config.TemporaryMail{}, false
	}
	return rt.deps.TemporaryMail()
}

// refuseWhileClosed answers a create with the published notice while the service makes no new mailboxes, and reports
// whether it answered. It runs before anything else is asked of the request, so nothing is spent, and the person
// reads why even when their plan cannot be read either.
//
// A key that already made a mailbox is let through: the store answers it from its record and makes nothing.
func (rt *Router) refuseWhileClosed(c *gin.Context, principal domain.GatewayPrincipal) bool {
	section, published := rt.temporaryMail(principal)
	if !published || section.AcceptNew {
		return false
	}
	key, err := tempmail.NormalizeIdempotencyKey(c.GetHeader("Idempotency-Key"))
	if err == nil && key != "" && rt.deps.Tenants != nil {
		_, err := rt.deps.Tenants.LookupIdempotentMailbox(c.Request.Context(), principal.OwnerID, key)
		if err == nil || errorsIs(err, ports.ErrGone) {
			return false
		}
		if !errorsIs(err, ports.ErrNotFound) {
			writeServiceError(c, err)
			return true
		}
	}
	fail(c, http.StatusServiceUnavailable, "temporary_mail_closed", section.Notice)
	return true
}

// APIVersion is the v2 surface's version as /capabilities reports it.
const APIVersion = "2.0"

// wireDeployment maps a principal's deployment onto the contract's enum. The embedded
// single-user server's principal is "local", which the contract does not have: to a
// client it is a self-hosted node, and reporting a value outside the enum made the
// whole document undecodable.
func wireDeployment(deployment domain.GatewayDeployment) string {
	if deployment == domain.DeploymentOfficial {
		return string(domain.DeploymentOfficial)
	}
	return string(domain.DeploymentSelfHosted)
}

// authMethodsOf names how a client authenticates to this deployment, so it can tell an
// official bearer from a node's owner token before it asks for anything.
func authMethodsOf(deployment domain.GatewayDeployment) []string {
	switch deployment {
	case domain.DeploymentOfficial:
		return []string{"official_bearer"}
	case domain.DeploymentSelfHosted:
		return []string{"owner_token"}
	default:
		// The embedded server authenticates with its API key or a browser session.
		return []string{"api_key", "session"}
	}
}

// failEntitlementUnavailable answers a request that needs the account's plan while the control
// plane cannot be asked: 503, so the app retries instead of signing the person out.
func failEntitlementUnavailable(c *gin.Context) {
	c.Header("Retry-After", "30")
	fail(c, http.StatusServiceUnavailable, "entitlement_unavailable", "the account's plan cannot be read right now")
}

func (rt *Router) getEntitlements(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusInternalServerError, "internal_error", "principal missing")
		return
	}
	if principal.Entitlement.Unavailable {
		failEntitlementUnavailable(c)
		return
	}
	now := serverTimeMs()
	// The ledger is the authority for what has actually been consumed. The
	// principal's snapshot is what the request was authorized against; reporting the
	// ledger's own rows means a client sees real usage rather than the snapshot the
	// server happened to load.
	//
	// Answering from the snapshot alone when the service is absent was a silent no-op: an
	// account whose ledger could not be read saw "free_used: 0" and read it as "nothing used",
	// when the truth was "nothing was asked". §12.2 makes the gateway's ledger the authority,
	// so a deployment that cannot reach it must say so rather than invent a zero.
	if rt.deps.Service == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "the entitlement ledger is not configured")
		return
	}
	freeUsed := principal.Entitlement.FreeUsed
	rows, err := rt.deps.Service.QuotaLedger(c.Request.Context(), principal.OwnerID, tempmail.UTCDay(now))
	if err != nil {
		writeServiceError(c, err)
		return
	}
	for _, row := range rows {
		if row.Source == domain.EntitlementFreeDaily {
			freeUsed = row.Used
		}
	}
	// The gifts are read at the same instant the create path would judge them by, so a client that sees one
	// here can spend it. An empty list is written as [], not left out: "no gifts" is an answer.
	grants, err := rt.deps.Service.SpendableGrants(c.Request.Context(), principal.OwnerID, now)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	manualGrants := make([]gin.H, 0, len(grants))
	for _, grant := range grants {
		manualGrants = append(manualGrants, gin.H{
			"grant_id":   grant.GrantID,
			"remaining":  grant.Remaining,
			"expires_at": grant.ExpiresAtMs,
		})
	}
	c.JSON(http.StatusOK, gin.H{
		"free_quota": gin.H{
			"day":        tempmail.UTCDay(now),
			"free_used":  freeUsed,
			"free_limit": rt.reportedFreeLimit(principal),
			"reset_at":   nextUTCMidnightMs(now),
		},
		"manual_grants":  manualGrants,
		"server_time_ms": now,
	})
}

// nextUTCMidnightMs is when the daily allowance resets. It is computed in UTC because
// the quota boundary is UTC regardless of the display timezone (§0.1).
func nextUTCMidnightMs(nowMs int64) int64 {
	t := time.UnixMilli(nowMs).UTC()
	next := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Add(24 * time.Hour)
	return next.UnixMilli()
}

func (rt *Router) listDomains(c *gin.Context) {
	if rt.deps.DomainRepo == nil {
		// A 200 with an empty list would read as "this deployment accepts mail for no domain",
		// which is a different and misleading claim from "the domain store is not wired here".
		// Reporting 503 with a reason is the honest answer, and it is the same shape owner.go
		// uses for the same missing dependency.
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "the domain store is not configured")
		return
	}
	// The v2 surface advertises the domains the deployment accepts mail for. It is
	// read-only here: owner domain management is a self-hosted capability and a
	// separate route group, so a plain user cannot reach it by calling this one.
	domains, err := rt.deps.DomainRepo.ListTempDomains(c.Request.Context())
	if err != nil {
		writeServiceError(c, err)
		return
	}
	items := make([]gin.H, 0, len(domains))
	for i, d := range domains {
		items = append(items, gin.H{
			"id":          strconv.FormatInt(d.ID, 10),
			"domain":      d.Domain,
			"is_default":  i == 0,
			"accepts_new": d.Status != "disabled" && d.Status != "suspended",
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "server_time_ms": serverTimeMs()})
}

// getOperation answers what a create's idempotency key produced.
//
// §12.2 declares `GET /operations/{key}` as "本人的幂等查询；key 不可用来遍历他人任务", so the lookup
// is owner-scoped and an unknown key is the declared 404 rather than an empty success. The create
// it describes is synchronous, which is why only `completed` is ever returned: a key is recorded
// in the same transaction as its mailbox, so "pending" would be a state no request can observe,
// and reporting one would be a promise this surface does not keep. A key that resolves but whose
// mailbox the read window has since closed is still `completed` — the operation finished — and the
// resource is reported as it exists now.
func (rt *Router) getOperation(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusInternalServerError, "internal_error", "principal missing")
		return
	}
	if rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	key, err := tempmail.NormalizeIdempotencyKey(c.Param("key"))
	if err != nil || key == "" {
		// A blank key is not a key, so it can never resolve to a task. Reporting 404 rather than
		// looking it up keeps an empty query from matching whatever the store happens to hold.
		fail(c, http.StatusNotFound, "resource_not_found", "resource not found")
		return
	}
	mailbox, err := rt.deps.Tenants.LookupIdempotentMailbox(c.Request.Context(), principal.OwnerID, key)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"key":            key,
		"status":         "completed",
		"resource_id":    strconv.FormatInt(mailbox.ID, 10),
		"server_time_ms": serverTimeMs(),
	})
}

func (rt *Router) listMailboxes(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusInternalServerError, "internal_error", "principal missing")
		return
	}
	if rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	mailboxes, err := rt.deps.Tenants.ListTenantMailboxes(c.Request.Context(), principal.OwnerID)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	// A status filter is applied in memory rather than as a query parameter: the list
	// is already owner-scoped and small (a free account holds at most a couple), and a
	// filter that is not in the SQL cannot be used to change what rows are fetched.
	status := c.Query("status")
	items := make([]gin.H, 0, len(mailboxes))
	for _, m := range mailboxes {
		if status != "" && m.Status != status {
			continue
		}
		items = append(items, mailboxJSON(m))
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "server_time_ms": serverTimeMs()})
}

type createMailboxJSON struct {
	DomainID string `json:"domain_id"`
	// Address is optional. When it is empty the server generates a high-entropy local part under the
	// named domain (§9.3). A node with an owner (OwnerAdmin) accepts one verbatim, which is how a
	// self-hosted owner or an imported mailbox states it; the official deployment refuses it.
	Address           string `json:"address"`
	EntitlementSource string `json:"entitlement_source"`
}

func (rt *Router) createMailbox(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusInternalServerError, "internal_error", "principal missing")
		return
	}
	if rt.refuseWhileClosed(c, principal) {
		return
	}
	if principal.Entitlement.Unavailable {
		failEntitlementUnavailable(c)
		return
	}
	if rt.deps.Service == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway service is not configured")
		return
	}
	var req createMailboxJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	domainID, err := strconv.ParseInt(req.DomainID, 10, 64)
	if err != nil || domainID <= 0 {
		fail(c, http.StatusBadRequest, "invalid_request", "domain_id must be a positive identifier")
		return
	}
	// The address is the local part plus the receiving domain, and the domain is what the request
	// names by id. The service generates only a local part, so building the address is this
	// handler's job — and it did not do it: the bare local part was stored in
	// `gw_mailboxes.address`, while the ingress resolves a recipient by full address. Every
	// mailbox created through this endpoint was therefore unreachable, and the create still
	// answered 201 with an address that looked plausible.
	//
	// A missing domain repository is refused rather than skipped: without it the address cannot be
	// formed, and creating a mailbox under a half-formed address is the bug being fixed.
	address := strings.TrimSpace(req.Address)
	// Only a node with an owner (OwnerAdmin) lets the caller name an address: there the owner runs the domain.
	// On the official deployment the platform does, and a chosen address let any signed-in user take a
	// reserved name (postmaster, abuse) or the address another user had just given up, and so receive mail
	// meant for that user's sign-ups. Addresses there are always generated.
	if address != "" && !rt.deps.OwnerAdmin {
		fail(c, http.StatusBadRequest, "invalid_request", "addresses on this service are assigned, not chosen")
		return
	}
	if address == "" {
		if rt.deps.DomainRepo == nil {
			fail(c, http.StatusServiceUnavailable, "domain_store_unconfigured",
				"the domain store is not configured, so a mailbox address cannot be formed")
			return
		}
		record, err := rt.deps.DomainRepo.GetTempDomain(c.Request.Context(), domainID)
		if err != nil {
			writeServiceError(c, err)
			return
		}
		// The same condition the public and owner domain views report as `accepts_new`, stated once
		// here so a create cannot admit a mailbox under a domain those views call closed.
		if record.Status == "disabled" || record.Status == "suspended" {
			fail(c, http.StatusConflict, "domain_not_accepting", "the domain is not accepting new mailboxes")
			return
		}
		localPart, err := tempmail.NewOfficialAddress()
		if err != nil {
			writeServiceError(c, err)
			return
		}
		address = localPart + "@" + strings.ToLower(strings.TrimSpace(record.Domain))
	}
	// The self-test's mail is taken before any mailbox is looked up, so a mailbox of that name would get none.
	if name, _, _ := strings.Cut(address, "@"); rt.deps.ReservedLocalPart != "" && strings.EqualFold(name, rt.deps.ReservedLocalPart) {
		writeServiceError(c, ports.Conflictf("address_reserved: this address cannot be issued"))
		return
	}
	source, ok := entitlementSource(req.EntitlementSource)
	if !ok {
		fail(c, http.StatusBadRequest, "invalid_request", "unknown entitlement_source")
		return
	}
	// The capability gate is checked here as well as at the store: a free principal
	// asking for a subscription-funded mailbox would otherwise be charged nothing.
	if !tempmail.Allows(principal, tempmail.CapReceive) {
		fail(c, http.StatusForbidden, "capability_not_allowed", "this account cannot create mailboxes")
		return
	}
	if source == domain.EntitlementSubscription && !tempmail.SubscriptionGrantsAt(principal.Entitlement, principal.ServerTimeMs) {
		fail(c, http.StatusForbidden, "capability_not_allowed", "no active subscription for this account")
		return
	}

	// A subscription create needs the approved paid terms. Without them the service refuses the
	// create rather than applying the free template, which is what made the paid path look
	// unlimited before T57. The terms come from the deployment's approved constants, not from
	// the request: a client must not be able to name its own allowance.
	var paidTerms *tempmail.PaidTierTerms
	if source == domain.EntitlementSubscription {
		terms := tempmail.PaidTierV1
		paidTerms = &terms
	}

	// §13.5: a node running a superseded or unverifiable configuration refuses new allocation. This is the point
	// of allocation — the last check before a mailbox is created — so nothing that already passed it is
	// half-admitted. Reads of already-accepted mailboxes are unaffected, which is why this is here rather than in
	// middleware.
	if rt.deps.Config.Refuse(c) {
		return
	}
	result, err := rt.deps.Service.CreateOfficialMailbox(c.Request.Context(), principal, tempmail.CreateOfficialMailboxInput{
		Address:        address,
		DomainID:       domainID,
		Source:         source,
		PaidTerms:      paidTerms,
		IdempotencyKey: c.GetHeader("Idempotency-Key"),
		FreeDailyLimit: rt.freeDailyLimit(principal.OwnerID),
		ReadLeaseMs:    rt.deps.ReadLeaseMs,
		// The aggregate receiving gate (§9.1). Without it a create was admitted regardless of
		// how much content the deployment was already holding, which made the documented "50
		// receiving mailboxes / 2 GiB" ceilings unenforced in every deployment.
		Capacity: rt.capacityGate(domainID),
	})
	if err != nil {
		writeServiceError(c, err)
		return
	}
	now := serverTimeMs()
	rt.announceMailbox(principal.OwnerID, result.Mailbox.ID, "created", now)
	c.JSON(http.StatusCreated, gin.H{
		"mailbox": mailboxJSON(result.Mailbox),
		"quota": gin.H{
			"day":        tempmail.UTCDay(now),
			"free_used":  result.FreeUsed,
			"free_limit": rt.reportedFreeLimit(principal),
			"reset_at":   nextUTCMidnightMs(now),
		},
		"server_time_ms": now,
	})
}

// capacityGate builds the aggregate receiving gate for one domain, or nil when the deployment
// has configured no ceiling.
//
// The scope is per receiving domain rather than global so one domain's backlog cannot refuse
// creates on another, which matches how the reservations are scoped and keeps the bound
// meaningful when a deployment serves several domains. Returning nil for an unconfigured
// ceiling is deliberate and is the documented "unlimited" value: the composition roots supply
// the spec's launch bound, so a nil here means an operator chose it.
func (rt *Router) capacityGate(domainID int64) *domain.CapacityCheck {
	if rt.deps.CapacityMessages <= 0 && rt.deps.CapacityBytes <= 0 {
		return nil
	}
	scope := rt.deps.CapacityScope
	if scope == "" {
		scope = "domain:" + strconv.FormatInt(domainID, 10)
	}
	return &domain.CapacityCheck{
		Scope:      scope,
		CountLimit: rt.deps.CapacityMessages,
		ByteLimit:  rt.deps.CapacityBytes,
	}
}

func entitlementSource(value string) (domain.EntitlementKind, bool) {
	switch domain.EntitlementKind(value) {
	case domain.EntitlementFreeDaily, domain.EntitlementManualGrant, domain.EntitlementSubscription:
		return domain.EntitlementKind(value), true
	default:
		return "", false
	}
}

// pathID parses a string resource id. Ids are opaque, so an unparsable one is a
// not-found rather than a bad request: reporting the difference tells a caller which
// ids are well-formed.
func pathID(c *gin.Context, name string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(name), 10, 64)
	if err != nil || id <= 0 {
		fail(c, http.StatusNotFound, "resource_not_found", "resource not found")
		return 0, false
	}
	return id, true
}

func (rt *Router) getMailbox(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		return
	}
	mailbox, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, id)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	// Reading the mailbox metadata after the read window closed is a 410 rather than
	// a 200 with stale deadlines: the client must clear its cache, and a 200 would
	// read as "still valid".
	now := serverTimeMs()
	if mailbox.Status == "deleted" || now >= mailbox.ReadUntilMs {
		fail(c, http.StatusGone, "content_expired", "mailbox content has expired")
		return
	}
	// This request is the online re-verification DEC-22 asks for, so the lease it returns is renewed.
	mailbox, err = rt.renewReadLease(c, mailbox, now)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"mailbox": mailboxJSON(mailbox), "server_time_ms": now})
}

// renewReadLease extends the official offline read lease after an authenticated online request.
//
// DEC-22 caps offline reading at a short lease and requires re-verification online when it lapses
// ("授权到期必须联网续验"). Nothing renewed it: the lease written at creation was the only one a mailbox
// ever had, so sixty seconds after a create the message list refused its own owner for the rest of the
// read window. A request that reached this handler has been authenticated over the network, which is the
// re-verification; the renewed lease never shrinks and never passes the read deadline.
func (rt *Router) renewReadLease(c *gin.Context, mailbox domain.TenantMailbox, nowMs int64) (domain.TenantMailbox, error) {
	if !rt.deps.EnforceReadLease {
		return mailbox, nil
	}
	renewer, ok := rt.deps.Tenants.(ports.ReadLeaseRenewer)
	if !ok {
		return mailbox, nil
	}
	leaseUntil := tempmail.RenewedLeaseUntil(mailbox, nowMs, tempmail.OfficialReadLeaseWindow(rt.deps.ReadLeaseMs))
	if leaseUntil <= mailbox.OfflineReadLeaseUntilMs {
		return mailbox, nil
	}
	return renewer.RenewTenantReadLease(c.Request.Context(), mailbox.OwnerID, mailbox.ID, leaseUntil)
}

func (rt *Router) deleteMailbox(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		return
	}
	// Confirm ownership before deleting: a foreign id must be a not-found, and the
	// purge below would otherwise remove another owner's content.
	if _, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, id); err != nil {
		writeServiceError(c, err)
		return
	}
	if err := rt.deps.Tenants.DeleteTenantMailbox(c.Request.Context(), principal.OwnerID, id); err != nil {
		writeServiceError(c, err)
		return
	}
	if rt.deps.LiveActivities != nil {
		// Deleting is the read window's exception (§9.1): the island goes now, not at read_until.
		rt.deps.LiveActivities.End(principal.OwnerID, id)
	}
	rt.announceMailbox(principal.OwnerID, id, "deleted", serverTimeMs())
	c.Status(http.StatusNoContent)
}

// announceMailbox tells the owner's other devices that their mailbox list changed. The stream is
// not persisted, so a device that is offline reconciles over REST when it comes back.
func (rt *Router) announceMailbox(owner string, mailboxID int64, change string, nowMs int64) {
	sink := rt.deps.MailboxEvents
	if sink == nil && rt.deps.Events != nil {
		sink = rt.deps.Events
	}
	publishToOwner(sink, owner, ports.MailboxUpdatedEvent(mailboxID, change, nowMs))
}

type extendMailboxJSON struct {
	RequestedDurationMs int64 `json:"requested_duration_ms"`
}

func (rt *Router) extendMailbox(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	// The capability check comes first: a free principal must get 403 regardless of
	// whether the mailbox exists or how it is spelled, or the status becomes a probe
	// for which ids are real.
	if !tempmail.Allows(principal, tempmail.CapExtend) {
		fail(c, http.StatusForbidden, "capability_not_allowed", "this account cannot extend mailbox retention")
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		return
	}
	var req extendMailboxJSON
	if err := c.ShouldBindJSON(&req); err != nil || req.RequestedDurationMs <= 0 {
		fail(c, http.StatusBadRequest, "invalid_request", "requested_duration_ms must be positive")
		return
	}
	mailbox, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, id)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	// If-Match carries the revision the client is extending. A mismatch is a conflict
	// so a client whose view is stale cannot extend from an outdated deadline.
	if ifMatch := strings.TrimSpace(c.GetHeader("If-Match")); ifMatch != "" && ifMatch != "*" {
		revision, err := strconv.Atoi(strings.Trim(ifMatch, "\""))
		if err != nil || revision != mailbox.Revision {
			fail(c, http.StatusConflict, "revision_conflict", "the mailbox changed since it was read")
			return
		}
	}
	// Whether this mailbox may be extended is part of the promise it was created under, not
	// something to infer from its source label. The previous check refused only `free_daily`,
	// which silently granted paid mailboxes unbounded extension — a capability DEC-24 never
	// approved ("不提供更长时效"). Reading the snapshot also means a later plan change cannot
	// retroactively widen a mailbox that was told otherwise.
	if !mailbox.AllowExtension {
		fail(c, http.StatusForbidden, "capability_not_allowed", "this mailbox's retention window is fixed")
		return
	}
	extended, err := rt.deps.Tenants.ExtendTenantMailbox(c.Request.Context(), principal.OwnerID, id, req.RequestedDurationMs)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	now := serverTimeMs()
	rt.announceMailbox(principal.OwnerID, id, "extended", now)
	c.JSON(http.StatusOK, gin.H{"mailbox": mailboxJSON(extended), "server_time_ms": now})
}

func (rt *Router) listMessages(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	mailboxID, ok := pathID(c, "id")
	if !ok {
		return
	}
	mailbox, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, mailboxID)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	now := serverTimeMs()
	// A listing is an authenticated online request, so it renews the lease and is judged as online.
	// Judging it as offline (with nothing that could ever renew the lease) is what refused every list
	// sixty seconds after a create.
	if denial := rt.readDenial(c, mailbox, now, true); denial != tempmail.ReadAllowed {
		writeServiceError(c, tempmail.ValidateReadDenial(denial))
		return
	}
	if _, err := rt.renewReadLease(c, mailbox, now); err != nil {
		writeServiceError(c, err)
		return
	}
	limit := 50
	if raw := c.Query("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > 100 {
			fail(c, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 100")
			return
		}
		limit = parsed
	}
	page, err := rt.deps.Tenants.ListTenantMessages(c.Request.Context(), principal.OwnerID, mailboxID, c.Query("cursor"), limit)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	items := make([]gin.H, 0, len(page.Items))
	for _, m := range page.Items {
		items = append(items, messageSummaryJSON(m))
	}
	response := gin.H{"items": items, "server_time_ms": now}
	if page.NextCursor != "" {
		response["next_cursor"] = page.NextCursor
	}
	c.JSON(http.StatusOK, response)
}

// readDenial applies the T28 read decision to a request, passing whether this request
// re-authorised online. A listing request is always online by definition, but the
// lease still gates it: an expired lease means the content must not be served even to
// a caller who is currently connected, until it is renewed.
func (rt *Router) readDenial(c *gin.Context, mailbox domain.TenantMailbox, nowMs int64, onlineRenewed bool) tempmail.ReadDenial {
	return tempmail.EvaluateRead(tempmail.ReadContext{
		Mailbox:       mailbox,
		NowMs:         nowMs,
		OnlineRenewed: onlineRenewed,
		// A request that reached the handler has already been authenticated over the
		// network, so the server's own clock is the reference. The client-reported
		// clock never enters this path.
		ClockTrusted: true,
	}, rt.deps.EnforceReadLease)
}

func messageSummaryJSON(m domain.TenantMessage) gin.H {
	return gin.H{
		"id":              strconv.FormatInt(m.ID, 10),
		"mailbox_id":      strconv.FormatInt(m.MailboxID, 10),
		"from":            m.FromAddr,
		"subject":         m.Subject,
		"snippet":         m.Snippet,
		"received_at":     m.ReceivedAtMs,
		"has_attachments": len(decodeAttachments(m.AttachmentsJSON)) > 0,
		"is_read":         m.IsRead,
		"is_starred":      m.IsStarred,
		"otp_codes":       decodeStringArray(m.OTPCodes),
		"revision":        m.Revision,
	}
}

// attachmentJSON is the contract's attachment shape.
type attachmentJSON struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	CID         string `json:"cid"`
}

func decodeAttachments(raw string) []attachmentJSON {
	if raw == "" {
		return nil
	}
	var items []attachmentJSON
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil
	}
	return items
}

func decodeStringArray(raw string) []string {
	if raw == "" {
		return []string{}
	}
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return []string{}
	}
	if items == nil {
		return []string{}
	}
	return items
}

// messageMailbox returns the mailbox a message belongs to, so a message id alone
// cannot reach content: the caller must also be able to name the owning mailbox, and
// that lookup is owner-scoped.
func (rt *Router) messageMailbox(c *gin.Context, principal domain.GatewayPrincipal, messageID int64) (domain.TenantMailbox, domain.TenantMessage, bool) {
	message, err := rt.deps.Tenants.GetTenantMessageByID(c.Request.Context(), principal.OwnerID, messageID)
	if err != nil {
		writeServiceError(c, err)
		return domain.TenantMailbox{}, domain.TenantMessage{}, false
	}
	mailbox, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, message.MailboxID)
	if err != nil {
		writeServiceError(c, err)
		return domain.TenantMailbox{}, domain.TenantMessage{}, false
	}
	return mailbox, message, true
}

func (rt *Router) getMessage(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	messageID, ok := pathID(c, "id")
	if !ok {
		return
	}
	mailbox, message, ok := rt.messageMailbox(c, principal, messageID)
	if !ok {
		return
	}
	now := serverTimeMs()
	// Renewing online is what keeps a lease alive: this response is served from the
	// server, so the caller has just proved it can reach the authority.
	if denial := rt.readDenial(c, mailbox, now, true); denial != tempmail.ReadAllowed {
		writeServiceError(c, tempmail.ValidateReadDenial(denial))
		return
	}
	// Raw content is never cacheable by a shared cache: it is one owner's message,
	// and a CDN or proxy holding a copy would outlive the mailbox.
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, messageDetailJSON(message))
}

func messageDetailJSON(m domain.TenantMessage) gin.H {
	attachments := decodeAttachments(m.AttachmentsJSON)
	if attachments == nil {
		attachments = []attachmentJSON{}
	}
	return gin.H{
		"id":          strconv.FormatInt(m.ID, 10),
		"mailbox_id":  strconv.FormatInt(m.MailboxID, 10),
		"from":        m.FromAddr,
		"to":          m.ToAddr,
		"subject":     m.Subject,
		"received_at": m.ReceivedAtMs,
		"text_body":   m.BodyText,
		"html_body":   m.BodyHTML,
		"otp_codes":   decodeStringArray(m.OTPCodes),
		"is_read":     m.IsRead,
		"is_starred":  m.IsStarred,
		"attachments": attachments,
		"revision":    m.Revision,
	}
}

type patchMessageJSONBody struct {
	IsRead    *bool `json:"is_read"`
	IsStarred *bool `json:"is_starred"`
}

func (rt *Router) patchMessage(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	messageID, ok := pathID(c, "id")
	if !ok {
		return
	}
	var body patchMessageJSONBody
	if err := c.ShouldBindJSON(&body); err != nil {
		fail(c, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	if body.IsRead == nil && body.IsStarred == nil {
		fail(c, http.StatusBadRequest, "invalid_request", "no updatable fields supplied")
		return
	}
	mailbox, message, ok := rt.messageMailbox(c, principal, messageID)
	if !ok {
		return
	}
	now := serverTimeMs()
	if denial := rt.readDenial(c, mailbox, now, true); denial != tempmail.ReadAllowed {
		writeServiceError(c, tempmail.ValidateReadDenial(denial))
		return
	}
	revision := message.Revision
	if ifMatch := strings.TrimSpace(c.GetHeader("If-Match")); ifMatch != "" && ifMatch != "*" {
		parsed, err := strconv.Atoi(strings.Trim(ifMatch, "\""))
		if err != nil {
			fail(c, http.StatusBadRequest, "invalid_request", "If-Match must be a revision number")
			return
		}
		revision = parsed
	}
	updated, err := rt.deps.Tenants.SetTenantMessageFlags(
		c.Request.Context(), principal.OwnerID, mailbox.ID, messageID, revision,
		ports.MessageFlagsPatch{IsRead: body.IsRead, IsStarred: body.IsStarred},
	)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, messageSummaryJSON(updated))
}

func (rt *Router) deleteMessage(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	messageID, ok := pathID(c, "id")
	if !ok {
		return
	}
	mailbox, _, ok := rt.messageMailbox(c, principal, messageID)
	if !ok {
		return
	}
	if err := rt.deps.Tenants.DeleteTenantMessage(c.Request.Context(), principal.OwnerID, mailbox.ID, messageID); err != nil {
		writeServiceError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (rt *Router) getRawMessage(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	if !tempmail.Allows(principal, tempmail.CapRawExport) {
		fail(c, http.StatusForbidden, "capability_not_allowed", "this account cannot export raw messages")
		return
	}
	messageID, ok := pathID(c, "id")
	if !ok {
		return
	}
	mailbox, message, ok := rt.messageMailbox(c, principal, messageID)
	if !ok {
		return
	}
	now := serverTimeMs()
	if denial := rt.readDenial(c, mailbox, now, true); denial != tempmail.ReadAllowed {
		writeServiceError(c, tempmail.ValidateReadDenial(denial))
		return
	}
	// Retrieving raw content must not extend the mailbox's life (§12.2: 不延长服务端寿命).
	// The response reads what is stored; nothing here touches a deadline.
	if rt.deps.Blobs == nil {
		// No blob store is a deployment fault, not a missing message: reporting 404 would tell
		// the client the message has no raw bytes, which is a different and untrue claim.
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "the blob store is not configured")
		return
	}
	if message.RawBlobID == 0 {
		fail(c, http.StatusNotFound, "resource_not_found", "raw message is not available")
		return
	}
	reader, err := rt.deps.Blobs.Open(c.Request.Context(), domain.BlobObject{ID: message.RawBlobID})
	if err != nil {
		fail(c, http.StatusNotFound, "resource_not_found", "raw message is not available")
		return
	}
	defer func() { _ = reader.Close() }()

	c.Header("Content-Type", "message/rfc822")
	c.Header("Cache-Control", "private, no-store")
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, reader); err != nil {
		// The status line is already sent; the connection is the only way left to
		// signal the truncation, and a partial body with a 200 would read as a
		// complete message.
		_ = c.Error(err)
	}
}
