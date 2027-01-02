package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"nexusmail/internal/config"
	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/platform/panicinfo"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider/oauth"
	"nexusmail/internal/realtime"
	accountservice "nexusmail/internal/service/account"
	apitokenservice "nexusmail/internal/service/apitoken"
	"nexusmail/internal/service/backup"
	devicepairservice "nexusmail/internal/service/devicepair"
	"nexusmail/internal/service/diagnostics"
	draftservice "nexusmail/internal/service/draft"
	messageservice "nexusmail/internal/service/message"
	oauthclientservice "nexusmail/internal/service/oauthclient"
	pushnotifyservice "nexusmail/internal/service/pushnotify"
	sessionservice "nexusmail/internal/service/session"
	"nexusmail/internal/service/signincode"
	"nexusmail/internal/service/tempmail"
	"nexusmail/internal/transport/gatewayv2"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

type Hub interface {
	Serve(context.Context, *websocket.Conn)
}

// Syncer is the slice of the IMAP supervisor the transport drives. Declared here
// rather than taking *imap.Supervisor so a handler test does not have to stand up
// something that dials a real mail server.
type Syncer interface {
	StartAccount(context.Context, domain.Account)
	// CheckLogin signs in once with the credential the account carries, without storing or starting anything.
	CheckLogin(context.Context, domain.Account) error
	RequestMailbox(context.Context, int64) error
	FetchBody(context.Context, int64) error
	FetchAttachment(context.Context, int64, int64) (domain.BlobObject, domain.Attachment, error)
	// FetchRaw reads a message's source from the provider again.
	FetchRaw(context.Context, int64) (domain.BlobObject, error)
	StopAccount(int64)
}

// Sender queues a draft for delivery. Queue only writes the outbox row and wakes
// the worker, so nothing here reaches SMTP synchronously.
type Sender interface {
	// The second number is the revision of the draft the user saw, 0 when the request does not say.
	Queue(context.Context, int64, int64) error
}

type GatewayDeps struct {
	TempService  *tempmail.Service
	InboundPipe  *tempmail.InboundPipe
	DomainRepo   ports.TempDomainRepo
	MessageRepo  ports.TempMessageRepo
	PolicyRepo   ports.MailPolicyRepo
	ShareRepo    ports.PublicShareRepo
	ShareService *tempmail.ShareService
	Verifier     *tempmail.DomainVerifier
	LogRepo      ports.GatewayLogRepo
	Box          *cryptobox.Box
	DevicePair   *devicepairservice.Service
	// Push and APITokens are the self-hosted server's new-mail notifications and personal API tokens.
	// Nil leaves their settings endpoints answering 404 and refuses every token.
	Push      *pushnotifyservice.Service
	APITokens *apitokenservice.Service
	// SignInCode is the second step of signing in to the web page. Nil leaves it at the API key.
	SignInCode *signincode.Service
	// Backup writes the accounts and settings into a sealed file and restores one. Nil answers 404.
	Backup *backup.Service
	// Diagnostics writes the report for when something does not work. Nil answers 404.
	Diagnostics *diagnostics.Service
	// Ingress is the signed v2 ingress receiver. It is nil unless the operator has
	// configured an inbound secret, which is what keeps an unconfigured deployment
	// from exposing an unauthenticated delivery endpoint.
	Ingress *gatewayv2.Receiver
	// TenantStore is the owner-scoped gateway store the v2 data plane serves from.
	// Nil leaves the v2 surface unmounted rather than mounted-and-failing.
	TenantStore ports.GatewayTenantStore
	// Events is the owner-scoped hub the v2 event stream subscribes to.
	Events *realtime.OwnedHub
	// EnforceReadLease reports whether the official DEC-22 offline window applies to
	// this deployment. The composition root decides it from the deployment mode, so a
	// self-hosted node cannot be talked into enforcing (or skipping) it by a request.
	EnforceReadLease bool
	// CapacityMessages and CapacityBytes are the aggregate receiving ceilings a mailbox
	// create is gated on (§9.1). Zero means unlimited, which is the embedded instance's
	// default: it is the owner's own machine.
	CapacityMessages int
	CapacityBytes    int64
	// CommonAssets are the shared web assets (the embedded React bundle). A
	// WebSocket-backed v2 surface needs the same login flow the v1 UI uses, so the
	// owner is derived from the existing session rather than a second identity system.
	SessionOwner SessionOwnerResolver
}

// SessionOwnerResolver is the gateway v2 principal source: it maps an authenticated
// request to the owner the tenant store is scoped by, and to the policy snapshot that
// request is authorized against. It is declared here as the concrete interface the
// server passes through rather than duplicating the gateway package's type, so this
// package does not need to import it just for a signature.
type SessionOwnerResolver = gatewayv2.PrincipalSource

type Server struct {
	cfg            config.Config
	repo           ports.Repository
	blobs          ports.BlobStore
	accounts       *accountservice.Service
	messages       *messageservice.Service
	drafts         *draftservice.Service
	sessions       *sessionservice.Service
	oauth          *oauth.Manager
	oauthClients   *oauthclientservice.Service
	sync           Syncer
	sender         Sender
	hub            Hub
	gateway        GatewayDeps
	gatewayIngress *gatewayv2.Receiver
	appCtx         context.Context
	router         *gin.Engine
	rateMu         sync.Mutex
	rate           map[string][]time.Time
	rateSwept      time.Time
}

func New(cfg config.Config, repo ports.Repository, blobs ports.BlobStore, accounts *accountservice.Service, messages *messageservice.Service, drafts *draftservice.Service, sessions *sessionservice.Service, oauthManager *oauth.Manager, oauthClients *oauthclientservice.Service, syncer Syncer, sender Sender, hub Hub, appCtx context.Context, gateway ...GatewayDeps) *Server {
	var gw GatewayDeps
	if len(gateway) > 0 {
		gw = gateway[0]
	}
	s := &Server{cfg: cfg, repo: repo, blobs: blobs, accounts: accounts, messages: messages, drafts: drafts, sessions: sessions, oauth: oauthManager, oauthClients: oauthClients, sync: syncer, sender: sender, hub: hub, gateway: gw, gatewayIngress: gw.Ingress, appCtx: appCtx, rate: make(map[string][]time.Time)}
	s.router = s.routes()
	return s
}

func (s *Server) Handler() http.Handler { return s.router }

func (s *Server) routes() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	// Gin trusts every proxy by default, which makes ClientIP() report whatever
	// X-Forwarded-For says. The login throttle is keyed on that address, so an
	// attacker could get a fresh bucket per request just by varying the header —
	// and grow the bucket map without bound while doing it. Only addresses the
	// deployment actually declares are trusted.
	//
	// A rejection here is not recoverable and must not be downgraded. Gin keeps no
	// trusted CIDR at all when the list fails to parse, so ClientIP() falls back to
	// the peer address — the reverse proxy itself — and every client in the
	// deployment shares one throttle bucket, which five anonymous requests can spend
	// to lock the real user out. config.Load already validates the same list with
	// gin's own parse rules, so reaching this panic means the two disagree: a build
	// problem, not an operator one.
	if err := router.SetTrustedProxies(s.cfg.TrustedProxies); err != nil {
		panic(fmt.Sprintf("trusted proxies passed config validation but gin rejected them: %v", err))
	}
	// gin.Recovery writes its panic report to gin.DefaultErrorWriter, and its dump
	// masks only Authorization: the broken-pipe branch would print the session
	// cookie, X-API-Key and X-CSRF-Token in the clear, outside the slog handler.
	// The nil writer removes that path entirely and recoveredPanic logs the panic
	// through slog with the request identity only.
	router.Use(gin.RecoveryWithWriter(nil, recoveredPanic), requestID(), s.securityHeaders(), cacheHeaders())
	router.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	router.GET("/readyz", s.ready)
	api := router.Group("/api/v1")
	// The login throttle lives inside createSession rather than in front of it: only
	// a failed attempt may be counted, and that is not known until the key is checked.
	api.POST("/auth/session", s.createSession)
	api.GET("/oauth/:provider/callback", s.oauthCallback)
	protected := api.Group("")
	protected.Use(s.authenticate())
	protected.DELETE("/auth/session", s.deleteSession)
	protected.GET("/auth/sign-in-code", s.getSignInCode)
	protected.POST("/auth/sign-in-code/setup", s.beginSignInCode)
	protected.POST("/auth/sign-in-code", s.enableSignInCode)
	protected.DELETE("/auth/sign-in-code", s.disableSignInCode)
	protected.POST("/accounts", s.createAccount)
	protected.GET("/accounts", s.listAccounts)
	protected.GET("/accounts/:id/mailboxes", s.listMailboxes)
	protected.POST("/accounts/:id/credential", s.renewAccount)
	protected.DELETE("/accounts/:id", s.deleteAccount)
	protected.GET("/oauth/clients", s.listOAuthClients)
	protected.PUT("/oauth/clients/:provider", s.putOAuthClient)
	protected.DELETE("/oauth/clients/:provider", s.deleteOAuthClient)
	protected.POST("/oauth/:provider/authorize", s.startOAuth)
	protected.POST("/oauth/:provider/code", s.completeOAuth)
	protected.GET("/messages", s.listMessages)
	protected.POST("/messages/mark-read", s.markMessagesRead)
	protected.GET("/messages/:id", s.getMessage)
	protected.PATCH("/messages/:id", s.patchMessage)
	protected.POST("/messages/batch", s.patchMessages)
	protected.GET("/messages/:id/raw", s.downloadMessageRaw)
	protected.GET("/translate/disclosure", s.getTranslateDisclosure)
	protected.POST("/messages/:id/translate", s.translateMessage)
	protected.GET("/messages/:id/calendar", s.messageCalendar)
	protected.GET("/messages/:id/attachments/:attachment_id", s.downloadAttachment)
	protected.GET("/drafts", s.listDrafts)
	protected.POST("/drafts", s.createDraft)
	protected.GET("/drafts/:id", s.getDraft)
	protected.PATCH("/drafts/:id", s.updateDraft)
	protected.DELETE("/drafts/:id", s.deleteDraft)
	protected.POST("/drafts/:id/attachments", s.addDraftAttachment)
	protected.DELETE("/drafts/:id/attachments/:attachment_id", s.deleteDraftAttachment)
	protected.POST("/drafts/:id/send", s.sendDraft)
	protected.POST("/drafts/:id/retry", s.sendDraft)
	protected.GET("/ws", s.websocket)
	protected.GET("/push-targets", s.listPushTargets)
	protected.POST("/push-targets", s.createPushTarget)
	protected.PATCH("/push-targets/:id", s.patchPushTarget)
	protected.DELETE("/push-targets/:id", s.deletePushTarget)
	protected.POST("/push-targets/:id/test", s.testPushTarget)
	protected.GET("/api-tokens", s.listAPITokens)
	protected.POST("/api-tokens", s.createAPIToken)
	protected.GET("/api-tokens/self", s.apiTokenSelf)
	protected.DELETE("/api-tokens/:id", s.deleteAPIToken)
	protected.GET("/diagnostics", s.diagnostics)
	protected.GET("/backup", s.backupSummary)
	protected.POST("/backup", s.createBackup)
	protected.POST("/backup/preview", s.previewBackup)
	protected.POST("/backup/restore", s.restoreBackup)
	// The v2 ingress carries its own signature authentication, so it is mounted
	// outside the session-protected group on purpose: the caller is a service, not
	// a user, and it must not be able to present a user session.
	// The v2 ingress carries its own signature authentication, so it is mounted outside
	// the session-protected group: the caller is a service, not a user, and it must not
	// present a user session. The handler is shared with the standalone gateway binary
	// so the two cannot drift on header handling.
	//
	// The guard bounds concurrent body reads, and refuses nothing for its source address when the
	// request authenticated from its headers (see gatewayv2.IngressGuard). It replaced a per-address
	// request budget, which the Worker's shared egress addresses spent on ordinary mail: anyone could
	// mail a catch-all domain enough times to make real deliveries 429.
	router.POST(gatewayv2.CanonicalPath,
		gatewayv2.IngressHandler(s.gatewayIngress, gatewayv2.NewIngressGuard(gatewayv2.IngressGuardConfig{})))

	inboundGroup := router.Group("/api/v1/inbound")
	// The v1 inbound reads the body before its HMAC can be checked, so it needs the same bound on
	// what an unsigned caller can make the process buffer. It cannot tell its own sender from anyone
	// else before the read, so it bounds concurrency only and never refuses a source.
	inboundGroup.Use(gatewayv2.NewIngressGuard(gatewayv2.IngressGuardConfig{}).Middleware(), s.inboundAuth())
	inboundGroup.POST("/webhook", s.inboundWebhook)
	inboundGroup.POST("/deliver", s.inboundDeliver)

	gwGroup := protected.Group("/gateway")
	gwGroup.GET("/config", s.getGatewayConfig)
	gwGroup.GET("/mailboxes", s.listGatewayMailboxes)
	gwGroup.POST("/mailboxes", s.createGatewayMailbox)
	gwGroup.GET("/mailboxes/:id", s.getGatewayMailbox)
	gwGroup.PATCH("/mailboxes/:id", s.patchGatewayMailbox)
	gwGroup.DELETE("/mailboxes/:id", s.deleteGatewayMailbox)
	gwGroup.POST("/mailboxes/:id/extend", s.extendGatewayMailbox)
	gwGroup.GET("/messages", s.listGatewayMessages)
	gwGroup.GET("/messages/:id", s.getGatewayMessage)
	gwGroup.PATCH("/messages/:id", s.patchGatewayMessage)
	gwGroup.DELETE("/messages/:id", s.deleteGatewayMessage)
	gwGroup.GET("/messages/:id/raw", s.downloadGatewayMessageRaw)
	gwGroup.GET("/messages/:id/attachments/:index", s.downloadGatewayAttachment)
	gwGroup.GET("/domains", s.listGatewayDomains)
	gwGroup.POST("/domains", s.createGatewayDomain)
	gwGroup.PATCH("/domains/:id", s.patchGatewayDomain)
	gwGroup.DELETE("/domains/:id", s.deleteGatewayDomain)
	gwGroup.POST("/domains/:id/check", s.checkGatewayDomain)
	gwGroup.GET("/domains/:id/dns", s.dnsGatewayDomain)
	gwGroup.GET("/policies", s.listGatewayPolicies)
	gwGroup.POST("/policies", s.createGatewayPolicy)
	gwGroup.GET("/policies/:id", s.getGatewayPolicy)
	gwGroup.PATCH("/policies/:id", s.patchGatewayPolicy)
	gwGroup.DELETE("/policies/:id", s.deleteGatewayPolicy)
	gwGroup.POST("/policies/reorder", s.reorderGatewayPolicies)
	gwGroup.POST("/policies/:id/test", s.testGatewayPolicy)
	gwGroup.GET("/shares", s.listGatewayShares)
	gwGroup.POST("/shares", s.createGatewayShare)
	gwGroup.PATCH("/shares/:id", s.patchGatewayShare)
	gwGroup.DELETE("/shares/:id", s.deleteGatewayShare)
	gwGroup.POST("/shares/:id/rotate", s.rotateGatewayShare)
	gwGroup.GET("/logs", s.listGatewayLogs)

	// Device pairing (§7.2) lives at its own /api/device/v1 prefix per the
	// device-sync contract. Owner operations reuse authenticate(); redeem is
	// public because the pairing client has no credential yet.
	deviceOwner := router.Group("/api/device/v1")
	deviceOwner.Use(s.authenticate())
	deviceOwner.POST("/pair/invites", s.createDeviceInvite)
	deviceOwner.DELETE("/pair/invites/:id", s.revokeDeviceInvite)
	deviceOwner.GET("/devices", s.listPairedDevices)
	deviceOwner.DELETE("/devices/:id", s.revokePairedDevice)
	router.POST("/api/device/v1/pair/redeem", s.redeemDevicePairing)

	pubShares := router.Group("/api/v1/public/shares")
	pubShares.Use(s.publicShareHeaders(), s.publicShareRateLimit())
	pubShares.GET("/:token", s.getPublicShare)
	pubShares.GET("/:token/messages", s.listPublicShareMessages)
	pubShares.GET("/:token/messages/:id", s.getPublicShareMessage)
	pubShares.GET("/:token/messages/:id/attachments/:index", s.downloadPublicShareAttachment)

	router.GET("/s/:token", s.publicShareHeaders(), s.servePublicShareSPA)

	// The v2 data plane is mounted only when a tenant store is wired. It sits behind
	// the same authenticate() middleware as the v1 API: the principal source maps an
	// authenticated request to an owner, and mounting it unauthenticated would let
	// every request resolve as the local owner.
	if s.gateway.TenantStore != nil && s.gateway.SessionOwner != nil {
		authenticated := router.Group("")
		authenticated.Use(s.authenticate(), s.endSocketWithSession(wsSessionCheckInterval))
		gatewayv2.Mount(authenticated, gatewayv2.RouterDeps{
			Tenants:          s.gateway.TenantStore,
			Service:          s.gateway.TempService,
			DomainRepo:       s.gateway.DomainRepo,
			Blobs:            s.blobs,
			Principal:        s.gateway.SessionOwner,
			EnforceReadLease: s.gateway.EnforceReadLease,
			CapacityMessages: s.gateway.CapacityMessages,
			CapacityBytes:    s.gateway.CapacityBytes,
			Events:           s.gateway.Events,
		})
	}

	s.mountSPA(router)
	return router
}

// wsSessionCheckInterval is how often an established websocket re-checks that the
// session which opened it still exists. The upgrade authenticates once and the hub
// then streams NEW_EMAIL and MESSAGE_UPDATED — otp_code included — for as long as
// the socket lives, so without a re-check a logout or an expired idle TTL leaves a
// stolen cookie receiving mail indefinitely. 30s bounds that window without
// touching the session table on every event.
const wsSessionCheckInterval = 30 * time.Second

func (s *Server) websocket(c *gin.Context) {
	conn, err := websocket.Accept(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	// An X-API-Key caller has no session row to revoke: the key is checked on every
	// request and outliving a session is meaningless for it. A cookie-authenticated
	// socket is the one that has to die with its session.
	if c.GetString("auth_method") == "session" {
		if token, cookieErr := c.Cookie(sessionservice.CookieName); cookieErr == nil {
			go s.watchSession(ctx, cancel, token, wsSessionCheckInterval)
		}
	}
	s.hub.Serve(ctx, conn)
}

// endSocketWithSession gives the v2 event socket the same bound as the v1 one: the gateway router serves it on the
// request's context, and a cookie-authenticated socket kept streaming after logout or expiry (2026-12-01 R28).
func (s *Server) endSocketWithSession(every time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		token, err := c.Cookie(sessionservice.CookieName)
		if err != nil || c.GetString("auth_method") != "session" || !c.IsWebsocket() {
			c.Next()
			return
		}
		ctx, cancel := context.WithCancel(c.Request.Context())
		defer cancel()
		go s.watchSession(ctx, cancel, token, every)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// watchSession cancels ctx once the session behind a websocket stops validating,
// which is what makes Serve return and close the connection. It selects on the same
// ctx the handler defers cancel on, so it cannot outlive the handler.
//
// The interval is a parameter so a test can observe a tick without waiting out the
// production cadence.
func (s *Server) watchSession(ctx context.Context, cancel context.CancelFunc, token string, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Alive, not Validate: the sliding variant would count this liveness check
			// as user activity and renew the idle deadline, so a socket held open by
			// script would refresh its own session forever — the exact case this
			// watcher exists to close. An error counts as a failure too; dropping the
			// socket makes the client reconnect and re-authenticate.
			if alive, err := s.sessions.Alive(ctx, token); err != nil || !alive {
				cancel()
				return
			}
		}
	}
}

// recoveredPanic reports a panic through the structured logger and answers with the
// standard error envelope. Only the request identity is logged: a dump would carry
// the session cookie, X-API-Key and X-CSRF-Token, and none of those belong in logs.
func recoveredPanic(c *gin.Context, recovered any) {
	slog.Error("request panicked",
		"request_id", c.GetString("request_id"),
		"method", c.Request.Method,
		"route", c.FullPath(),
		"panic", panicinfo.Kind(recovered),
		"stack", string(debug.Stack()))
	fail(c, http.StatusInternalServerError, "internal_error", "internal server error", nil)
	c.Abort()
}

func (s *Server) ready(c *gin.Context) {
	if err := s.repo.Ping(c.Request.Context()); err != nil {
		c.JSON(503, gin.H{"status": "not_ready"})
		return
	}
	c.JSON(200, gin.H{"status": "ready"})
}
