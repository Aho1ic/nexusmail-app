package mobilebridge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
)

type fakeMailDNS struct {
	srv     map[string][]*net.SRV
	mx      []*net.MX
	txt     []string
	cname   string
	queried []string
}

func (f *fakeMailDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	f.queried = append(f.queried, "TXT "+name)
	if f.txt == nil {
		return nil, errors.New("no TXT")
	}
	return f.txt, nil
}

func (f *fakeMailDNS) LookupCNAME(_ context.Context, host string) (string, error) {
	f.queried = append(f.queried, "CNAME "+host)
	if f.cname == "" {
		return host + ".", nil
	}
	return f.cname, nil
}

func (f *fakeMailDNS) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	f.queried = append(f.queried, "_"+service+"._"+proto+"."+name)
	records, ok := f.srv[service]
	if !ok {
		return "", nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return "", records, nil
}

func (f *fakeMailDNS) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	f.queried = append(f.queried, "MX "+name)
	if f.mx == nil {
		return nil, errors.New("no MX")
	}
	return f.mx, nil
}

func useFakeMailDNS(t *testing.T, fake *fakeMailDNS) {
	t.Helper()
	previous := mailDNSResolver
	mailDNSResolver = fake
	t.Cleanup(func() { mailDNSResolver = previous })
}

func TestLookupMailDNSReportsSRVAndMX(t *testing.T) {
	fake := &fakeMailDNS{
		srv: map[string][]*net.SRV{
			"imaps":      {{Target: "IMAP.Example.org.", Port: 993}},
			"imap":       {{Target: ".", Port: 0}},
			"submission": {{Target: "smtp.example.org.", Port: 587}},
			"pop3s":      {{Target: "POP.example.org.", Port: 995}},
		},
		mx: []*net.MX{{Host: "mx1.Example-Host.net.", Pref: 10}},
	}
	useFakeMailDNS(t, fake)

	raw, err := LookupMailDNSJSON(" Example.ORG. ")
	if err != nil {
		t.Fatal(err)
	}
	var got mailDNS
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	want := mailDNS{
		IMAPS:      []mailDNSRecord{{Target: "imap.example.org", Port: 993}},
		Submission: []mailDNSRecord{{Target: "smtp.example.org", Port: 587}},
		MX:         []string{"mx1.example-host.net"},
		POP3S:      []mailDNSRecord{{Target: "pop.example.org", Port: 995}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v, want %+v", got, want)
	}
	// Only the domain is looked up, never the address.
	for _, query := range fake.queried {
		if !strings.HasSuffix(query, " example.org") && !strings.HasSuffix(query, "._tcp.example.org") &&
			query != "CNAME autodiscover.example.org" {
			t.Errorf("unexpected query %q", query)
		}
	}
}

func TestLookupMailDNSRefusesNonDomains(t *testing.T) {
	useFakeMailDNS(t, &fakeMailDNS{})
	for _, input := range []string{"", "localhost", "user@example.org", "exa mple.org", "-bad.org", "example.org/x", "1.2.3.4"} {
		if _, err := LookupMailDNSJSON(input); err == nil {
			t.Errorf("LookupMailDNSJSON(%q) accepted a non-domain", input)
		}
	}
}

func TestLookupMailDNSFailuresLeaveListsEmpty(t *testing.T) {
	useFakeMailDNS(t, &fakeMailDNS{})
	raw, err := LookupMailDNSJSON("example.org")
	if err != nil {
		t.Fatal(err)
	}
	if raw != `{"imaps":null,"imap":null,"submissions":null,"submission":null,"mx":null,"pop3s":null,"pop3":null}` {
		t.Fatalf("raw = %s", raw)
	}
}

func TestLookupMailDNSReportsSPFIncludesAndTheAutodiscoverAlias(t *testing.T) {
	fake := &fakeMailDNS{
		mx: []*net.MX{{Host: "eu-smtp-inbound-1.mimecast.com.", Pref: 10}},
		txt: []string{
			"google-site-verification=abc",
			"v=spf1 ip4:192.0.2.1 include:spf.protection.outlook.com ~include:_spf.Google.com. redirect=_spf.example.org -all",
		},
		cname: "AutoDiscover.Outlook.com.",
	}
	useFakeMailDNS(t, fake)
	raw, err := LookupMailDNSJSON("example.org")
	if err != nil {
		t.Fatal(err)
	}
	var got mailDNS
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if want := []string{"spf.protection.outlook.com", "_spf.google.com", "_spf.example.org"}; !reflect.DeepEqual(got.SPF, want) {
		t.Fatalf("SPF = %v, want %v", got.SPF, want)
	}
	if got.Autodiscover != "autodiscover.outlook.com" {
		t.Fatalf("Autodiscover = %q", got.Autodiscover)
	}
}

func TestSPFIncludesReadOnlyTheSPFRecord(t *testing.T) {
	if got := spfIncludes([]string{"include:spf.example.org", "v=spf1 -all"}); got != nil {
		t.Fatalf("got %v", got)
	}
	if got := spfIncludes([]string{"v=spf1 include:bad_domain include:spf.mail.qq.com"}); !reflect.DeepEqual(got, []string{"spf.mail.qq.com"}) {
		t.Fatalf("got %v", got)
	}
}
