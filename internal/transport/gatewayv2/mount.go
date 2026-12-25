package gatewayv2

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// Mount registers the v2 surface on an already-authenticated router group.
//
// The legacy v1 surface is deliberately NOT re-registered here. The existing
// /api/v1/gateway handlers already are that surface, and they keep its promise
// precisely because this task does not touch them: re-implementing them against the
// tenant store would register the same paths a second time (a startup panic) and,
// worse, would change the behaviour existing clients depend on while claiming to
// preserve it. Compatibility here means leaving a working surface alone, not
// interposing a new one that happens to return similar JSON.
//
// The ingress route is not mounted here either: it authenticates with a signature
// rather than a principal and belongs to its own concern (T27).
func Mount(authenticated *gin.RouterGroup, deps RouterDeps) *Router {
	if deps.Tenants == nil {
		return nil
	}
	return Register(authenticated.Group(apiPrefix), deps)
}

// Ready reports whether the dependencies a mount needs are present. The caller uses it
// to decide between a real mount and a logged skip, rather than mounting a surface
// whose handlers would answer every request with 503.
func (d RouterDeps) Ready() bool {
	return d.Tenants != nil && d.Principal != nil
}

// MountOwnerAdmin registers only the owner-management surface on an already-authenticated
// group.
//
// It is separate from Mount because the two have different audiences: Mount serves every
// authenticated user, this serves the node's owner. Keeping them apart is what lets a
// deployment mount one without the other, which is exactly the official/self-hosted
// distinction. The route is not registered at all when this function is not called, so a
// deployment that never calls it has no reachable owner surface regardless of what
// capability a caller claims.
//
// It must not register the same route twice, and the two ways to mount the surface are both
// legitimate, so this function registers the route only when the router does not already have it.
//
// `mount` registers `/owner/domains` when RouterDeps.OwnerAdmin is set, and this function is how a
// caller mounts the owner surface on its own — with the flag set, a caller that also calls this
// used to hit gin's duplicate-route panic. That is not hypothetical: the gateway's composition root
// called both, so the binary could not start in self-hosted mode at all. A composition mistake
// should not take the process down, and a standalone call must still mount the route, so the
// decision is made by looking at what the router already serves.
//
// The engine is a parameter rather than derived from a group because gin does not expose a group's
// engine, and the route table is the only exact record of what has been mounted: a copy of the
// RouterDeps flag cannot see that a mount already happened.
func MountOwnerAdmin(engine *gin.Engine, deps RouterDeps) *Router {
	if deps.Tenants == nil || engine == nil {
		return nil
	}
	if routeRegistered(engine, http.MethodGet, apiPrefix+ownerDomainsPath) {
		// Already mounted by Mount on this deps; re-registering the path would panic.
		return &Router{router: engine.Group(apiPrefix), deps: deps}
	}
	rt := &Router{router: engine.Group(""), deps: deps}
	rt.router.Use(requirePrincipal(deps.Principal))
	rt.router.GET(apiPrefix+ownerDomainsPath, rt.listOwnerDomains)
	return rt
}

// apiPrefix is the mount point of the whole v2 surface, so the paths `mount` and
// `MountOwnerAdmin` register cannot drift apart.
const apiPrefix = "/api/gateway/v2"

// PingPath is the probe's full route, for the call log to skip. pingPath is it relative to apiPrefix.
const (
	PingPath = apiPrefix + pingPath
	pingPath = "/ping"
)

// ownerDomainsPath is the owner-management route relative to apiPrefix.
const ownerDomainsPath = "/owner/domains"

// routeRegistered reports whether the engine already serves method+path.
func routeRegistered(engine *gin.Engine, method, path string) bool {
	for _, route := range engine.Routes() {
		if route.Method == method && route.Path == path {
			return true
		}
	}
	return false
}
