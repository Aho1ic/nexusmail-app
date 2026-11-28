package gatewayv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
)

// TestAnEntitlementOutageRefusesOnlyWhatConsumes: with the control plane unreachable the account
// is still signed in; a create and a quota read answer 503 entitlement_unavailable (not 401, which
// the app reads as signed out), and the principal middleware lets every other request through.
func TestAnEntitlementOutageRefusesOnlyWhatConsumes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("")
	deps := RouterDeps{Principal: stubPrincipal{principal: domain.GatewayPrincipal{
		OwnerID: "user-1", Deployment: domain.DeploymentOfficial, PolicyVersion: "free_daily_v1", ServerTimeMs: 1,
		Capabilities: officialCapabilities(),
		Entitlement:  domain.EntitlementSnapshot{Day: "2026-11-27", Unavailable: true},
	}}}
	group.Use(requirePrincipal(deps.Principal))
	rt := &Router{router: group, deps: deps}
	group.POST("/mailboxes", rt.createMailbox)
	group.GET("/entitlements", rt.getEntitlements)
	reached := false
	group.GET("/read", func(c *gin.Context) { reached = true; c.Status(http.StatusOK) })

	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/mailboxes", strings.NewReader(`{"domain_id":"1","entitlement_source":"free_daily"}`)),
		httptest.NewRequest(http.MethodGet, "/entitlements", nil),
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, request)
		var body struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusServiceUnavailable || body.Error.Code != "entitlement_unavailable" || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s = %d %q", request.Method, request.URL.Path, rec.Code, body.Error.Code)
		}
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/read", nil))
	if rec.Code != http.StatusOK || !reached {
		t.Errorf("a read during the outage = %d", rec.Code)
	}
}
