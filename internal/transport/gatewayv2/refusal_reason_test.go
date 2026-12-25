package gatewayv2

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/control/calllog"
	"nexusmail/internal/controltoken"
	"nexusmail/internal/domain"
)

// callSink keeps the rows a recorder writes.
type callSink struct {
	mu   sync.Mutex
	rows []calllog.Record
}

func (s *callSink) WriteCalls(_ context.Context, rows []calllog.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, rows...)
	return nil
}

// logged serves the requests over a router with the call log in front and returns the answers and the rows.
func logged(t *testing.T, mount func(*gin.Engine), requests ...*http.Request) ([]*httptest.ResponseRecorder, []calllog.Record) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	sink := &callSink{}
	recorder, err := calllog.NewRecorder(sink, calllog.Config{})
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(calllog.Middleware(recorder, calllog.MiddlewareConfig{NodeID: "official"}))
	mount(router)
	var answers []*httptest.ResponseRecorder
	for _, request := range requests {
		answer := httptest.NewRecorder()
		router.ServeHTTP(answer, request)
		answers = append(answers, answer)
	}
	// A cancelled recorder writes what is queued and returns.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	recorder.Run(ctx)
	return answers, sink.rows
}

func withBearer(method, path, token, body string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request
}

func sessionToken(t *testing.T, key ed25519.PrivateKey, session string, at time.Time) string {
	t.Helper()
	token, err := controltoken.SignSession(key, "user-42", session, at, controltoken.AccessTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func officialSource(t *testing.T, entitlement EntitlementResolver) *OfficialPrincipalSource {
	t.Helper()
	source, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", entitlement, nil)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// The log tells the refusals apart and the caller cannot: one answer for all of them, so a guesser learns nothing.
func TestARefusedCredentialIsToldApartInTheLogOnly(t *testing.T) {
	now := time.Now()
	source := officialSource(t, nil)
	source.Revoked = NewSessionRevocations(nil)
	source.Revoked.Revoke([]string{"ended"})
	refused := officialSource(t, stubEntitlement{err: errors.New("control entitlement lookup returned 404")})
	foreign := ed25519.NewKeyFromSeed([]byte("a-different-deployment-seed-0000"))

	const path = "/api/gateway/v2/mailboxes"
	cases := []struct {
		name, token, reason string
		source              PrincipalSource
	}{
		{"no credential", "", calllog.ReasonNoCredential, source},
		{"expired", sessionToken(t, officialSigningKey, "live", now.Add(-time.Hour)), calllog.ReasonCredentialExpired, source},
		{"not a token", "nonsense", calllog.ReasonCredentialInvalid, source},
		{"signed by another key", sessionToken(t, foreign, "live", now), calllog.ReasonCredentialInvalid, source},
		{"an ended session", sessionToken(t, officialSigningKey, "ended", now), calllog.ReasonSessionEnded, source},
		// The credential is fine here: the control plane refused to answer for the account, which none of the
		// words describes, so the row says nothing rather than something wrong.
		{"an account the control plane refuses", sessionToken(t, officialSigningKey, "live", now), "", refused},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			answers, rows := logged(t, func(router *gin.Engine) {
				Mount(router.Group(""), RouterDeps{Tenants: mountTestStore(t), Principal: c.source})
			}, withBearer(http.MethodGet, path, c.token, ""))
			if got := answers[0].Body.String(); answers[0].Code != http.StatusUnauthorized ||
				got != `{"error":{"code":"authentication_required","message":"authentication required","request_id":""}}` {
				t.Errorf("answer = %d %s", answers[0].Code, got)
			}
			if len(rows) != 1 || rows[0].Reason != c.reason || rows[0].ErrorCode != "authentication_required" {
				t.Errorf("rows = %+v, want one with reason %q", rows, c.reason)
			}
		})
	}
}

func TestARefusedLiveActivityIsToldApartInTheLog(t *testing.T) {
	now := time.Now()
	store := mountTestStore(t)
	mailbox, err := func() (domain.TenantMailbox, error) {
		if err := store.EnsureTenant(context.Background(), "user-42", "official", now.UnixMilli()); err != nil {
			return domain.TenantMailbox{}, err
		}
		return store.CreateTenantMailbox(context.Background(), domain.TenantMailbox{
			OwnerID: "user-42", DomainID: 1, Address: "live@temp.example", Status: "receiving", MaxMessages: 3,
			CreatedAtMs: now.UnixMilli(), AcceptUntilMs: now.Add(time.Hour).UnixMilli(), ReadUntilMs: now.Add(2 * time.Hour).UnixMilli(),
			PolicyVersion: "free_daily_v1", EntitlementSource: string(domain.EntitlementFreeDaily), Revision: 1,
		})
	}()
	if err != nil {
		t.Fatalf("seed the mailbox: %v", err)
	}
	// The principal source is not told about the revocations, which is the window a registration can fall in: the
	// session ends between the credential check and the registration.
	register := func(t *testing.T, revoked *SessionRevocations) calllog.Record {
		t.Helper()
		live, _ := newSessionLive(now)
		live.RefuseEnded(revoked)
		request := withBearer(http.MethodPut, "/api/gateway/v2/mailboxes/"+strconv.FormatInt(mailbox.ID, 10)+"/live-activity",
			sessionToken(t, officialSigningKey, "session-a", now), `{"token":"`+tokenA+`","environment":"production"}`)
		answers, rows := logged(t, func(router *gin.Engine) {
			Mount(router.Group(""), RouterDeps{Tenants: store, Principal: officialSource(t, nil), LiveActivities: live})
		}, request)
		var body struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(answers[0].Body.Bytes(), &body)
		if answers[0].Code != http.StatusUnauthorized || body.Error.Code != "authentication_required" || len(rows) != 1 {
			t.Fatalf("answer = %d %s, rows %+v", answers[0].Code, answers[0].Body.String(), rows)
		}
		return rows[0]
	}

	ended := NewSessionRevocations(func() time.Time { return now.Add(-time.Hour) })
	ended.Revoke([]string{"session-a"})
	if row := register(t, ended); row.Reason != calllog.ReasonSessionEnded {
		t.Errorf("an ended session: reason = %q", row.Reason)
	}
	// Built after the token was minted: the app renews it at Control and registers again.
	if row := register(t, NewSessionRevocations(func() time.Time { return now.Add(time.Minute) })); row.Reason != calllog.ReasonCredentialExpired {
		t.Errorf("a credential from before the start: reason = %q", row.Reason)
	}
}

func TestThePingNeedsNoAccount(t *testing.T) {
	answers, _ := logged(t, func(router *gin.Engine) {
		// No principal source at all: every data route answers 503 here.
		Mount(router.Group(""), RouterDeps{Tenants: mountTestStore(t)})
	}, httptest.NewRequest(http.MethodGet, PingPath, nil), httptest.NewRequest(http.MethodGet, "/api/gateway/v2/capabilities", nil))
	if answers[0].Code != http.StatusOK || answers[0].Body.String() != `{"status":"ok"}` {
		t.Errorf("ping = %d %s", answers[0].Code, answers[0].Body.String())
	}
	if answers[1].Code == http.StatusOK {
		t.Error("a data route was opened along with the ping")
	}
}
