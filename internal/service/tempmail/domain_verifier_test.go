//go:build sqlite_fts5

package tempmail

import (
	"context"
	"net"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type fakeResolver struct {
	mxRecords map[string][]*net.MX
	ipRecords map[string][]net.IP
	err       error
}

func (f *fakeResolver) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.mxRecords[name], nil
}

func (f *fakeResolver) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.ipRecords[host], nil
}

func TestDomainVerifierDirectAndCloudflare(t *testing.T) {
	repo, _, _, pub := setupTestServices(t)
	ctx := context.Background()

	// 1. Direct mode domain
	directDom := domain.TempDomain{
		Domain:     "direct.com",
		BaseDomain: "direct.com",
		Kind:       "exact",
		Ingress:    "direct",
		Status:     "pending",
	}
	if err := repo.CreateTempDomain(ctx, &directDom); err != nil {
		t.Fatal(err)
	}

	fakeRes := &fakeResolver{
		mxRecords: map[string][]*net.MX{
			"direct.com": {
				{Host: "mail.direct.com.", Pref: 10},
			},
		},
		ipRecords: map[string][]net.IP{
			"mail.direct.com": {net.ParseIP("192.0.2.1")},
		},
	}

	verifier := NewDomainVerifier(repo, repo, pub, fakeRes, VerifierConfig{
		MXHost:    "mail.direct.com",
		ServerIPs: []string{"192.0.2.1"},
	})

	res, err := verifier.CheckDomain(ctx, directDom)
	if err != nil {
		t.Fatalf("CheckDomain direct: %v", err)
	}
	if res.Status != "active" || !res.SupportsSingle {
		t.Fatalf("expected active and supports_single, got: %+v", res)
	}

	// 2. Cloudflare mode domain
	cfDom := domain.TempDomain{
		Domain:     "cf.com",
		BaseDomain: "cf.com",
		Kind:       "exact",
		Ingress:    "cloudflare",
		Status:     "pending",
	}
	if err := repo.CreateTempDomain(ctx, &cfDom); err != nil {
		t.Fatal(err)
	}

	fakeRes.mxRecords["cf.com"] = []*net.MX{
		{Host: "route1.mx.cloudflare.net.", Pref: 10},
	}

	resCF, err := verifier.CheckDomain(ctx, cfDom)
	if err != nil {
		t.Fatalf("CheckDomain cf: %v", err)
	}
	if resCF.Status != "active" || !resCF.SupportsSingle {
		t.Fatalf("expected active for cloudflare, got: %+v", resCF)
	}

	// 3. Transient error should not increase failure count
	fakeRes.err = &net.DNSError{IsTemporary: true, Err: "server failure"}
	resErr, err := verifier.CheckDomain(ctx, directDom)
	if err != nil {
		t.Fatal(err)
	}
	if resErr.ConsecutiveFailures != 0 {
		t.Fatalf("transient error should not increase failures: %+v", resErr)
	}

	// 4. Hard mismatch on active domain -> 2 consecutive failures suspends domain
	fakeRes.err = nil
	fakeRes.mxRecords["direct.com"] = []*net.MX{
		{Host: "wrong.mail.com.", Pref: 10},
	}
	_ = repo.UpdateTempDomainSettings(ctx, directDom.ID, ports.TempDomainPatch{Status: stringPtr("active")})
	directDom.Status = "active"
	directDom.ConsecutiveFailures = 0
	// First mismatch
	res1, _ := verifier.CheckDomain(ctx, directDom)
	if res1.ConsecutiveFailures != 1 || res1.Status != "active" {
		t.Fatalf("first failure expected: %+v", res1)
	}
	// Set status to active to test suspension
	_ = repo.UpdateTempDomainSettings(ctx, directDom.ID, ports.TempDomainPatch{Status: stringPtr("active")})
	directDom.Status = "active"
	directDom.ConsecutiveFailures = 1
	res2, _ := verifier.CheckDomain(ctx, directDom)
	if res2.ConsecutiveFailures != 2 || res2.Status != "suspended" {
		t.Fatalf("second failure should suspend active domain: %+v", res2)
	}
}

func TestDNSWizardGeneration(t *testing.T) {
	_, _, svc, _ := setupTestServices(t)

	domDirect := domain.TempDomain{
		Domain:     "example.com",
		BaseDomain: "example.com",
		Kind:       "wildcard",
		Ingress:    "direct",
	}
	svc.cfg.DefaultMXHost = "mail.nexusmail.org"
	svc.cfg.ServerIPs = []string{"198.51.100.1"}

	// A configured MX host needs only the two MX records (§6.5); the host resolves
	// on its own, outside the user's zone.
	cfgDirect := svc.GenerateDNSConfig(domDirect, "https://nexusmail.org", "secret")
	if len(cfgDirect.Records) != 2 || cfgDirect.Records[0].Content != "mail.nexusmail.org" || cfgDirect.Records[1].Name != "*" {
		t.Fatalf("expected MX @ and MX * to mail.nexusmail.org for direct wildcard, got %+v", cfgDirect.Records)
	}

	// Without one, the user creates mail.<base> and points it at the server.
	svc.cfg.DefaultMXHost = ""
	cfgOwn := svc.GenerateDNSConfig(domDirect, "https://nexusmail.org", "secret")
	if len(cfgOwn.Records) != 3 || cfgOwn.Records[2].Type != "A" || cfgOwn.Records[2].Name != "mail" || cfgOwn.Records[2].Content != "198.51.100.1" {
		t.Fatalf("expected MX @, MX * and A mail -> 198.51.100.1, got %+v", cfgOwn.Records)
	}

	domCF := domain.TempDomain{
		Domain:     "cf.org",
		BaseDomain: "cf.org",
		Kind:       "exact",
		Ingress:    "cloudflare",
	}
	cfgCF := svc.GenerateDNSConfig(domCF, "https://nexusmail.org", "secret")
	if len(cfgCF.Records) != 3 || cfgCF.CFWorkerSnippet == "" {
		t.Fatalf("expected CF records and worker snippet, got %+v", cfgCF)
	}
}

// TestDomainVerifierRecordsHardDNSFailures covers the failure branch, which returned
// its verdict without storing it. An active domain whose MX stopped resolving —
// NXDOMAIN, the lapsed-registration case §5.4 counts — therefore never reached
// "suspended": every pass started again from the stored zero failures, and inbound
// mail kept being accepted for a domain that no longer routes to this server.
func TestDomainVerifierRecordsHardDNSFailures(t *testing.T) {
	repo, _, _, pub := setupTestServices(t)
	ctx := context.Background()
	dom := domain.TempDomain{Domain: "lapsed.example", BaseDomain: "lapsed.example", Kind: "exact", Ingress: "direct", Status: "active"}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}
	res := &fakeResolver{err: &net.DNSError{Err: "no such host", Name: "lapsed.example", IsNotFound: true}}
	verifier := NewDomainVerifier(repo, repo, pub, res, VerifierConfig{MXHost: "mx.example"})
	for pass := 1; pass <= 2; pass++ {
		stored, err := repo.GetTempDomain(ctx, dom.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifier.CheckDomain(ctx, stored); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	stored, err := repo.GetTempDomain(ctx, dom.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "suspended" || stored.ConsecutiveFailures != 2 {
		t.Fatalf("after two NXDOMAIN checks the domain is %q with %d failures, want suspended with 2", stored.Status, stored.ConsecutiveFailures)
	}
	if stored.LastError == nil || stored.LastCheckedAt == nil || stored.NextCheckAt == nil {
		t.Fatalf("the failed check left no trace: last_error=%v last_checked_at=%v next_check_at=%v", stored.LastError, stored.LastCheckedAt, stored.NextCheckAt)
	}
	if pub.countType("TEMP_DOMAIN_UPDATED") == 0 {
		t.Error("the suspension was not announced")
	}

	// A transient failure is recorded too, but is not a strike.
	fresh := domain.TempDomain{Domain: "flaky.example", BaseDomain: "flaky.example", Kind: "exact", Ingress: "direct", Status: "active"}
	if err := repo.CreateTempDomain(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	res.err = &net.DNSError{Err: "server misbehaving", Name: "flaky.example", IsTemporary: true}
	if _, err := verifier.CheckDomain(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	flaky, err := repo.GetTempDomain(ctx, fresh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if flaky.Status != "active" || flaky.ConsecutiveFailures != 0 || flaky.LastError == nil {
		t.Fatalf("after a SERVFAIL the domain is %q with %d failures and last_error %v, want active, 0 and set", flaky.Status, flaky.ConsecutiveFailures, flaky.LastError)
	}
}

// TestDomainVerifierNeverOverridesADisable covers a check that was already running
// when the user disabled the domain. The check decided from the row it had read and
// wrote its status back unconditionally, so the domain came back "active" and took
// mail again. Only the user moves a domain into or out of "disabled".
func TestDomainVerifierNeverOverridesADisable(t *testing.T) {
	repo, _, _, pub := setupTestServices(t)
	ctx := context.Background()
	dom := domain.TempDomain{Domain: "toggled.example", BaseDomain: "toggled.example", Kind: "exact", Ingress: "direct", Status: "pending"}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}
	res := &fakeResolver{mxRecords: map[string][]*net.MX{"toggled.example": {{Host: "mx.example.", Pref: 10}}}}
	verifier := NewDomainVerifier(repo, repo, pub, res, VerifierConfig{MXHost: "mx.example"})

	snapshot, err := repo.GetTempDomain(ctx, dom.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateTempDomainSettings(ctx, dom.ID, ports.TempDomainPatch{Status: stringPtr("disabled")}); err != nil {
		t.Fatal(err)
	}
	got, err := verifier.CheckDomain(ctx, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := repo.GetTempDomain(ctx, dom.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "disabled" || got.Status != "disabled" {
		t.Fatalf("a check that raced a disable left the domain %q (reported %q), want disabled", stored.Status, got.Status)
	}
	if !stored.SupportsSingle {
		t.Error("the check's findings were dropped along with its status")
	}

	// The reverse race: the check read "disabled", the user enabled the domain
	// before it wrote. The enable stands.
	disabled, err := repo.GetTempDomain(ctx, dom.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateTempDomainSettings(ctx, dom.ID, ports.TempDomainPatch{Status: stringPtr("pending")}); err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.CheckDomain(ctx, disabled); err != nil {
		t.Fatal(err)
	}
	if stored, err = repo.GetTempDomain(ctx, dom.ID); err != nil {
		t.Fatal(err)
	}
	if stored.Status == "disabled" {
		t.Fatal("a check that read the domain disabled undid the user's enable")
	}
}

// TestDNSWizardRecordsPassVerification holds the wizard and the verifier to one
// standard: publishing exactly the records the wizard prints must verify. With a
// configured MX host the wizard also printed A/AAAA records named after that host,
// which inside the user's zone describe a name nobody routes to; §6.5 adds address
// records only when no MX host is configured and mail.<base> has to be created.
func TestDNSWizardRecordsPassVerification(t *testing.T) {
	repo, _, svc, pub := setupTestServices(t)
	ctx := context.Background()
	for _, testCase := range []struct {
		name, base, mxHost string
		serverIPs          []string
		wantA              bool
	}{
		{name: "configured MX host", base: "hosted.example", mxHost: "mx.gateway.test", serverIPs: []string{"192.0.2.10"}},
		{name: "server IPs only", base: "selfhosted.example", serverIPs: []string{"192.0.2.10"}, wantA: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			svc.cfg.DefaultMXHost, svc.cfg.ServerIPs = testCase.mxHost, testCase.serverIPs
			dom := domain.TempDomain{Domain: testCase.base, BaseDomain: testCase.base, Kind: "exact", Ingress: "direct", Status: "pending"}
			if err := repo.CreateTempDomain(ctx, &dom); err != nil {
				t.Fatal(err)
			}
			mx := map[string][]string{}
			a := map[string][]string{}
			if testCase.mxHost != "" {
				a[testCase.mxHost] = testCase.serverIPs
			}
			sawA := false
			for _, record := range svc.GenerateDNSConfig(dom, "https://nexusmail.test", "secret").Records {
				name := testCase.base
				if record.Name != "@" {
					name = record.Name + "." + testCase.base
				}
				switch record.Type {
				case "MX":
					mx[name] = append(mx[name], record.Content)
				case "A":
					sawA = true
					a[name] = append(a[name], record.Content)
				}
			}
			if sawA != testCase.wantA {
				t.Fatalf("wizard printed A records = %v, want %v", sawA, testCase.wantA)
			}
			verifier := NewDomainVerifier(repo, repo, pub, NewResolver(serveDNS(t, mx, a)), VerifierConfig{MXHost: testCase.mxHost, ServerIPs: testCase.serverIPs})
			res, err := verifier.CheckDomain(ctx, dom)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != "active" || !res.SupportsSingle {
				t.Fatalf("the wizard's own records did not verify: %+v (zone mx=%v a=%v)", res, mx, a)
			}
		})
	}
}

// TestNewResolverQueriesTheConfiguredServer is NEXUSMAIL_DNS_RESOLVER, which was read
// into the config and then never used: verification always went to the system
// resolver, so the split or cached DNS inside a container the setting exists to
// bypass decided whether a domain verified.
func TestNewResolverQueriesTheConfiguredServer(t *testing.T) {
	if NewResolver("") != nil {
		t.Fatal("an empty setting must leave the system resolver in charge")
	}
	resolver := NewResolver(serveDNS(t, map[string][]string{"routed.example": {"mx.gateway.test"}}, nil))
	if resolver == nil {
		t.Fatal("a configured server came back as the system resolver")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mxs, err := resolver.LookupMX(ctx, "routed.example")
	if err != nil {
		t.Fatalf("lookup through the configured server: %v", err)
	}
	if len(mxs) != 1 || mxs[0].Host != "mx.gateway.test." {
		t.Fatalf("the configured server's answer was not used: %+v", mxs)
	}
}
