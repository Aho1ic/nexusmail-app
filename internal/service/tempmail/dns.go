package tempmail

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"nexusmail/internal/domain"
)

type DNSRecord struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	Priority *int   `json:"priority,omitempty"`
	TTL      int    `json:"ttl"`
}

type DomainDNSConfig struct {
	Records         []DNSRecord `json:"dns_records"`
	CFWorkerSnippet string      `json:"cf_worker_snippet,omitempty"`
}

func (s *Service) GenerateDNSConfig(dom domain.TempDomain, publicURL, secret string) DomainDNSConfig {
	var records []DNSRecord

	if dom.Ingress == "cloudflare" {
		snippet := fmt.Sprintf(`// Cloudflare Email Worker for %s
// Bindings: NEXUSMAIL_URL="%s", NEXUSMAIL_INBOUND_SECRET (Secret)
// Catch-all or custom address -> Send to Worker`, dom.Domain, publicURL)

		return DomainDNSConfig{
			Records: []DNSRecord{
				{Type: "MX", Name: "@", Content: "route1.mx.cloudflare.net", Priority: intPtr(10), TTL: 3600},
				{Type: "MX", Name: "@", Content: "route2.mx.cloudflare.net", Priority: intPtr(20), TTL: 3600},
				{Type: "MX", Name: "@", Content: "route3.mx.cloudflare.net", Priority: intPtr(30), TTL: 3600},
			},
			CFWorkerSnippet: snippet,
		}
	}

	// Direct ingress mode. With a configured MX host the domain only has to point
	// at it; without one the wizard has the user create mail.<base> and point it at
	// the server's addresses. Address records belong to the second case only (§6.5):
	// under a configured host they named a record inside the user's zone after a
	// host that lives somewhere else.
	mxHost := strings.TrimSuffix(s.cfg.DefaultMXHost, ".")
	ownHost := mxHost == ""
	if ownHost {
		mxHost = "mail." + dom.BaseDomain
	}

	records = append(records, DNSRecord{
		Type:     "MX",
		Name:     "@",
		Content:  mxHost,
		Priority: intPtr(10),
		TTL:      3600,
	})

	if dom.Kind == "wildcard" {
		records = append(records, DNSRecord{
			Type:     "MX",
			Name:     "*",
			Content:  mxHost,
			Priority: intPtr(10),
			TTL:      3600,
		})
	}

	for _, ip := range s.cfg.ServerIPs {
		if !ownHost {
			break
		}
		recordType := "A"
		if strings.Contains(ip, ":") {
			recordType = "AAAA"
		}
		records = append(records, DNSRecord{
			Type:    recordType,
			Name:    strings.TrimSuffix(mxHost, "."+dom.BaseDomain),
			Content: ip,
			TTL:     3600,
		})
	}

	return DomainDNSConfig{
		Records: records,
	}
}

func intPtr(i int) *int {
	return &i
}

// NewResolver returns the resolver domain verification queries: nil, which leaves
// the system resolver in charge, when server is empty, and otherwise one that sends
// every query to server (NEXUSMAIL_DNS_RESOLVER, host or host:port). The setting
// exists for deployments whose container DNS caches or splits answers; it was read
// into the config and never reached the verifier, so those deployments verified
// against exactly the DNS they had configured around.
func NewResolver(server string) Resolver {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil
	}
	address := resolverAddress(server)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &defaultResolver{resolver: &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
	}}
}

// resolverAddress adds the DNS port to a server given without one.
func resolverAddress(server string) string {
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(strings.Trim(server, "[]"), "53")
}
