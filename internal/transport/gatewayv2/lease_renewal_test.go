package gatewayv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
)

// TestAnOnlineListRenewsTheOfficialReadLease is DEC-22's "授权到期必须联网续验" as a request: an authenticated,
// online request is the re-verification. Before, the lease written at create time was the only one a mailbox
// ever had, so sixty seconds after a create every list answered 409 read_lease_expired to its own owner.
func TestAnOnlineListRenewsTheOfficialReadLease(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := mountTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	if err := store.EnsureTenant(ctx, "owner-a", "official", now); err != nil {
		t.Fatal(err)
	}
	mailbox, err := store.CreateTenantMailbox(ctx, domain.TenantMailbox{
		OwnerID: "owner-a", DomainID: 1, Address: "lease@example.test", Status: "receiving",
		MaxMessages: 3, CreatedAtMs: now - 120_000, AcceptUntilMs: now + 28*60_000,
		ReadUntilMs:             now + 38*60_000,
		OfflineReadLeaseUntilMs: now - 60_000, // the create-time lease lapsed a minute ago
		PolicyVersion:           "free_daily_v1", EntitlementSource: "free_daily", Revision: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	Mount(router.Group(""), RouterDeps{
		Tenants:          store,
		Principal:        stubPrincipal{principal: officialTestPrincipalWithOwner("owner-a")},
		EnforceReadLease: true,
		Events:           NewOwnedHub(),
	})

	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/mailboxes/"+strconv.FormatInt(mailbox.ID, 10)+"/messages", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list after the lease lapsed = %d %s, want 200", list.Code, list.Body.String())
	}
	renewed, err := store.GetTenantMailbox(ctx, "owner-a", mailbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.OfflineReadLeaseUntilMs <= now {
		t.Fatalf("lease = %d, want it renewed past now (%d)", renewed.OfflineReadLeaseUntilMs, now)
	}
	if renewed.OfflineReadLeaseUntilMs > now+61_000 {
		t.Errorf("lease = %d, want at most the 60-second DEC-22 window", renewed.OfflineReadLeaseUntilMs)
	}

	get := httptest.NewRecorder()
	router.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/mailboxes/"+strconv.FormatInt(mailbox.ID, 10), nil))
	var body struct {
		Mailbox struct {
			Lease int64 `json:"offline_read_lease_until"`
		} `json:"mailbox"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &body); err != nil || get.Code != http.StatusOK {
		t.Fatalf("get mailbox = %d %s", get.Code, get.Body.String())
	}
	if body.Mailbox.Lease < renewed.OfflineReadLeaseUntilMs {
		t.Errorf("the mailbox returned lease %d, older than the renewed %d", body.Mailbox.Lease, renewed.OfflineReadLeaseUntilMs)
	}
}

// TestCapabilitiesMatchTheContract: the response is api/gateway-v2.openapi.yaml's GatewayCapabilities. It used
// to be flat, without instance_id, api_version, auth_methods or the nested capabilities object, so every client
// that decoded the contract treated the gateway as incompatible.
func TestCapabilitiesMatchTheContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	Mount(router.Group(""), RouterDeps{
		Tenants:    mountTestStore(t),
		Principal:  stubPrincipal{principal: officialTestPrincipalWithOwner("owner-a")},
		InstanceID: "node-1",
	})
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/capabilities", nil))
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, recorder.Body.String())
	}
	for _, field := range []string{"instance_id", "api_version", "deployment", "auth_methods", "capabilities", "limits_version", "server_time_ms", "purchase_enabled"} {
		if _, ok := body[field]; !ok {
			t.Errorf("the response has no %q", field)
		}
	}
	if body["instance_id"] != "node-1" || body["api_version"] != APIVersion || body["deployment"] != "official" {
		t.Errorf("identity fields = %v %v %v", body["instance_id"], body["api_version"], body["deployment"])
	}
	capabilities, ok := body["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities is not an object: %v", body["capabilities"])
	}
	for _, field := range []string{"receive", "send", "extend", "raw_export", "shares"} {
		if _, ok := capabilities[field].(bool); !ok {
			t.Errorf("capabilities.%s is missing or not a boolean", field)
		}
	}
	if _, flat := body["receive"]; flat {
		t.Error("a capability is still reported at the top level")
	}
}
