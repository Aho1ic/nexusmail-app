package gatewayv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/repository/sqlite"
)

// operationTenants resolves one idempotency key, so the /operations/{key} handler can be
// exercised without a database.
type operationTenants struct {
	ports.GatewayTenantStore
	mailbox domain.TenantMailbox
	// seenKey records what the handler asked the store for, so a test can tell "refused" from
	// "looked up and found nothing".
	seenKey *string
}

func (s operationTenants) LookupIdempotentMailbox(_ context.Context, ownerID, key string) (domain.TenantMailbox, error) {
	if s.seenKey != nil {
		*s.seenKey = key
	}
	if ownerID != s.mailbox.OwnerID || key != "create-1" {
		return domain.TenantMailbox{}, ports.NotFoundf("idempotency_key_unknown")
	}
	return s.mailbox, nil
}

func operationRouter(t *testing.T, tenants operationTenants, owner string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("")
	deps := RouterDeps{
		Tenants:   tenants,
		Principal: stubPrincipal{principal: officialTestPrincipalWithOwner(owner)},
	}
	group.Use(requirePrincipal(deps.Principal))
	rt := &Router{router: group, deps: deps}
	group.GET("/api/gateway/v2/operations/:key", rt.getOperation)
	return router
}

func officialTestPrincipalWithOwner(owner string) domain.GatewayPrincipal {
	p := officialTestPrincipal()
	p.OwnerID = owner
	return p
}

// TestOperationReportsTheCreateItsKeyProduced proves the declared /operations/{key} surface
// answers from the real idempotency record rather than a placeholder: a client that lost the
// response to a create can learn which mailbox its key produced.
func TestOperationReportsTheCreateItsKeyProduced(t *testing.T) {
	mailbox := domain.TenantMailbox{ID: 77, OwnerID: "owner-1", Address: "abc@temp.example"}
	router := operationRouter(t, operationTenants{mailbox: mailbox}, "owner-1")

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/operations/create-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "completed" {
		t.Errorf("status = %v, want completed: a recorded key is a finished create", body["status"])
	}
	if body["resource_id"] != strconv.FormatInt(mailbox.ID, 10) {
		t.Errorf("resource_id = %v, want %d", body["resource_id"], mailbox.ID)
	}
	if body["key"] != "create-1" {
		t.Errorf("key = %v, want create-1", body["key"])
	}
	if _, ok := body["server_time_ms"]; !ok {
		t.Error("the response carries no server_time_ms, which the contract requires")
	}
}

// TestOperationIsOwnerScopedAndUnknownKeysAre404 pins the two boundaries the contract states:
// "key 不可用来遍历他人任务" and the declared 404. A foreign key must not resolve, and an empty
// key must not be handed to the store at all.
func TestOperationIsOwnerScopedAndUnknownKeysAre404(t *testing.T) {
	mailbox := domain.TenantMailbox{ID: 77, OwnerID: "owner-1"}

	// A different owner asking for the same key gets not-found: the key is per-owner, so it
	// cannot be used to enumerate another account's creates.
	foreign := operationRouter(t, operationTenants{mailbox: mailbox}, "owner-2")
	rec := httptest.NewRecorder()
	foreign.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/operations/create-1", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("a foreign owner's lookup = %d, want 404", rec.Code)
	}

	// An unknown key is the declared 404, not an empty 200.
	router := operationRouter(t, operationTenants{mailbox: mailbox}, "owner-1")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/operations/never-issued", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("an unknown key = %d, want 404", rec.Code)
	}

	// A blank key never reaches the store: there is no such record, and asking would be a
	// query for "whatever the store holds with an empty key".
	var seen string
	blankRouter := operationRouter(t, operationTenants{mailbox: mailbox, seenKey: &seen}, "owner-1")
	rec = httptest.NewRecorder()
	blankRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/operations/%20", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("a blank key = %d, want 404", rec.Code)
	}
	if seen != "" {
		t.Errorf("a blank key was passed to the store as %q", seen)
	}
}

// TestOperationWithoutAStoreIsReported proves the handler cannot answer from a nil store: a
// deployment missing its tenant store must say so rather than panic or return an empty task.
func TestOperationWithoutAStoreIsReported(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("")
	deps := RouterDeps{Principal: stubPrincipal{principal: officialTestPrincipal()}}
	group.Use(requirePrincipal(deps.Principal))
	rt := &Router{router: group, deps: deps}
	group.GET("/api/gateway/v2/operations/:key", rt.getOperation)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gateway/v2/operations/create-1", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when the store is unconfigured", rec.Code)
	}
}

// TestMountAndMountOwnerAdminDoNotBothRegisterTheOwnerRoute is the startup panic's regression.
//
// `RouterDeps.OwnerAdmin` makes `mount` register `/owner/domains`, and `MountOwnerAdmin` registered
// the same path a second time. gin panics on a duplicate route, so calling both — which is exactly
// what the gateway's composition root did, guarded by the same flag that had already mounted it —
// meant the binary could not start in self-hosted mode at all. The flag is a deployment property,
// so the two functions must agree on who owns the route; this pins it by building the pair of
// routers a composition root builds and requiring no panic.
func TestMountAndMountOwnerAdminDoNotBothRegisterTheOwnerRoute(t *testing.T) {
	store := mountTestStore(t)
	deps := RouterDeps{
		Tenants:    store,
		Principal:  stubPrincipal{principal: officialTestPrincipalWithOwner("owner-a")},
		Events:     NewOwnedHub(),
		DomainRepo: store,
		OwnerAdmin: true,
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("mounting the owner surface twice panicked: %v", recovered)
		}
	}()

	router := gin.New()
	Mount(router.Group(""), deps)
	// The composition root's second call. It must be a no-op for a route `Mount` already owns.
	MountOwnerAdmin(router, deps)

	var ownerRoutes int
	for _, route := range router.Routes() {
		if route.Path == "/api/gateway/v2/owner/domains" {
			ownerRoutes++
		}
	}
	if ownerRoutes != 1 {
		t.Errorf("the owner route is registered %d times, want exactly 1", ownerRoutes)
	}
}

// TestMountOwnerAdminAloneMountsTheOwnerRoute covers the other deployment shape: a caller that
// wants only the owner surface.
func TestMountOwnerAdminAloneMountsTheOwnerRoute(t *testing.T) {
	store := mountTestStore(t)
	router := gin.New()
	MountOwnerAdmin(router, RouterDeps{
		Tenants: store, Principal: stubPrincipal{principal: officialTestPrincipalWithOwner("owner-a")},
		DomainRepo: store,
	})
	found := false
	for _, route := range router.Routes() {
		if route.Path == "/api/gateway/v2/owner/domains" {
			found = true
		}
	}
	if !found {
		t.Fatal("MountOwnerAdmin did not register the owner route")
	}
}

// mountTestStore opens a migrated gateway store so a mount test inspects the router a deployment
// would actually build.
func mountTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mount.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
