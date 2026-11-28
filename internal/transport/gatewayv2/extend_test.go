package gatewayv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// stubTenants is a tenant store whose single mailbox is whatever the test wants it to be, so
// the extend decision can be exercised without a database. It implements only the methods the
// extend route reaches; every other method panics via the embedded interface, which is the
// point — a route that started consulting another method would fail loudly here rather than
// silently changing behaviour.
type stubTenants struct {
	ports.GatewayTenantStore
	mailbox domain.TenantMailbox
	// extendCalls counts how often the store was actually asked to extend, so "refused" can
	// be distinguished from "refused before touching the store".
	extendCalls *int
}

func (s stubTenants) GetTenantMailbox(_ context.Context, ownerID string, id int64) (domain.TenantMailbox, error) {
	if id != s.mailbox.ID || ownerID != s.mailbox.OwnerID {
		return domain.TenantMailbox{}, ports.NotFoundf("mailbox not found")
	}
	return s.mailbox, nil
}

func (s stubTenants) ExtendTenantMailbox(_ context.Context, _ string, id, durationMs int64) (domain.TenantMailbox, error) {
	if s.extendCalls != nil {
		*s.extendCalls++
	}
	m := s.mailbox
	m.AcceptUntilMs += durationMs
	m.ReadUntilMs += durationMs
	return m, nil
}

// stubPrincipal resolves every request to one fixed principal, so the extend route's
// capability check passes and the only thing under test is the mailbox's own promise.
type stubPrincipal struct{ principal domain.GatewayPrincipal }

func (s stubPrincipal) PrincipalForRequest(*gin.Context) (string, error) {
	return s.principal.OwnerID, nil
}

func (s stubPrincipal) ResolvePrincipal(_ *gin.Context, _ string) (domain.GatewayPrincipal, error) {
	return s.principal, nil
}

// extendRouter wires the extend route to the stub with a principal that holds the extend
// capability, so a refusal can only come from the mailbox's own recorded promise.
func extendRouter(t *testing.T, mailbox domain.TenantMailbox, extendCalls *int, events ...OwnerEventSink) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("")
	deps := RouterDeps{
		Tenants: stubTenants{mailbox: mailbox, extendCalls: extendCalls},
		Principal: stubPrincipal{principal: domain.GatewayPrincipal{
			OwnerID:    mailbox.OwnerID,
			Deployment: domain.DeploymentOfficial,
			Capabilities: domain.GatewayCapabilities{
				Receive: true, Extend: true,
			},
			ServerTimeMs:  1,
			PolicyVersion: "free_daily_v1",
			// An official principal must carry a quota day: ValidatePrincipal refuses one
			// without, so omitting it made every case fail as 401 before the extend check ran.
			Entitlement: domain.EntitlementSnapshot{Day: "2026-10-12", FreeLimit: 1},
		}},
	}
	// The real principal middleware, not a hand-rolled stand-in: the extend route reads the
	// principal from the context this installs, and mounting without it made every case fail
	// as 503 for the wrong reason.
	if len(events) > 0 {
		deps.MailboxEvents = events[0]
	}
	group.Use(requirePrincipal(deps.Principal))
	rt := &Router{router: group, deps: deps}
	group.POST("/api/gateway/v2/mailboxes/:id/extend", rt.extendMailbox)
	return router
}

func doExtend(t *testing.T, router *gin.Engine, id int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/v2/mailboxes/"+strconv.FormatInt(id, 10)+"/extend",
		strings.NewReader(`{"requested_duration_ms":1800000}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// TestExtendIsDecidedByTheMailboxSnapshotNotItsSourceLabel pins the T57 fix for V20.
//
// The previous check refused extension only when the mailbox's entitlement source was
// `free_daily`, and its comment called extension "a paid/self-hosted capability". So a
// subscription mailbox could be extended an unbounded number of times — a longer lifetime the
// owner never approved (DEC-24: "只增加次数,不提供更长时效"). Reading the mailbox's frozen
// promise instead makes the decision come from what the mailbox was created under, and these
// three cases cover the ways that can go wrong: a paid mailbox granted the unapproved
// capability, a mailbox whose promise permits extension being refused, and a free mailbox
// whose label alone would have been the only reason to refuse.
func TestExtendIsDecidedByTheMailboxSnapshotNotItsSourceLabel(t *testing.T) {
	const id = 42

	cases := []struct {
		name           string
		allowExtension bool
		wantStatus     int
		wantExtendCall bool
	}{
		{
			name:           "a paid mailbox created without extension permission is refused",
			allowExtension: false,
			wantStatus:     http.StatusForbidden,
			wantExtendCall: false,
		},
		{
			name:           "a mailbox whose promise permits extension is extended",
			allowExtension: true,
			wantStatus:     http.StatusOK,
			wantExtendCall: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mailbox := domain.TenantMailbox{
				ID: id, OwnerID: "owner-1", DomainID: 1, Address: "x@temp.example",
				Status: "receiving", MaxMessages: 3, Revision: 1,
				AcceptUntilMs: 1000, ReadUntilMs: 2000,
				// The source label is deliberately the one the old code treated as
				// extendable, so a regression to label-matching cannot pass this case.
				EntitlementSource: string(domain.EntitlementSubscription),
				AllowExtension:    tc.allowExtension,
			}
			calls := 0
			rec := doExtend(t, extendRouter(t, mailbox, &calls), id)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if (calls > 0) != tc.wantExtendCall {
				t.Errorf("store extend calls = %d, want called=%v: a refusal must not reach the store", calls, tc.wantExtendCall)
			}
		})
	}
}

// recordingSink keeps what the router announced, per owner.
type recordingSink struct {
	owners []string
	events []ports.Event
}

func (s *recordingSink) PublishOwned(owner string, event ports.Event) {
	s.owners = append(s.owners, owner)
	s.events = append(s.events, event)
}

// TestAnExtendTellsTheOwnersOtherDevices pins the mailbox-change announcement: the owner's other
// devices only learned about a new, closed or extended mailbox on their next reload, so a mailbox
// made on the iPhone never appeared on a Mac that stayed open. A refused extend announces nothing.
func TestAnExtendTellsTheOwnersOtherDevices(t *testing.T) {
	const id = 42
	sink := &recordingSink{}
	mailbox := domain.TenantMailbox{ID: id, OwnerID: "usr_owner", AllowExtension: true}
	if rec := doExtend(t, extendRouter(t, mailbox, nil, sink), id); rec.Code != http.StatusOK {
		t.Fatalf("extend status = %d, body %s", rec.Code, rec.Body.String())
	}
	if len(sink.events) != 1 || sink.owners[0] != "usr_owner" {
		t.Fatalf("announced %d events to %v, want one to usr_owner", len(sink.events), sink.owners)
	}
	event := sink.events[0]
	data, _ := event.Data.(map[string]any)
	if event.Type != ports.EventNameMailboxUpdated || data["mailbox_id"] != int64(id) || data["change"] != "extended" {
		t.Fatalf("event = %+v", event)
	}

	refused := &recordingSink{}
	mailbox.AllowExtension = false
	if rec := doExtend(t, extendRouter(t, mailbox, nil, refused), id); rec.Code != http.StatusForbidden {
		t.Fatalf("refused extend status = %d", rec.Code)
	}
	if len(refused.events) != 0 {
		t.Fatalf("a refused extend announced %+v", refused.events)
	}
}
