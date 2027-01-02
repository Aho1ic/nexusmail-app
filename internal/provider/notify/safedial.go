package notify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"syscall"
	"time"
)

var (
	ErrPrivateIPBlocked = errors.New("connection to private/local IP is blocked")
)

// SafeDialer creates a net.Dialer that refuses connections to loopback, private,
// link-local, ULA and reserved IP addresses unless allowPrivate is enabled. The
// check runs on the address actually dialled, after resolution, so a hostname that
// re-resolves to an internal address between validation and connect is caught too.
func SafeDialer(allowPrivate bool) *net.Dialer {
	return &net.Dialer{
		Control: func(network, address string, c syscall.RawConn) error {
			if allowPrivate {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				host = address
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return nil
			}
			if isBlockedIP(ip) {
				return fmt.Errorf("%w: %s", ErrPrivateIPBlocked, ip)
			}
			return nil
		},
	}
}

// reservedNets are the ranges the net.IP predicates below do not cover and no
// webhook has a reason to reach. Each was dialled before it was listed here.
var reservedNets = mustParseCIDRs(
	"0.0.0.0/8",       // "this network": Linux routes 0.x.x.x to the local host
	"100.64.0.0/10",   // carrier-grade NAT, also Tailscale's tailnet addresses
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // documentation
	"198.18.0.0/15",   // benchmarking, which appliances use for internal networks
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"240.0.0.0/4",     // reserved, through the limited broadcast address
	"::/96",           // IPv4-compatible (deprecated); :: and ::1 are caught above
	"64:ff9b:1::/48",  // local-use NAT64 (RFC 8215): a translator inside the network
	"100::/64",        // discard-only
	"2001::/32",       // Teredo: tunnels to an IPv4 address hidden in the suffix
	"2001:db8::/32",   // documentation
	"fec0::/10",       // site-local (deprecated), still routed inside some networks
)

// nat64 and sixToFour carry an IPv4 address that a translator or relay connects
// to, so it is the embedded address that decides: 64:ff9b::7f00:1 is 127.0.0.1.
// Blocking the prefixes outright would also refuse every public IPv4 target on an
// IPv6-only network, where DNS64 hands out exactly these addresses.
var (
	nat64     = mustParseCIDRs("64:ff9b::/96")[0]
	sixToFour = mustParseCIDRs("2002::/16")[0]
)

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, len(cidrs))
	for i, cidr := range cidrs {
		_, parsed, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		nets[i] = parsed
	}
	return nets
}

func isBlockedIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// IsPrivate covers 10/8, 172.16/12, 192.168/16 and fc00::/7; the cloud metadata
	// service (169.254.169.254) is link-local and caught above.
	if ip.IsPrivate() {
		return true
	}
	for _, reserved := range reservedNets {
		if reserved.Contains(ip) {
			return true
		}
	}
	if len(ip) == net.IPv6len {
		switch {
		case nat64.Contains(ip):
			return isBlockedIP(net.IPv4(ip[12], ip[13], ip[14], ip[15]))
		case sixToFour.Contains(ip):
			return isBlockedIP(net.IPv4(ip[2], ip[3], ip[4], ip[5]))
		}
	}
	return false
}

// ValidateTargetHost checks resolved IPs at dial time.
func ValidateTargetHost(ctx context.Context, host string, allowPrivate bool) error {
	if allowPrivate {
		return nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if isBlockedIP(ip) {
			return fmt.Errorf("%w: %s resolves to %s", ErrPrivateIPBlocked, host, ip)
		}
	}
	return nil
}

// IsLocalIP reports an address SafeDialer refuses without allowPrivate: loopback, private, link-local, ULA and the
// reserved ranges. New-mail notifications use it to send plain HTTP only to such an address.
func IsLocalIP(ip net.IP) bool { return isBlockedIP(ip) }

// PublicHost reports whether a host is, or resolves to, an address outside the local network. A name that does not
// resolve is not called public: nothing can be sent to it either.
func PublicHost(ctx context.Context, host string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(ips, func(ip net.IP) bool { return !isBlockedIP(ip) })
}
