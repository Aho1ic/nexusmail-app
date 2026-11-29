package gatewayv2

import (
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

// serveEvents upgrades the connection and streams only this owner's events.
func (rt *Router) serveEvents(hub *OwnedHub) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalOf(c)
		if !ok {
			fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
			return
		}
		if hub == nil {
			fail(c, http.StatusServiceUnavailable, "events_unavailable", "the event stream is not available")
			return
		}
		conn, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{
			// The origin check is the CSRF defence for a cookie-authenticated upgrade.
			// A native client sends no Origin and is unaffected; a browser page on
			// another origin is refused.
			InsecureSkipVerify: false,
		})
		if err != nil {
			return
		}
		// The owner is passed explicitly and comes from the authenticated principal,
		// never from a query parameter: a socket that could name its own owner would
		// be able to subscribe to anyone's mailbox.
		// The session and the credential's expiry bound the socket: it closes when the token expires or when
		// Control ends the session, and the client reconnects with a fresh token.
		var expires time.Time
		if principal.CredentialExpiresAtMs > 0 {
			expires = time.UnixMilli(principal.CredentialExpiresAtMs)
		}
		hub.ServeOwnedSession(c.Request.Context(), conn, principal.OwnerID, principal.SessionID, expires)
	}
}
