package mobilebridge

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// A path whose IPv6 connect succeeds and then never speaks TLS (broken PMTU, filtered ICMPv6) stalled every
// connection until the deadline: Happy Eyeballs only races the TCP connect. The attempt is repeated over IPv4,
// which answers, and later connections go there first.
func TestAStalledIPv6ConnectionIsRetriedOverIPv4(t *testing.T) {
	preferIPv4.Store(false)
	t.Cleanup(func() { preferIPv4.Store(false) })
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)

	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	backend.AddUser(user)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return backend.NewSession(), nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true,
	})
	v4, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(v4) }()
	t.Cleanup(func() { _ = v4.Close(); <-served; _ = server.Close() })
	port := v4.Addr().(*net.TCPAddr).Port

	// The IPv6 side of the same port accepts and then says nothing.
	v6, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(port))
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	stalled := make(chan net.Conn, 4)
	go func() {
		for {
			conn, err := v6.Accept()
			if err != nil {
				return
			}
			stalled <- conn
		}
	}()
	t.Cleanup(func() {
		_ = v6.Close()
		close(stalled)
		for conn := range stalled {
			_ = conn.Close()
		}
	})
	if addrs, _ := net.DefaultResolver.LookupIPAddr(context.Background(), "localhost"); len(addrs) == 0 || addrs[0].IP.To4() != nil {
		t.Skip("localhost does not resolve to ::1 first here, so the IPv6 path is never tried")
	}

	started := time.Now()
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: port, Username: "user", TLSMode: "implicit", StallSeconds: 1,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("dial after the IPv6 stall: %v", err)
	}
	defer session.Close()
	if !preferIPv4.Load() {
		t.Error("the IPv4 preference was not recorded")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Errorf("the fallback took %v", elapsed)
	}
	// With the preference set, the next connection goes to IPv4 directly.
	again, err := Dial(&ConnectConfig{Host: "localhost", Port: port, Username: "user", TLSMode: "implicit", StallSeconds: 1}, "secret", nil)
	if err != nil {
		t.Fatalf("second dial: %v", err)
	}
	again.Close()
}

// The preference never cuts off a destination that has no IPv4 (an IPv6-only network): IPv4 is tried first, and any
// family after it.
func TestPreferringIPv4StillReachesAnIPv6OnlyAddress(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer listener.Close()
	go func() {
		if conn, err := listener.Accept(); err == nil {
			_ = conn.Close()
		}
	}()
	preferIPv4.Store(true)
	t.Cleanup(func() { preferIPv4.Store(false) })
	conn, err := directDial(context.Background(), listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("IPv6-only address unreachable with the IPv4 preference: %v", err)
	}
	conn.Close()
}
