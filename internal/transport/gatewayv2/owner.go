package gatewayv2

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/service/tempmail"
)

// listOwnerDomains serves the self-hosted owner's receiving domains.
//
// The capability check is the authorization, and it runs before anything is read: a
// plain user on the official deployment holds neither owner-domain capability and gets
// 403 regardless of what exists. Hiding the control in a UI while leaving the endpoint
// callable is not access control, which is why the check is here rather than there.
func (rt *Router) listOwnerDomains(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	if !tempmail.Allows(principal, tempmail.CapOwnerDomainAdmin) {
		fail(c, http.StatusForbidden, "capability_not_allowed", "owner domain management is not available for this account")
		return
	}
	if rt.deps.DomainRepo == nil {
		// The route is mounted but has no source of truth for domains. Reporting 503 with
		// a reason is honest: a 200 with an empty list would read as "this node has no
		// domains", which is a different and misleading claim.
		fail(c, http.StatusServiceUnavailable, "domain_store_unconfigured",
			"the domain store is not configured on this deployment")
		return
	}
	domains, err := rt.deps.DomainRepo.ListTempDomains(c.Request.Context())
	if err != nil {
		writeServiceError(c, err)
		return
	}
	items := make([]gin.H, 0, len(domains))
	for i, d := range domains {
		// The owner view exposes the operational fields a node operator needs, which is
		// a superset of the public DomainSummary. It is gated by the capability above,
		// so the extra fields are only ever reached by the node's own owner.
		item := gin.H{
			"id":          strconv.FormatInt(d.ID, 10),
			"domain":      d.Domain,
			"is_default":  i == 0,
			"accepts_new": d.Status != "disabled" && d.Status != "suspended",
			"status":      d.Status,
			"kind":        d.Kind,
			"ingress":     d.Ingress,
			"catch_all":   d.CatchAll,
		}
		if d.LastError != nil {
			// A domain's last error is operator-facing diagnosis, and it is only
			// surfaced here (not on the public /domains route) because a plain user has
			// no business seeing why the node's DNS check failed.
			item["last_error"] = *d.LastError
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "server_time_ms": serverTimeMs()})
}
