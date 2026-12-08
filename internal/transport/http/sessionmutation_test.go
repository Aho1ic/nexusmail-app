//go:build sqlite_fts5

package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/realtime"
	sessionservice "nexusmail/internal/service/session"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

func TestMarkReadRequiresCSRFFromTheCurrentCookieSession(t *testing.T) {
	h := newHarness(t)
	fixture := h.seedFeed(1)
	ctx := context.Background()
	sessions := sessionservice.New(h.repo, testAPIKey, time.Hour, 24*time.Hour)
	_, oldCSRF, _, err := sessions.Create(ctx, testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	token, currentCSRF, _, err := sessions.Create(ctx, testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	messagePath := fmt.Sprintf("/api/v1/messages/%d", fixture.ids[0])

	for _, item := range []struct {
		method string
		path   string
		csrf   string
		status int
	}{
		{http.MethodGet, "/api/v1/messages", "", http.StatusOK},
		// Another session's CSRF token: this session is alive, so 403 csrf_mismatch (review round 3, S13).
		{http.MethodPatch, messagePath, oldCSRF, http.StatusForbidden},
		{http.MethodPost, "/api/v1/messages/mark-read", oldCSRF, http.StatusForbidden},
		{http.MethodPatch, messagePath, currentCSRF, http.StatusOK},
		{http.MethodPost, "/api/v1/messages/mark-read", currentCSRF, http.StatusOK},
	} {
		request := httptest.NewRequest(item.method, item.path, strings.NewReader(`{"is_read":true}`))
		request.AddCookie(&http.Cookie{Name: sessionservice.CookieName, Value: token})
		request.Header.Set("X-CSRF-Token", item.csrf)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "http://localhost:13737")
		response := httptest.NewRecorder()
		h.router.ServeHTTP(response, request)
		if response.Code != item.status {
			t.Fatalf("%s status = %d, want %d", item.method, response.Code, item.status)
		}
		if response.Code == http.StatusForbidden {
			stored, _, err := h.repo.GetMessage(ctx, fixture.ids[0])
			if err != nil {
				t.Fatal(err)
			}
			if stored.IsRead {
				t.Fatal("a rejected request marked the message read")
			}
		}
	}
	stored, _, err := h.repo.GetMessage(ctx, fixture.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if !stored.IsRead {
		t.Fatal("the matching session and CSRF token did not mark the message read")
	}
}

// A websocket authenticates once at the upgrade and then streams events — otp_code
// included — for as long as the socket lives. The watcher is what makes a logout or
// an expired TTL actually disconnect it, so it has to cancel the context the hub is
// serving on rather than wait for the client to go away.
func TestWatchSessionCancelsWhenTheSessionIsGone(t *testing.T) {
	h := newHarness(t)
	token, _, _, err := h.server.sessions.Create(context.Background(), testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Still valid: the watcher must leave a live session alone.
	go h.server.watchSession(ctx, cancel, token, time.Millisecond)
	select {
	case <-ctx.Done():
		t.Fatal("the watcher cancelled a socket whose session is still valid")
	case <-time.After(50 * time.Millisecond):
	}

	if err := h.server.sessions.Delete(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the socket outlived the session it was opened with")
	}
}

// The watcher runs on a context the handler defers cancel on, so it must exit with
// it: a goroutine per socket that never returns is a leak for the life of the
// process.
func TestWatchSessionExitsWithTheHandler(t *testing.T) {
	h := newHarness(t)
	token, _, _, err := h.server.sessions.Create(context.Background(), testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.server.watchSession(ctx, cancel, token, time.Hour)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the watcher is still running after its context was cancelled")
	}
}

// The v2 event socket is served by the gateway router on the request's context. Opened
// with a session cookie it ends with that session, as the v1 socket does (2026-12-01 R28);
// opened with the API key it has no session to end with.
func TestOwnedEventSocketEndsWithItsSession(t *testing.T) {
	h := newHarness(t)
	hub := realtime.NewOwnedHub()
	router := gin.New()
	router.GET("/events", h.server.authenticate(), h.server.endSocketWithSession(5*time.Millisecond), func(c *gin.Context) {
		conn, err := websocket.Accept(c.Writer, c.Request, nil)
		if err != nil {
			return
		}
		hub.ServeOwned(c.Request.Context(), conn, "owner")
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token, _, _, err := h.server.sessions.Create(ctx, testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(header http.Header) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, server.URL+"/events", &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	byCookie := dial(http.Header{"Cookie": {sessionservice.CookieName + "=" + token}})
	defer func() { _ = byCookie.CloseNow() }()
	byKey := dial(http.Header{"X-Api-Key": {testAPIKey}})
	defer func() { _ = byKey.CloseNow() }()
	waitForSubscribers := func(want int) {
		t.Helper()
		for hub.SubscriberCount("owner") != want {
			if ctx.Err() != nil {
				t.Fatalf("subscribers = %d, want %d", hub.SubscriberCount("owner"), want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitForSubscribers(2)
	time.Sleep(50 * time.Millisecond)
	waitForSubscribers(2)
	if err := h.server.sessions.Delete(ctx, token); err != nil {
		t.Fatal(err)
	}
	waitForSubscribers(1)
	if _, _, err := byCookie.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("the socket outlived the session it was opened with: %v", err)
	}
}
