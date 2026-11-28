package mobilebridge

import (
	"context"
	"encoding/json"
	"net"
	"regexp"
	"strings"
	"time"
)

// mailDNSRecord is one SRV answer: where a mail service for the domain runs.
type mailDNSRecord struct {
	Target string `json:"target"`
	Port   int    `json:"port"`
}

// mailDNS is what DNS says about a mail domain, for the app's server discovery: RFC 6186 SRV records for IMAP and
// submission, and the MX hosts, which name the provider behind a custom domain. The lookups live here because the
// bridge already links Go's resolver, which uses the system's; Swift would need dnssd callbacks for the same answers.
type mailDNS struct {
	IMAPS       []mailDNSRecord `json:"imaps"`
	IMAP        []mailDNSRecord `json:"imap"`
	Submissions []mailDNSRecord `json:"submissions"`
	Submission  []mailDNSRecord `json:"submission"`
	MX          []string        `json:"mx"`
}

// mailDNSResolver is the resolver the lookups use; tests replace it.
var mailDNSResolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
} = net.DefaultResolver

// mailDNSTimeout bounds all five lookups together: discovery has other sources to try, and the user is waiting.
const mailDNSTimeout = 8 * time.Second

var mailDomainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// LookupMailDNSJSON returns the SRV and MX records for the domain part of an address, as JSON. A lookup that fails or
// finds nothing leaves its list empty, because discovery then moves on to its next source; only a domain that is not
// a hostname is an error. Only the domain is looked up: the address itself never leaves the device here.
func LookupMailDNSJSON(domain string) (string, error) {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if len(domain) > 253 || !mailDomainPattern.MatchString(domain) {
		return "", newError(CodeInvalidArgument, "not a mail domain")
	}
	ctx, cancel := context.WithTimeout(context.Background(), mailDNSTimeout)
	defer cancel()
	var out mailDNS
	srv := func(service string) []mailDNSRecord {
		_, records, err := mailDNSResolver.LookupSRV(ctx, service, "tcp", domain)
		if err != nil {
			return nil
		}
		var list []mailDNSRecord
		for _, record := range records {
			target := strings.ToLower(strings.TrimSuffix(record.Target, "."))
			// A target of "." says the service is deliberately not offered (RFC 6186 section 3.4).
			if target == "" || record.Port == 0 {
				continue
			}
			list = append(list, mailDNSRecord{Target: target, Port: int(record.Port)})
		}
		return list
	}
	out.IMAPS = srv("imaps")
	out.IMAP = srv("imap")
	out.Submissions = srv("submissions")
	out.Submission = srv("submission")
	if records, err := mailDNSResolver.LookupMX(ctx, domain); err == nil {
		for _, record := range records {
			if host := strings.ToLower(strings.TrimSuffix(record.Host, ".")); host != "" {
				out.MX = append(out.MX, host)
			}
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return "", newError(CodeInternal, "encode mail DNS records")
	}
	return string(data), nil
}
