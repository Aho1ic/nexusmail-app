//go:build sqlite_fts5

package imap

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConfiguredDialerIsUsedForBothTLSModes(t *testing.T) {
	h := newHarness(t)
	refused := errors.New("proxy refused")
	for _, mode := range []string{"implicit", "starttls"} {
		s := NewSupervisor(h.repo, nil, h.accounts, nil, h.events, WithDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" || address != "mail.example.invalid:993" {
				t.Errorf("wrong proxy target: %s %s", network, address)
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Error("dial has no timeout")
			}
			return nil, refused
		}))
		account := h.account
		account.IMAPHost = "mail.example.invalid"
		account.IMAPPort = 993
		account.IMAPTLSMode = mode
		_, err := s.connect(context.Background(), account, nil, time.Second)
		if !errors.Is(err, refused) {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

func TestConfiguredDialerStillVerifiesTLS(t *testing.T) {
	h := newHarness(t)
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	s := NewSupervisor(h.repo, nil, h.accounts, nil, h.events, WithDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}))
	account := h.account
	account.IMAPTLSMode = "implicit"
	_, err := s.connect(context.Background(), account, nil, time.Second)
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	if !errors.As(err, &unknown) && !errors.As(err, &hostname) {
		t.Fatalf("expected certificate rejection, got %v", err)
	}
}
