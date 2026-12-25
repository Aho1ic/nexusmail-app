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

// mailDNS is what DNS says about a mail domain, for the app's server discovery: RFC 6186 SRV records for IMAP, POP3
// and submission, and the MX hosts, which name the provider behind a custom domain. The lookups live here because the
// bridge already links Go's resolver, which uses the system's; Swift would need dnssd callbacks for the same answers.
type mailDNS struct {
	IMAPS       []mailDNSRecord `json:"imaps"`
	IMAP        []mailDNSRecord `json:"imap"`
	Submissions []mailDNSRecord `json:"submissions"`
	Submission  []mailDNSRecord `json:"submission"`
	MX          []string        `json:"mx"`
	// POP3S and POP3 are read only when IMAP fails: the app reads a mailbox over IMAP whenever it can.
	POP3S []mailDNSRecord `json:"pop3s"`
	POP3  []mailDNSRecord `json:"pop3"`
	// SPF lists the domains the SPF record includes (`include:` and `redirect=`), and Autodiscover where
	// `autodiscover.<domain>` is an alias of: hints at the mail service when the MX is a filtering gateway that names
	// none (Mimecast in front of Microsoft 365, say).
	SPF          []string `json:"spf,omitempty"`
	Autodiscover string   `json:"autodiscover,omitempty"`
}

// mailDNSResolver is the resolver the lookups use; tests replace it.
var mailDNSResolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
} = net.DefaultResolver

// mailDNSTimeout bounds all seven lookups together: discovery has other sources to try, and the user is waiting.
const mailDNSTimeout = 8 * time.Second

var mailDomainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// spfNamePattern is a domain whose labels may start with an underscore, as SPF names do (`_spf.google.com`).
var spfNamePattern = regexp.MustCompile(`^([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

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
	out.POP3S = srv("pop3s")
	out.POP3 = srv("pop3")
	if records, err := mailDNSResolver.LookupMX(ctx, domain); err == nil {
		for _, record := range records {
			if host := strings.ToLower(strings.TrimSuffix(record.Host, ".")); host != "" {
				out.MX = append(out.MX, host)
			}
		}
	}
	if records, err := mailDNSResolver.LookupTXT(ctx, domain); err == nil {
		out.SPF = spfIncludes(records)
	}
	alias := "autodiscover." + domain
	if target, err := mailDNSResolver.LookupCNAME(ctx, alias); err == nil {
		if target = strings.ToLower(strings.TrimSuffix(target, ".")); target != alias && mailDomainPattern.MatchString(target) {
			out.Autodiscover = target
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return "", newError(CodeInternal, "encode mail DNS records")
	}
	return string(data), nil
}

// spfIncludes returns the domains an SPF record names with `include:` or `redirect=`, lower case, at most 20. Only
// the record that starts with `v=spf1` counts; the others are site verifications and the like.
func spfIncludes(records []string) []string {
	var out []string
	for _, record := range records {
		fields := strings.Fields(strings.ToLower(record))
		if len(fields) == 0 || fields[0] != "v=spf1" {
			continue
		}
		for _, field := range fields[1:] {
			field = strings.TrimLeft(field, "+?~")
			var name string
			switch {
			case strings.HasPrefix(field, "include:"):
				name = strings.TrimPrefix(field, "include:")
			case strings.HasPrefix(field, "redirect="):
				name = strings.TrimPrefix(field, "redirect=")
			default:
				continue
			}
			name = strings.TrimSuffix(name, ".")
			if len(name) <= 253 && spfNamePattern.MatchString(name) && len(out) < 20 {
				out = append(out, name)
			}
		}
	}
	return out
}
