package mail

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// A picture in a mail is fetched by the reader's own device, from inside the network it is in. One at localhost or
// 192.168.1.1 lets a sender knock on a router or a service there with the reader's click on "load images", and no
// letter to anybody else has its pictures at such an address.

// leadsInside reports a remote address (isRemoteURL) whose host is written as this device or the network it is in. A
// public name that the DNS answers with a private address, or a public server that redirects to one, is not seen here:
// only a proxy that fetches the pictures could.
func leadsInside(address string) bool {
	host := remoteHost(address)
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap().WithZone("")
		return slices.ContainsFunc(insideNetworks, func(network netip.Prefix) bool { return network.Contains(ip) })
	}
	host, _ = domainForms(strings.TrimSuffix(host, "."))
	if host == "" {
		return false // no host at all: it leads nowhere
	}
	dot := strings.LastIndexByte(host, '.')
	if dot < 0 {
		return true // "localhost", "nas"
	}
	if last := host[dot+1:]; last == "" || last[0] >= '0' && last[0] <= '9' {
		// No name ends in a number. Browsers read 127.1 and 0x7f.0.0.1 as addresses all the same.
		return true
	}
	return slices.ContainsFunc(insideNames, func(name string) bool { return strings.HasSuffix(host, "."+name) })
}

// remoteHost is the host a browser would connect to. Like isRemoteURL it follows the browser's reading, in which
// "http:host", "http:\\host" and "//host" are all addresses.
func remoteHost(address string) string {
	address = strings.ToLower(urlNoise.Replace(strings.TrimSpace(address)))
	for _, scheme := range []string{"https:", "http:"} {
		address = strings.TrimPrefix(address, scheme)
	}
	authority := strings.TrimLeft(address, "/")
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	host := authority[strings.LastIndexByte(authority, '@')+1:]
	if inner, ok := strings.CutPrefix(host, "["); ok {
		host, _, _ = strings.Cut(inner, "]")
	} else {
		host, _, _ = strings.Cut(host, ":")
	}
	if decoded, err := url.PathUnescape(host); err == nil {
		host = decoded
	}
	return host
}

// insideNames end the names that only a local network answers for (RFC 6761, 6762, 8375 and ICANN's reserved ones).
var insideNames = []string{"localhost", "local", "localdomain", "internal", "intranet", "lan", "home", "corp", "home.arpa"}

var insideNetworks = func() []netip.Prefix {
	var networks []netip.Prefix
	for _, one := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4", "::/127", "64:ff9b:1::/48", "fc00::/7", "fe80::/10", "ff00::/8",
	} {
		networks = append(networks, netip.MustParsePrefix(one))
	}
	return networks
}()
