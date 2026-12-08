package gatewayv2

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/control/calllog"
)

// IngressGuard bounds what a caller who cannot sign can cost the ingress (§15.4: "入站签名失败 每来源/key
// 10/min 后升级拦截", and "IP 只作辅助信号").
//
// The legitimate sender is a Cloudflare Worker or an MTA, so its requests arrive from shared egress
// addresses — a Worker's with every other Worker's, and behind a proxy nobody declared, every request
// with the proxy's. A source address therefore cannot decide whether a delivery is refused. The first
// version of this guard blocked an address after ten signature failures, and anyone sharing the address
// could send ten unsigned requests a minute and keep the Worker locked out until its spooled mail
// expired.
//
// What decides instead is whether the request authenticated before its body was read. A sender that
// states the body's SHA-256 in X-Nexus-Content-SHA256 can be verified from its headers alone, because
// that digest is the last line of the signed canonical string (see Verifier.Precheck). Such a request is
// never refused for its source and may use every slot. A request that cannot be verified before the read
// — one without the digest, as older senders send it — is the only kind an unauthenticated caller can
// produce, so only it is refused once its source is over budget, and it may hold at most half of the
// slots, so a flood of unverifiable bodies cannot crowd out verifiable deliveries. Failures from such
// requests count against the source whether they surface before the read (401), during it (400, a body
// that never finished) or at its bound (413).
type IngressGuard struct {
	// slots bounds how many deliveries are being read and verified at once. A full guard answers 503 with
	// Retry-After, which a Worker or MTA treats as temporary, rather than queueing work in memory.
	slots chan struct{}
	// unverified bounds how many of those slots requests that did not authenticate before the read may
	// hold; each such request holds one of these as well as one of slots.
	unverified chan struct{}
	// maxFailures failures within window refuse a source's unverifiable requests until the window passes.
	maxFailures int
	window      time.Duration
	// maxTracked bounds the failure table, so random source addresses cannot grow it without limit.
	maxTracked int
	now        func() time.Time

	mu       sync.Mutex
	failures map[string]*failureWindow
}

// failureWindow is one source's recent failures.
type failureWindow struct {
	startedAt time.Time
	count     int
}

// IngressGuardConfig carries the guard's bounds. Zero values take the defaults below.
type IngressGuardConfig struct {
	MaxConcurrent int
	MaxFailures   int
	Window        time.Duration
	MaxTracked    int
	Now           func() time.Time
}

// Defaults: §15.4's ten signature failures per minute per source, and enough concurrent reads that
// a burst of legitimate deliveries is not refused while a flood stays bounded to MaxConcurrent ×
// the body bound in memory.
const (
	defaultIngressConcurrency = 16
	defaultIngressMaxFailures = 10
	defaultIngressWindow      = time.Minute
	defaultIngressMaxTracked  = 10_000
)

// NewIngressGuard builds a guard.
func NewIngressGuard(cfg IngressGuardConfig) *IngressGuard {
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultIngressConcurrency
	}
	if cfg.MaxFailures <= 0 {
		cfg.MaxFailures = defaultIngressMaxFailures
	}
	if cfg.Window <= 0 {
		cfg.Window = defaultIngressWindow
	}
	if cfg.MaxTracked <= 0 {
		cfg.MaxTracked = defaultIngressMaxTracked
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	unverified := cfg.MaxConcurrent / 2
	if unverified < 1 {
		unverified = 1
	}
	return &IngressGuard{
		slots:       make(chan struct{}, cfg.MaxConcurrent),
		unverified:  make(chan struct{}, unverified),
		maxFailures: cfg.MaxFailures,
		window:      cfg.Window,
		maxTracked:  cfg.MaxTracked,
		now:         cfg.Now,
		failures:    make(map[string]*failureWindow),
	}
}

// Middleware bounds the concurrency of an endpoint that cannot authenticate a request before reading
// its body (the v1 inbound webhook). It refuses nothing for its source: every request there is equally
// unverifiable until read, the legitimate sender included, so blocking a source after failures would
// let anyone who shares the sender's egress lock it out.
func (g *IngressGuard) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Nothing verifiable shares a guard used this way, so its requests may use every slot.
		release, ok := g.acquire(true)
		if !ok {
			busy(c)
			return
		}
		defer release()
		c.Next()
	}
}

// admit decides whether the ingress reads this request's body, after the header pre-check has said
// whether the request authenticated. On success the caller must call release once the delivery is done.
func (g *IngressGuard) admit(c *gin.Context, source string, authenticated bool) (release func(), ok bool) {
	if !authenticated {
		if wait, blocked := g.blocked(source); blocked {
			calllog.MarkRuleHit(c, "ingress_signature_failures")
			c.Header("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			fail(c, http.StatusTooManyRequests, "signature_failures_exceeded",
				"too many unverifiable deliveries from this source")
			return nil, false
		}
	}
	release, ok = g.acquire(authenticated)
	if !ok {
		busy(c)
		return nil, false
	}
	return release, true
}

// acquire takes a slot without waiting, and for a request that did not authenticate before its read,
// one of the unverified slots as well.
func (g *IngressGuard) acquire(authenticated bool) (func(), bool) {
	if !authenticated {
		select {
		case g.unverified <- struct{}{}:
		default:
			return nil, false
		}
	}
	select {
	case g.slots <- struct{}{}:
	default:
		if !authenticated {
			<-g.unverified
		}
		return nil, false
	}
	return func() {
		<-g.slots
		if !authenticated {
			<-g.unverified
		}
	}, true
}

func busy(c *gin.Context) {
	calllog.MarkRuleHit(c, "ingress_concurrency")
	c.Header("Retry-After", "1")
	fail(c, http.StatusServiceUnavailable, "ingress_busy", "the ingress is at capacity; retry shortly")
}

// blocked reports whether a source has used up its failure budget, and for how much longer.
func (g *IngressGuard) blocked(source string) (time.Duration, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.failures[source]
	if !ok {
		return 0, false
	}
	elapsed := g.now().Sub(entry.startedAt)
	if elapsed >= g.window {
		delete(g.failures, source)
		return 0, false
	}
	if entry.count < g.maxFailures {
		return 0, false
	}
	return g.window - elapsed, true
}

// recordFailure counts one failure for a source.
func (g *IngressGuard) recordFailure(source string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	entry, ok := g.failures[source]
	if !ok || now.Sub(entry.startedAt) >= g.window {
		if !ok && len(g.failures) >= g.maxTracked {
			g.pruneLocked(now)
			if len(g.failures) >= g.maxTracked {
				// Every tracked source is still inside its window. Dropping the new one is the bounded
				// choice, and the safe one: not counting costs a later refusal, never a refused delivery.
				return
			}
		}
		g.failures[source] = &failureWindow{startedAt: now, count: 1}
		return
	}
	entry.count++
}

// pruneLocked drops windows that have passed. The caller holds g.mu.
func (g *IngressGuard) pruneLocked(now time.Time) {
	for source, entry := range g.failures {
		if now.Sub(entry.startedAt) >= g.window {
			delete(g.failures, source)
		}
	}
}
