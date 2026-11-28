package http

import (
	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	"nexusmail/internal/service/tempmail"
)

// embeddedPrincipalSource is the gateway v2 principal source for the embedded
// single-user deployment.
//
// It is intentionally minimal: the instance has exactly one owner, and every
// authenticated request (session cookie or API key) belongs to it. The point of the
// type is that the v2 surface still goes through a principal resolution step rather
// than being handed an owner implicitly — the hosted composition root supplies a
// different implementation of the same interface, and a route can never act
// ownerless because the middleware refuses an empty owner.
type embeddedPrincipalSource struct {
	service *tempmail.Service
}

// OwnerForRequest returns the local owner. The request must already have passed the
// authenticate() middleware; reaching here without one is a routing mistake, so an
// unauthenticated call is refused instead of being silently treated as the local
// owner.
func (s embeddedPrincipalSource) PrincipalForRequest(c *gin.Context) (string, error) {
	if _, ok := c.Get("auth_method"); !ok {
		return "", errNoAuthenticatedRequest
	}
	return tempmail.LocalOwnerID, nil
}

// ResolvePrincipal builds the local owner's policy snapshot at the current time. The
// embedded instance has no official quota, so its free limit is zero and the snapshot
// is unmetered by design (LocalOwnerPrincipal documents this).
func (s embeddedPrincipalSource) ResolvePrincipal(_ *gin.Context, ownerID string) (domain.GatewayPrincipal, error) {
	return tempmail.LocalOwnerPrincipal(nowUnixMilli()), nil
}

// NewEmbeddedPrincipalSource builds the source for the embedded server. Exported so
// the composition root can wire it without this package having to know which
// deployment it is.
func NewEmbeddedPrincipalSource(service *tempmail.Service) embeddedPrincipalSource {
	return embeddedPrincipalSource{service: service}
}
