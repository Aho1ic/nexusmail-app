package tempmail

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// Resolver abstracts DNS lookups for testing.
type Resolver interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupIP(ctx context.Context, network, host string) ([]net.IP, error)
}

type defaultResolver struct {
	resolver *net.Resolver
}

func (r *defaultResolver) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	return r.resolver.LookupMX(ctx, name)
}

func (r *defaultResolver) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	return r.resolver.LookupIP(ctx, network, host)
}

type VerifierConfig struct {
	MXHost    string
	ServerIPs []string
}

type DomainVerifier struct {
	domainRepo ports.TempDomainRepo
	logRepo    ports.GatewayLogRepo
	pub        ports.Publisher
	resolver   Resolver
	cfg        VerifierConfig
}

func NewDomainVerifier(
	domainRepo ports.TempDomainRepo,
	logRepo ports.GatewayLogRepo,
	pub ports.Publisher,
	resolver Resolver,
	cfg VerifierConfig,
) *DomainVerifier {
	if resolver == nil {
		resolver = &defaultResolver{resolver: net.DefaultResolver}
	}
	return &DomainVerifier{
		domainRepo: domainRepo,
		logRepo:    logRepo,
		pub:        pub,
		resolver:   resolver,
		cfg:        cfg,
	}
}
func (v *DomainVerifier) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	v.CheckDue(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			v.CheckDue(ctx)
		}
	}
}

func (v *DomainVerifier) CheckDue(ctx context.Context) {
	now := time.Now().UnixMilli()
	due, err := v.domainRepo.DueTempDomains(ctx, now, 10)
	if err != nil {
		return
	}
	for _, dom := range due {
		_, _ = v.CheckDomain(ctx, dom)
	}
}

// CheckDomain verifies one domain's MX routing, stores the outcome and announces a
// status change. Every outcome is stored, failures included: a hard failure that
// was only returned never counted toward suspension, so a domain whose MX lapsed
// stayed active forever. The DNS lookups get their own deadline and the write does
// not, so a slow resolver cannot also cost the record of what it answered.
func (v *DomainVerifier) CheckDomain(ctx context.Context, dom domain.TempDomain) (ports.DomainCheckResult, error) {
	now := time.Now().UnixMilli()
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	res := v.evaluate(lookupCtx, dom, now)
	cancel()

	if err := v.domainRepo.RecordTempDomainCheck(ctx, dom.ID, res); err != nil {
		return res, err
	}
	// The stored status is the outcome: a user's disable or enable that landed
	// while the lookups ran wins over what this pass computed.
	if stored, err := v.domainRepo.GetTempDomain(ctx, dom.ID); err == nil {
		res.Status = stored.Status
	}
	if res.Status != dom.Status && v.pub != nil {
		v.pub.Publish(ports.Event{
			Type:       "TEMP_DOMAIN_UPDATED",
			OccurredAt: now,
			Data: map[string]any{
				"domain_id":         dom.ID,
				"status":            res.Status,
				"supports_single":   res.SupportsSingle,
				"supports_wildcard": res.SupportsWildcard,
			},
		})
	}
	return res, nil
}

// evaluate runs the lookups and decides the outcome without storing it.
//
// Per §5.4, a transient DNS failure — a timeout, SERVFAIL, or this pass running out
// of time — is not a strike; NXDOMAIN, no MX, and MX pointing elsewhere are.
func (v *DomainVerifier) evaluate(ctx context.Context, dom domain.TempDomain, now int64) ports.DomainCheckResult {
	mxs, err := v.resolver.LookupMX(ctx, dom.BaseDomain)
	if err != nil {
		var dnsErr *net.DNSError
		transient := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
		if errors.As(err, &dnsErr) {
			transient = transient || dnsErr.Temporary() || dnsErr.Timeout()
		}
		errMsg := err.Error()
		status, failures := dom.Status, dom.ConsecutiveFailures
		if !transient {
			status, failures = strike(dom)
		}
		return ports.DomainCheckResult{
			Status:              status,
			SupportsSingle:      dom.SupportsSingle,
			SupportsWildcard:    dom.SupportsWildcard,
			MXHostsJSON:         dom.MXHostsJSON,
			ConsecutiveFailures: failures,
			CheckedAt:           now,
			NextCheckAt:         nextCheckAt(status, now),
			LastError:           &errMsg,
		}
	}

	mxHostList := make([]string, 0, len(mxs))
	singleMatched := false
	for _, mx := range mxs {
		h := strings.TrimSuffix(strings.ToLower(mx.Host), ".")
		mxHostList = append(mxHostList, h)
		if v.routesHere(ctx, dom, h) {
			singleMatched = true
		}
	}
	mxJSON, _ := json.Marshal(mxHostList)

	// Check wildcard capability if requested or kind=wildcard
	wildcardMatched := false
	if dom.Kind == "wildcard" {
		randLabel := randomAlnum(8) + "." + randomAlnum(8)
		wildMXs, wildErr := v.resolver.LookupMX(ctx, randLabel+"."+dom.BaseDomain)
		if wildErr == nil {
			for _, mx := range wildMXs {
				if v.routesHere(ctx, dom, strings.TrimSuffix(strings.ToLower(mx.Host), ".")) {
					wildcardMatched = true
				}
			}
		}
	}

	status, failures := dom.Status, dom.ConsecutiveFailures
	if singleMatched {
		failures = 0
		if dom.Status != "disabled" {
			status = "active"
		}
	} else {
		status, failures = strike(dom)
	}
	return ports.DomainCheckResult{
		Status:              status,
		SupportsSingle:      singleMatched,
		SupportsWildcard:    wildcardMatched,
		MXHostsJSON:         string(mxJSON),
		ConsecutiveFailures: failures,
		CheckedAt:           now,
		NextCheckAt:         nextCheckAt(status, now),
		LastError:           nil,
	}
}

// routesHere reports whether an MX host delivers to this deployment: a Cloudflare
// route for cloudflare ingress; for direct ingress the configured MX host, or a host
// whose address is one of the configured server IPs. The single-address and the
// wildcard probe apply the same test, which is the one the DNS wizard writes records
// for.
func (v *DomainVerifier) routesHere(ctx context.Context, dom domain.TempDomain, host string) bool {
	if dom.Ingress == "cloudflare" {
		return strings.HasSuffix(host, ".mx.cloudflare.net")
	}
	if v.cfg.MXHost != "" && strings.EqualFold(host, strings.TrimSuffix(v.cfg.MXHost, ".")) {
		return true
	}
	if len(v.cfg.ServerIPs) == 0 {
		return false
	}
	ips, _ := v.resolver.LookupIP(ctx, "ip", host)
	for _, ip := range ips {
		for _, target := range v.cfg.ServerIPs {
			if parsed := net.ParseIP(target); parsed != nil && parsed.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// strike counts one hard failure against an active domain and suspends it at the
// second, which is the §5.4 transition. Other states keep their status: a pending
// domain simply has not matched yet.
func strike(dom domain.TempDomain) (string, int) {
	if dom.Status != "active" {
		return dom.Status, dom.ConsecutiveFailures
	}
	failures := dom.ConsecutiveFailures + 1
	if failures >= 2 {
		return "suspended", failures
	}
	return "active", failures
}

func nextCheckAt(status string, now int64) int64 {
	if status == "active" {
		return now + 6*3600*1000
	}
	return now + 30*1000
}
