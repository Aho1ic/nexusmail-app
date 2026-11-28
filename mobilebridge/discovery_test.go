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
	queried []string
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
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v, want %+v", got, want)
	}
	// Only the domain is looked up, never the address.
	for _, query := range fake.queried {
		if !strings.HasSuffix(query, " example.org") && !strings.HasSuffix(query, "._tcp.example.org") {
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
	if raw != `{"imaps":null,"imap":null,"submissions":null,"submission":null,"mx":null}` {
		t.Fatalf("raw = %s", raw)
	}
}
