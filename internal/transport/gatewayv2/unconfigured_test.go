package gatewayv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// unconfiguredRouter mounts one route on a router whose RouterDeps carry exactly the
// dependencies the test names. It exists so each case below can assert what a deployment
// missing that one dependency answers, without a database.
func unconfiguredRouter(t *testing.T, deps RouterDeps, method, path string, register func(*Router, *gin.RouterGroup)) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("")
	if deps.Principal == nil {
		deps.Principal = stubPrincipal{principal: officialTestPrincipal()}
	}
	group.Use(requirePrincipal(deps.Principal))
	rt := &Router{router: group, deps: deps}
	register(rt, group)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// errorCode reads the uniform error envelope's code, so a test asserts the *class* the
// deployment reported rather than a message that may be reworded.
func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error envelope from %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

// TestListDomainsWithoutARepoIsReported pins the first silent no-op.
//
// With no domain repository the handler used to answer `200 {"items":[]}`, which a client reads
// as "this deployment accepts mail for no domain" — a different and untrue claim from "the domain
// store is not wired". The assertion is the reported class, not just the status, so a 503 from a
// panic could not satisfy it.
func TestListDomainsWithoutARepoIsReported(t *testing.T) {
	rec := unconfiguredRouter(t, RouterDeps{}, http.MethodGet, "/api/gateway/v2/domains",
		func(rt *Router, g *gin.RouterGroup) { g.GET("/api/gateway/v2/domains", rt.listDomains) })

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (was a 200 with an empty list)", rec.Code)
	}
	if code := errorCode(t, rec); code != "gateway_not_configured" {
		t.Errorf("error code = %q, want gateway_not_configured", code)
	}
}

// TestGetEntitlementsWithoutAServiceIsReported pins the second silent no-op.
//
// The handler used to fall back to the principal's snapshot when the service was absent, so an
// account whose ledger could not be read saw `free_used: 0` — "nothing used" instead of "nothing
// asked". §12.2 makes the gateway's ledger the authority, so the answer must be a report.
func TestGetEntitlementsWithoutAServiceIsReported(t *testing.T) {
	rec := unconfiguredRouter(t, RouterDeps{}, http.MethodGet, "/api/gateway/v2/me/entitlements",
		func(rt *Router, g *gin.RouterGroup) { g.GET("/api/gateway/v2/me/entitlements", rt.getEntitlements) })

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (was a 200 answered from the principal snapshot)", rec.Code)
	}
	if code := errorCode(t, rec); code != "gateway_not_configured" {
		t.Errorf("error code = %q, want gateway_not_configured", code)
	}
}

// TestRawAndAttachmentWithoutBlobsAreReported proves neither content route dereferences a nil
// blob store. The attachment route used to call Open on the nil interface (a panic recovered into
// a 500); the raw route used to fold the missing store into a 404, which reads as "this message
// has no raw bytes".
func TestRawAndAttachmentWithoutBlobsAreReported(t *testing.T) {
	mailbox := domain.TenantMailbox{
		ID: 5, OwnerID: "owner-1", Status: "receiving",
		AcceptUntilMs: 1 << 62, ReadUntilMs: 1 << 62, OfflineReadLeaseUntilMs: 1 << 62,
	}
	message := domain.TenantMessage{ID: 9, OwnerID: "owner-1", MailboxID: 5, RawBlobID: 3, AttachmentsJSON: "[]"}
	tenants := rawAttachmentTenants{mailbox: mailbox, message: message}

	principal := officialTestPrincipal()
	principal.Capabilities = officialCapabilities()

	for _, tc := range []struct {
		name   string
		path   string
		handle func(*Router, *gin.RouterGroup)
	}{
		{"raw", "/api/gateway/v2/messages/9/raw", func(rt *Router, g *gin.RouterGroup) { g.GET("/api/gateway/v2/messages/:id/raw", rt.getRawMessage) }},
		{"attachment", "/api/gateway/v2/messages/9/attachments/0", func(rt *Router, g *gin.RouterGroup) {
			g.GET("/api/gateway/v2/messages/:id/attachments/:attachment_id", rt.getAttachment)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := unconfiguredRouter(t, RouterDeps{Tenants: tenants, Principal: stubPrincipal{principal: principal}},
				http.MethodGet, tc.path, tc.handle)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503 when the blob store is unconfigured", rec.Code)
			}
			if code := errorCode(t, rec); code != "gateway_not_configured" {
				t.Errorf("error code = %q, want gateway_not_configured", code)
			}
		})
	}
}

// rawAttachmentTenants serves the two owner-scoped lookups the raw and attachment routes make.
type rawAttachmentTenants struct {
	ports.GatewayTenantStore
	mailbox domain.TenantMailbox
	message domain.TenantMessage
}

func (s rawAttachmentTenants) GetTenantMessageByID(_ context.Context, ownerID string, messageID int64) (domain.TenantMessage, error) {
	if ownerID != s.message.OwnerID || messageID != s.message.ID {
		return domain.TenantMessage{}, ports.NotFoundf("message not found")
	}
	return s.message, nil
}

func (s rawAttachmentTenants) GetTenantMailbox(_ context.Context, ownerID string, id int64) (domain.TenantMailbox, error) {
	if ownerID != s.mailbox.OwnerID || id != s.mailbox.ID {
		return domain.TenantMailbox{}, ports.NotFoundf("mailbox not found")
	}
	return s.mailbox, nil
}
