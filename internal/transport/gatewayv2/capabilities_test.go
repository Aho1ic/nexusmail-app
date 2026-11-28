package gatewayv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
)

// TestCapabilitiesReportsTheConfiguredPurchaseSwitch pins the end of the chain that used to be a
// constant.
//
// `/capabilities` reported `purchase_enabled: false` as a literal, so the field could not
// distinguish "sales are off because the deployment is not ready" from "sales are on" — the
// client hid the store entry point for a reason the server never actually stated. The value now
// comes from the deployment's configuration, which is itself refused at load time while the paid
// chain is incomplete, so this asserts the report matches what the deployment decided.
func TestCapabilitiesReportsTheConfiguredPurchaseSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, enabled := range []bool{false, true} {
		router := gin.New()
		group := router.Group("")
		deps := RouterDeps{
			Tenants:         stubTenants{mailbox: domain.TenantMailbox{ID: 1, OwnerID: "owner-1"}},
			Principal:       stubPrincipal{principal: officialTestPrincipal()},
			PurchaseEnabled: enabled,
		}
		group.Use(requirePrincipal(deps.Principal))
		rt := &Router{router: group, deps: deps}
		group.GET("/api/gateway/v2/capabilities", rt.getCapabilities)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/gateway/v2/capabilities", nil)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("capabilities status = %d", rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode capabilities: %v", err)
		}
		got, ok := body["purchase_enabled"].(bool)
		if !ok {
			t.Fatalf("purchase_enabled is %T, want a boolean", body["purchase_enabled"])
		}
		if got != enabled {
			t.Errorf("purchase_enabled = %v, want %v: the response does not reflect the deployment's configuration", got, enabled)
		}
	}
}

// officialTestPrincipal is a valid official principal: it must carry a quota day, or
// ValidatePrincipal refuses it and the request fails before reaching the handler.
func officialTestPrincipal() domain.GatewayPrincipal {
	return domain.GatewayPrincipal{
		OwnerID:       "owner-1",
		Deployment:    domain.DeploymentOfficial,
		PolicyVersion: "free_daily_v1",
		ServerTimeMs:  1,
		Capabilities:  domain.GatewayCapabilities{Receive: true},
		Entitlement:   domain.EntitlementSnapshot{Day: "2026-10-12", FreeLimit: 1},
	}
}
