package notify

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const redirectSentinel = "sentinel-redirect-credential-0000"

// hookTarget counts what reached it and records the credential header it saw.
type hookTarget struct {
	hits       atomic.Int32
	credential atomic.Value
}

func (h *hookTarget) handler(w http.ResponseWriter, r *http.Request) {
	h.hits.Add(1)
	h.credential.Store(r.Header.Get("X-Hook-Token"))
	w.WriteHeader(http.StatusNoContent)
}

func redirectingTo(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	}
}

func hookConfig(url string) WebhookActionConfig {
	return WebhookActionConfig{
		URL:      url,
		Method:   http.MethodPost,
		BodyType: "json",
		Body:     `{"subject":"template data"}`,
		Headers:  []WebhookHeader{{Key: "X-Hook-Token", Value: redirectSentinel, Secret: true}},
	}
}

// TestWebhookRefusesCrossOriginRedirect: a 307 to another origin used to be
// followed with every header copied, so a custom credential header and the
// rendered body reached the second host.
func TestWebhookRefusesCrossOriginRedirect(t *testing.T) {
	other := &hookTarget{}
	otherServer := httptest.NewServer(http.HandlerFunc(other.handler))
	defer otherServer.Close()
	first := httptest.NewServer(redirectingTo(otherServer.URL + "/collect"))
	defer first.Close()

	status, err := NewWebhookSender(true).Send(context.Background(), hookConfig(first.URL+"/hook"), "")
	if !errors.Is(err, errRedirectRefused) {
		t.Fatalf("Send = %d, %v; want the redirect refused", status, err)
	}
	if other.hits.Load() != 0 {
		t.Fatalf("the redirect target received %d request(s)", other.hits.Load())
	}
}

func TestWebhookFollowsSameOriginRedirect(t *testing.T) {
	target := &hookTarget{}
	mux := http.NewServeMux()
	mux.HandleFunc("/final", target.handler)
	mux.HandleFunc("/hook", redirectingTo("/final"))
	server := httptest.NewServer(mux)
	defer server.Close()

	status, err := NewWebhookSender(true).Send(context.Background(), hookConfig(server.URL+"/hook"), "")
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("Send = %d, %v", status, err)
	}
	if target.hits.Load() != 1 || target.credential.Load() != redirectSentinel {
		t.Fatalf("final request: hits=%d header=%v", target.hits.Load(), target.credential.Load())
	}
}

// TestWebhookRefusesHTTPSDowngrade: the same host and port over plain HTTP is
// another origin, so the credential is never sent in the clear.
func TestWebhookRefusesHTTPSDowngrade(t *testing.T) {
	plain := &hookTarget{}
	plainServer := httptest.NewServer(http.HandlerFunc(plain.handler))
	defer plainServer.Close()
	secure := httptest.NewTLSServer(redirectingTo(plainServer.URL + "/hook"))
	defer secure.Close()

	sender := NewWebhookSender(true)
	sender.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: certPool(secure)}

	if _, err := sender.Send(context.Background(), hookConfig(secure.URL+"/hook"), ""); !errors.Is(err, errRedirectRefused) {
		t.Fatalf("Send = %v; want the downgrade refused", err)
	}
	if plain.hits.Load() != 0 {
		t.Fatalf("the plain-HTTP target received %d request(s)", plain.hits.Load())
	}
}

func TestWebhookStopsAfterRedirectLimit(t *testing.T) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/", http.StatusFound)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	if _, err := NewWebhookSender(true).Send(context.Background(), hookConfig(server.URL+"/"), ""); err == nil {
		t.Fatal("a redirect loop was reported as delivered")
	}
	if hits.Load() > maxWebhookRedirects {
		t.Fatalf("followed %d requests, limit %d", hits.Load(), maxWebhookRedirects)
	}
}

func certPool(server *httptest.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return pool
}
