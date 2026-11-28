package notify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
)

func TestSafeDialerBlocksPrivateIPs(t *testing.T) {
	dialer := SafeDialer(false)

	blocked := []string{
		"127.0.0.1:80",
		"10.0.0.1:80",
		"192.168.1.1:80",
		"172.16.0.1:80",
		"169.254.169.254:80",
		"[::1]:80",
	}

	for _, addr := range blocked {
		t.Run(addr, func(t *testing.T) {
			_, err := dialer.DialContext(context.Background(), "tcp", addr)
			if err == nil || !errors.Is(err, ErrPrivateIPBlocked) {
				t.Fatalf("expected ErrPrivateIPBlocked for %s, got %v", addr, err)
			}
		})
	}
}

// TestSafeDialerBlocksReservedRanges covers what the net.IP predicates leave out.
// CGNAT space is where Tailscale and carrier networks put internal hosts, 198.18/15
// is what appliances use for theirs, 0.0.0.0/8 reaches the local host on Linux, and
// the IPv6 transition prefixes carry an IPv4 address a translator will connect to:
// 64:ff9b::7f00:1 is 127.0.0.1 through NAT64. Every one of them was dialled.
func TestSafeDialerBlocksReservedRanges(t *testing.T) {
	dialer := SafeDialer(false)
	for _, addr := range []string{
		"100.64.0.1:80", "100.127.255.254:80", // CGNAT
		"198.18.0.1:80", "198.19.255.254:80", // benchmarking
		"0.1.2.3:80",                         // this network
		"192.0.0.1:80",                       // IETF protocol assignments
		"240.0.0.1:80", "255.255.255.255:80", // reserved, broadcast
		"224.0.0.1:80", "[ff02::1]:80", // multicast
		"[64:ff9b::7f00:1]:80", "[64:ff9b::a00:1]:80", // NAT64 of 127.0.0.1, 10.0.0.1
		"[64:ff9b:1::1]:80",                            // local-use NAT64
		"[2002:7f00:1::1]:80", "[2002:c0a8:101::1]:80", // 6to4 of 127.0.0.1, 192.168.1.1
		"[2001:0:4136:e378:8000:63bf:3fff:fdd2]:80", // Teredo
		"[::ffff:127.0.0.1]:80", "[::127.0.0.1]:80", // IPv4-mapped, IPv4-compatible
		"[fec0::1]:80", "[100::1]:80", "[2001:db8::1]:80", // site-local, discard, documentation
	} {
		t.Run(addr, func(t *testing.T) {
			_, err := dialer.DialContext(context.Background(), "tcp", addr)
			if err == nil || !errors.Is(err, ErrPrivateIPBlocked) {
				t.Fatalf("expected ErrPrivateIPBlocked for %s, got %v", addr, err)
			}
		})
	}
	// Public destinations, including a public IPv4 reached through NAT64 on an
	// IPv6-only network, stay reachable. Checked without dialling.
	for _, host := range []string{"8.8.8.8", "2606:4700:4700::1111", "64:ff9b::808:808", "2002:808:808::1"} {
		if isBlockedIP(net.ParseIP(host)) {
			t.Errorf("public address %s was blocked", host)
		}
	}
}

func TestRedactStripsSensitiveURL(t *testing.T) {
	secretToken := "secret-bot-token-12345"
	rawURL := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", secretToken)

	urlErr := &url.Error{
		Op:  "Post",
		URL: rawURL,
		Err: errors.New("connection reset by peer"),
	}

	redacted := Redact(urlErr)
	if redacted == nil {
		t.Fatal("expected error")
	}

	errStr := redacted.Error()
	if strings.Contains(errStr, secretToken) {
		t.Fatalf("redacted error must not contain secret token, got: %s", errStr)
	}
	if strings.Contains(errStr, "api.telegram.org") {
		t.Fatalf("redacted error must not contain full URL, got: %s", errStr)
	}
	if !strings.Contains(errStr, "Post") || !strings.Contains(errStr, "connection reset by peer") {
		t.Fatalf("redacted error missing op or cause: %s", errStr)
	}
}
