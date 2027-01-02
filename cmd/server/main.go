package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"nexusmail/internal/config"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/platform/mailnet"
	"nexusmail/internal/ports"
	imapprovider "nexusmail/internal/provider/imap"
	"nexusmail/internal/provider/oauth"
	smtpprovider "nexusmail/internal/provider/smtp"
	"nexusmail/internal/realtime"
	"nexusmail/internal/repository/sqlite"
	accountservice "nexusmail/internal/service/account"
	"nexusmail/internal/service/apitoken"
	"nexusmail/internal/service/backup"
	"nexusmail/internal/service/devicepair"
	"nexusmail/internal/service/diagnostics"
	draftservice "nexusmail/internal/service/draft"
	messageservice "nexusmail/internal/service/message"
	oauthclientservice "nexusmail/internal/service/oauthclient"
	"nexusmail/internal/service/pushnotify"
	sendservice "nexusmail/internal/service/send"
	sessionservice "nexusmail/internal/service/session"
	"nexusmail/internal/service/signincode"
	"nexusmail/internal/service/tempmail"
	"nexusmail/internal/storage"
	"nexusmail/internal/transport/gatewayv2"
	httptransport "nexusmail/internal/transport/http"
	lmtptransport "nexusmail/internal/transport/lmtp"
	"nexusmail/internal/version"
)

func main() {
	// Signal handling is the process's own concern, so it lives here rather than in
	// run: that keeps run to assembly and lets a test drive the same shutdown path
	// by cancelling a context instead of raising a signal at the whole test binary.
	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 {
		os.Exit(command(rootCtx, os.Args[1:], os.Stdout))
	}
	if err := run(rootCtx); err != nil {
		slog.Error("nexusmail stopped", "error", err)
		os.Exit(1)
	}
}

func run(rootCtx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	mailDial, err := mailnet.NewDialer(cfg.MailProxyURL, 30*time.Second)
	if err != nil {
		return err
	}
	var imapOptions []imapprovider.Option
	var smtpOptions []smtpprovider.Option
	var oauthOptions []oauth.Option
	if cfg.MailProxyURL != "" {
		imapOptions = append(imapOptions, imapprovider.WithDialContext(mailDial))
		smtpOptions = append(smtpOptions, smtpprovider.WithDialContext(mailDial))
		transport := http.DefaultTransport.(*http.Transport).Clone()
		// This client uses exactly the mail proxy. Do not chain it through an
		// unrelated HTTP_PROXY or change transports used by webhook SSRF guards.
		transport.Proxy = nil
		transport.DialContext = mailDial
		defer transport.CloseIdleConnections()
		oauthOptions = append(oauthOptions, oauth.WithHTTPClient(&http.Client{Transport: transport, Timeout: 45 * time.Second}))
	}
	level := slog.LevelInfo
	if cfg.LogLevel == "debug" {
		level = slog.LevelDebug
	}
	// The recorder remembers the latest warnings for the diagnostics report.
	recorder := diagnostics.NewRecorder(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(slog.New(recorder))
	slog.Info("nexusmail starting", "version", version.Value)

	repo, err := sqlite.Open(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer repo.Close()
	box, err := cryptobox.New(cfg.MasterKey)
	if err != nil {
		return err
	}
	blobStore, err := storage.New(filepath.Join(cfg.DataDir, "blobs"), cfg.BlobCacheBytes, repo)
	if err != nil {
		return err
	}
	hub := realtime.New()
	// The v2 surface needs its own owner-scoped fan-out: the unscoped hub above serves the
	// single-user v1 socket, and it cannot be reused because a broadcast there would hand one
	// tenant's event to every socket.
	gatewayEvents := realtime.NewOwnedHub()
	accountSvc := accountservice.New(repo, box)
	oauthManager := oauth.New(cfg, oauthOptions...)
	// The account service and the OAuth manager would form a cycle if either took the
	// other at construction, so the manager is handed its credential store here.
	// Without it a rotated refresh token lives only in the manager's cache and the
	// next boot re-authorizes with a token the provider has already invalidated.
	oauthManager.SetCredentialStore(accountSvc)
	// The OAuth client credentials configured through the settings page live in the
	// database and are cached in memory: the manager resolves them on the IMAP
	// reconnect path, which has no context and must not perform a read. Loading
	// before the sync supervisor starts is what makes an account authorized against
	// a page-configured client reconnect on a cold boot.
	oauthClientSvc := oauthclientservice.New(repo, box, cfg)
	if err := oauthClientSvc.Load(rootCtx); err != nil {
		return err
	}
	oauthManager.SetClientStore(oauthClientSvc)
	// New inbox mail is also offered to the owner's own push services. Only the sync's events go
	// there, and the push service's Publish never blocks it.
	pushSvc := pushnotify.New(repo, box, cfg.PublicURL, cfg.PolicyAllowPrivateTargets)
	syncer := imapprovider.NewSupervisor(repo, blobStore, accountSvc, oauthManager, teePublisher{hub, pushSvc}, imapOptions...)
	messageSvc := messageservice.New(repo, syncer, hub)
	draftSvc := draftservice.New(repo, hub, syncer)
	sessionSvc := sessionservice.New(repo, cfg.APIKey, cfg.SessionIdleTTL, cfg.SessionMaxTTL)
	smtpClient := smtpprovider.New(45*time.Second, smtpOptions...)
	sender := sendservice.New(repo, blobStore, accountSvc, oauthManager, smtpClient, hub, cfg.MaxOutboundBytes, syncer)
	if err := syncer.Start(rootCtx); err != nil {
		return err
	}
	defer syncer.Stop()
	// Registered after syncer.Stop so it runs before it: defers are LIFO, and a
	// pending draft push must not fire into a supervisor that has already stopped.
	defer draftSvc.Close()
	// The workers are joined before the deferred repo.Close, so this defer is
	// registered after it: defers are LIFO. The SMTP client only uses ctx for the
	// dial and drives the rest of the conversation on socket deadlines, so a
	// cancelled context does not abort a delivery in flight — without the join its
	// CreateSentMessage and SetDraftDelivery writes would run against a closed
	// database.
	//
	// The join keeps the database open; it does not make workerCtx usable. A
	// cancelled context fails a write in database/sql before a connection is even
	// taken from the pool, so the send worker derives its own context for the
	// writes that record a delivery outcome (see postDeliveryWrite). Both halves
	// are needed: without either, a message the provider accepted is left in
	// 'sending' for RecoverSendingDrafts to downgrade to 'unknown' on the next
	// boot, and presented to the user as possibly undelivered.
	//
	// The workers get their own cancel rather than watching rootCtx, because a
	// listener that fails to bind returns from run with rootCtx still live, and Wait
	// would then block forever.
	workerCtx, stopWorkers := context.WithCancel(rootCtx)
	var workers sync.WaitGroup
	defer func() {
		stopWorkers()
		workers.Wait()
	}()
	// Run returns when workerCtx ends, after the notifications already being sent have recorded their outcome.
	workers.Add(1)
	go func() {
		defer workers.Done()
		pushSvc.Run(workerCtx)
	}()
	// TempMail Gateway: the temp mailbox service shares the hub, blob store and
	// credential services with the primary mailbox; the policy engine consumes an
	// in-process queue fed by the inbound pipeline. Cleaner ticks the expiry and
	// retention sweep; both workers join before the deferred repo.Close (LIFO).
	// The DNS wizard and the verifier read the same MX host and server addresses:
	// left out here, the wizard told users to publish records the verifier then
	// refused to match.
	tempSvc := tempmail.NewService(repo, repo, hub, tempmail.ServiceConfig{
		DefaultTTL:    cfg.TempMailDefaultTTL,
		ExtendStep:    cfg.TempMailExtendStep,
		MaxLifetime:   cfg.TempMailMaxLifetime,
		DefaultMXHost: cfg.GatewayMXHost,
		ServerIPs:     cfg.GatewayServerIPs,
	})
	instID := tempmail.InstanceID(cfg.MasterKey)
	forwarder := sendservice.NewForwarder(accountSvc, oauthManager, smtpClient, repo, cfg.MaxOutboundBytes)
	shareSvc := tempmail.NewShareService(repo, repo, repo, cfg.PublicURL)
	policyEngine := tempmail.NewPolicyEngine(repo, repo, repo, shareSvc, blobStore, forwarder, box, instID, cfg.PolicyAllowPrivateTargets)
	policyEngine.KeepRetries(repo, repo)
	verifier := tempmail.NewDomainVerifier(repo, repo, hub, tempmail.NewResolver(cfg.DNSResolver), tempmail.VerifierConfig{
		MXHost:    cfg.GatewayMXHost,
		ServerIPs: cfg.GatewayServerIPs,
	})
	inboundPipe := tempmail.NewInboundPipe(repo, repo, repo, repo, blobStore, hub, policyEngine.Enqueue, cfg.InboundMaxBytes, instID, cfg.TempMailDefaultTTL)
	tempCleaner := tempmail.NewCleaner(repo, repo, repo, repo, hub, 60*time.Second, cfg.TempMailRetention)
	// The unified gateway store has its own lifecycle: deadlines are enforced on the
	// read path, and this worker only makes the disk and the counters match by
	// transitioning expired mailboxes, purging content past the grace period and
	// releasing their capacity reservations.
	// Expiry announcements go to the owner-scoped hub the v2 data plane serves: the mailboxes
	// this worker expires live in the v2 id space, so announcing them on the v1 hub told v1
	// clients about ids they do not have and told v2 clients nothing.
	tempReclaimer := tempmail.NewTenantReclaimer(repo, hub, tempmail.ReclaimerConfig{OwnerEvents: gatewayEvents})

	// Secret webhook header values an older version left in plaintext actions_json
	// are sealed before the engine can read a policy. A failure stops startup: the
	// alternative is serving and backing up a database that still holds them.
	if moved, err := tempmail.MovePlaintextHeaderSecrets(rootCtx, repo, box); err != nil {
		return fmt.Errorf("seal webhook header secrets: %w", err)
	} else if moved > 0 {
		slog.Info("sealed plaintext webhook header secrets", "policies", moved)
	}
	policyEngine.Start(workerCtx)
	// The engine's own workers exit on workerCtx, so join them through the same
	// WaitGroup rather than a defer that would run before stopWorkers cancels the
	// context — otherwise Stop blocks forever on a listen failure (LIFO defers).
	workers.Add(6)
	go func() {
		defer workers.Done()
		sender.Start(workerCtx)
	}()
	go func() {
		defer workers.Done()
		maintenance(workerCtx, repo, blobStore, maintenanceInterval)
	}()
	go func() {
		defer workers.Done()
		tempCleaner.Run(workerCtx)
	}()
	go func() {
		defer workers.Done()
		tempReclaimer.Run(workerCtx, 60*time.Second)
	}()
	// The durable event outbox is drained here as well as in the standalone gateway. The
	// embedded instance accepts v2 deliveries into the same tenant store, so without this
	// worker an event committed by a crash that beat the in-process broadcast would never be
	// announced — the queue would simply grow while the UI showed nothing.
	if dispatcher, ok := any(repo).(ports.OutboxDispatcher); ok {
		outboxWorker := tempmail.NewOutboxDispatcherWorker(dispatcher, gatewayEvents, tempmail.OutboxConfig{
			Interval: 5 * time.Second,
			OnError:  func(err error) { slog.Error("outbox dispatch failed", "err", err) },
		})
		go func() {
			defer workers.Done()
			outboxWorker.Run(workerCtx)
		}()
		workers.Add(1)
	}
	go func() {
		defer workers.Done()
		verifier.Run(workerCtx)
	}()
	go func() {
		defer workers.Done()
		<-workerCtx.Done()
		policyEngine.Stop()
	}()

	// Optional embedded LMTP for direct-delivery ingress. Start binds and warns
	// itself when a non-loopback address is used without authentication; an empty
	// address stays dark.
	if cfg.LMTPAddr != "" {
		lmtpSrv := lmtptransport.New(cfg.LMTPAddr, inboundPipe)
		if err := lmtpSrv.Start(); err != nil {
			return err
		}
		defer lmtpSrv.Close()
	}

	// Device pairing shares the SQLite store and the crypto box; the service seals
	// the node identity key under the master key and issues scoped device tokens.
	devicePairSvc := devicepair.New(repo, box, cfg.PublicURL, instID)

	// The v2 ingress is mounted only when an inbound secret is configured: without
	// a key there is nothing to verify a signature against, and an endpoint that
	// accepted unsigned deliveries would be an open relay into every mailbox.
	var ingressReceiver *gatewayv2.Receiver
	if cfg.InboundSecret != "" {
		// The key id is configuration, not a constant: it must equal the Worker's
		// NEXUSMAIL_KEY_ID or every delivery is refused as an unknown key.
		keyStore, err := gatewayv2.NewStaticKeyStore(gatewayv2.SigningKey{
			KeyID:  cfg.InboundKeyID,
			Secret: []byte(cfg.InboundSecret),
		})
		if err != nil {
			return fmt.Errorf("configure gateway ingress key: %w", err)
		}
		ingressReceiver, err = gatewayv2.NewReceiver(
			gatewayv2.NewVerifier(keyStore, nil),
			repo,
			blobStore,
			// The owner-scoped hub, not the unscoped one: the receiver now supplies the owner
			// from the mailbox it committed, and an event addressed to the single embedded owner
			// reaches the v2 sockets (which subscribe as that owner). Publishing to the unscoped
			// hub would broadcast one owner's event to every socket, which is the leak the
			// owner-scoped hub exists to prevent.
			gatewayEvents,
			gatewayv2.ReceiverConfig{
				MaxBodyBytes: cfg.InboundMaxBytes,
				// Content dedup is enabled only when the dedicated secret is set. It
				// is never derived from the signing secret, so rotating the transport
				// key does not change the dedup key of an in-flight delivery.
				DedupSecret: []byte(cfg.InboundDedupSecret),
				// The receiver marks the durable event delivered after publishing it, so
				// the in-process broadcast and the outbox worker do not both announce the
				// same message.
				Outbox: outboxMark(repo),
			},
		)
		if err != nil {
			return fmt.Errorf("configure gateway ingress receiver: %w", err)
		}
	}

	// The embedded tenant store is the same SQLite database the v1 surface uses, so the
	// v2 read path and the v1 UI see one mailbox rather than two. The owner-scoped
	// tables are separate from temp_*; that is the storage split, not a second store.
	tempSvc.SetTenantStore(repo)
	gateway := httptransport.GatewayDeps{
		TempService:  tempSvc,
		InboundPipe:  inboundPipe,
		DomainRepo:   repo,
		MessageRepo:  repo,
		PolicyRepo:   repo,
		ShareRepo:    repo,
		ShareService: shareSvc,
		Verifier:     verifier,
		LogRepo:      repo,
		Box:          box,
		DevicePair:   devicePairSvc,
		Push:         pushSvc,
		APITokens:    apitoken.New(repo),
		Diagnostics:  diagnostics.New(cfg, repo, recorder),
		SignInCode:   signincode.New(repo, box, cfg.MasterKey),
		Backup:       backup.New(accountSvc, oauthClientSvc, pushSvc, repo, repo, box),
		Ingress:      ingressReceiver,
		TenantStore:  repo,
		Events:       gatewayEvents,
		SessionOwner: httptransport.NewEmbeddedPrincipalSource(tempSvc),
		// The embedded instance is not the official deployment: it does not impose the
		// DEC-22 60-second offline lease on its own mailboxes.
		EnforceReadLease: false,
	}
	api := httptransport.New(cfg, repo, blobStore, accountSvc, messageSvc, draftSvc, sessionSvc, oauthManager, oauthClientSvc, syncer, sender, hub, rootCtx, gateway)
	server := &http.Server{Addr: cfg.ListenAddr, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 60 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("nexusmail listening", "address", cfg.ListenAddr)
		if serveErr := server.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()
	select {
	case <-rootCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	case serveErr := <-errCh:
		return serveErr
	}
}

// teePublisher hands every event to each publisher in turn.
type teePublisher []ports.Publisher

func (t teePublisher) Publish(event ports.Event) {
	for _, publisher := range t {
		publisher.Publish(event)
	}
}

// outboxMark narrows the repository to the single method the ingress needs. It returns a
// nil interface when the backend cannot record delivery, which the receiver reads as "do
// not mark" — the same behaviour as before the outbox existed, rather than a nil panic in
// the accept path.
func outboxMark(repo *sqlite.Store) ports.OutboxMark {
	if mark, ok := any(repo).(ports.OutboxMark); ok {
		return mark
	}
	return nil
}

type maintRepo interface {
	DeleteExpiredSessions(context.Context, int64) error
}

// evictor is the blob maintenance surface, which is deliberately wider here than
// ports.BlobStore: ReclaimOrphans scans for unreferenced rows, and no HTTP handler
// should be able to reach a full-table sweep. The ticker is its only caller.
type evictor interface {
	Evict(context.Context) error
	ReclaimOrphans(context.Context) error
}

// maintenanceInterval is how often expired sessions are swept, the blob cache is
// trimmed and orphaned durable blobs are reclaimed. None is urgent: a session past
// its TTL is already rejected on use, the cache only has to stay under its ceiling
// over time, and an orphan costs disk rather than correctness.
const maintenanceInterval = 15 * time.Minute

// maintenance takes its interval as a parameter so a test can observe a tick
// without waiting out the production cadence.
func maintenance(ctx context.Context, repo maintRepo, blobs evictor, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = repo.DeleteExpiredSessions(ctx, time.Now().UnixMilli())
			_ = blobs.Evict(ctx)
			// Evict only ever considers durability='cache', so this is the sole
			// reclamation path for the durable tier: without it every attachment
			// ever uploaded to a draft stays on disk for the life of the deployment.
			_ = blobs.ReclaimOrphans(ctx)
		}
	}
}
