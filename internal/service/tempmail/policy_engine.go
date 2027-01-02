package tempmail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider/notify"
	"nexusmail/internal/service/send"
	"nexusmail/internal/storage"
)

type PolicyQueue interface {
	Enqueue(msg domain.TempMessage)
}

type PolicyAction struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"` // webhook | telegram | forward
	Config json.RawMessage `json:"config"`
}

type ForwardActionConfig struct {
	AccountID int64    `json:"account_id"`
	To        []string `json:"to"`
	Mode      string   `json:"mode"` // attach_original | inline_text
}

type TelegramActionConfig struct {
	ChatIDs          []int64 `json:"chat_ids"`
	Message          string  `json:"message"` // HTML template
	IncludeShareLink bool    `json:"include_share_link"`
}

// Narrow runner interfaces so the action paths are drivable in tests without
// network; the concrete senders and forwarder already satisfy them.
type webhookSender interface {
	Send(ctx context.Context, cfg notify.WebhookActionConfig, secret string) (int, error)
}

type telegramSender interface {
	SendMessage(ctx context.Context, botToken string, chatID int64, messageHTML string) error
}

type forwardRunner interface {
	Forward(ctx context.Context, input send.ForwardInput) error
}

// policyShutdownGrace is how long queued mail keeps being processed after the server was told to stop. The mail is
// stored and its sender has its answer, so nobody sends it again: what is not done now is never done. It stays well
// under the ten seconds docker stop allows by default.
const policyShutdownGrace = 5 * time.Second

type PolicyEngine struct {
	policyRepo    ports.MailPolicyRepo
	domainRepo    ports.TempDomainRepo
	logRepo       ports.GatewayLogRepo
	share         *ShareService
	blobStore     ports.BlobStore
	forwarder     forwardRunner
	webhook       webhookSender
	telegram      telegramSender
	box           *cryptobox.Box
	instanceID    string
	queue         chan domain.TempMessage
	globalBucket  *rateBucket
	policyBuckets map[int64]*rateBucket
	bucketMu      sync.Mutex
	wg            sync.WaitGroup
	// stopMu orders Enqueue against Stop, so no message lands in the queue after the last one was taken out.
	stopMu  sync.RWMutex
	stopped bool
	grace   time.Duration
	// retries and messages are set by KeepRetries; without them an action that failed is done with.
	retries  ports.PolicyRetryRepo
	messages ports.TempMessageRepo
}

func NewPolicyEngine(
	policyRepo ports.MailPolicyRepo,
	domainRepo ports.TempDomainRepo,
	logRepo ports.GatewayLogRepo,
	share *ShareService,
	blobStore ports.BlobStore,
	forwarder forwardRunner,
	box *cryptobox.Box,
	instanceID string,
	allowPrivateTargets bool,
) *PolicyEngine {
	pe := &PolicyEngine{
		policyRepo:    policyRepo,
		domainRepo:    domainRepo,
		logRepo:       logRepo,
		share:         share,
		blobStore:     blobStore,
		forwarder:     forwarder,
		webhook:       notify.NewWebhookSender(allowPrivateTargets),
		telegram:      notify.NewTelegramSender(),
		box:           box,
		instanceID:    instanceID,
		queue:         make(chan domain.TempMessage, 256),
		globalBucket:  &rateBucket{tokens: 120, lastRefill: time.Now()},
		policyBuckets: make(map[int64]*rateBucket),
		grace:         policyShutdownGrace,
	}
	return pe
}

func (pe *PolicyEngine) Start(ctx context.Context) {
	// The actions run on a context that outlives ctx by the grace period: the one under way when the server is told to
	// stop used to be cut off in the middle, and the queue behind it was never looked at again.
	work, cut := context.WithCancel(context.WithoutCancel(ctx))
	context.AfterFunc(ctx, func() { time.AfterFunc(pe.grace, cut) })
	for i := 0; i < 4; i++ {
		pe.wg.Add(1)
		go func() {
			defer pe.wg.Done()
			pe.worker(ctx, work)
		}()
	}
	if pe.retries != nil {
		pe.wg.Add(1)
		go func() {
			defer pe.wg.Done()
			pe.retryLoop(ctx, work)
		}()
	}
}

// Stop waits for the workers and records every message they had no time for.
func (pe *PolicyEngine) Stop() {
	pe.wg.Wait()
	pe.stopMu.Lock()
	pe.stopped = true
	pe.stopMu.Unlock()
	for {
		select {
		case msg := <-pe.queue:
			pe.logDropped(msg, "Server stopped before the policies ran for this message")
		default:
			return
		}
	}
}

func (pe *PolicyEngine) Enqueue(msg domain.TempMessage) {
	pe.stopMu.RLock()
	defer pe.stopMu.RUnlock()
	if pe.stopped {
		pe.logDropped(msg, "Server stopped before the policies ran for this message")
		return
	}
	select {
	case pe.queue <- msg:
	default:
		pe.logDropped(msg, "Policy evaluation queue full; message dropped")
	}
}

// logDropped records a message no policy was run for.
func (pe *PolicyEngine) logDropped(msg domain.TempMessage, why string) {
	if pe.logRepo == nil {
		return
	}
	_ = pe.logRepo.AppendGatewayLog(context.Background(), &domain.GatewayLog{
		Module:    "policy",
		Level:     "warn",
		Action:    "evaluate",
		Status:    "dropped",
		Target:    msg.Recipients,
		Message:   why,
		RefType:   stringPtr("message"),
		RefID:     &msg.ID,
		CreatedAt: time.Now().UnixMilli(),
	})
}

// worker runs the queue until ctx ends, then empties it for as long as work lasts.
func (pe *PolicyEngine) worker(ctx, work context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case msg := <-pe.queue:
			pe.processMessage(work, msg)
		}
	}
	for work.Err() == nil {
		select {
		case msg := <-pe.queue:
			pe.processMessage(work, msg)
		default:
			return
		}
	}
}

func (pe *PolicyEngine) processMessage(ctx context.Context, msg domain.TempMessage) {
	// L2: Instance loop check
	if msg.LoopDetected {
		_ = pe.appendLog(ctx, "skip", "loop_detected", msg.Recipients, "Loop detected, skipping policies", msg.ID)
		return
	}

	policies, err := pe.policyRepo.ListMailPolicies(ctx)
	if err != nil {
		slog.Error("list mail policies error", "err", err)
		_ = pe.appendLog(ctx, "evaluate", "failed", msg.Recipients, "the policies could not be read; none ran for this message", msg.ID)
		return
	}
	rawRFC822, getShareURL := pe.rawMessage(ctx, msg), pe.lazyShareURL(ctx, msg)

	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}

		var conditions []PolicyCondition
		// A malformed stored condition list must not degrade into match-all
		// (EvaluateConditions([]) is true): skip this policy, keep the chain.
		if err := json.Unmarshal([]byte(policy.ConditionsJSON), &conditions); err != nil {
			_ = pe.appendLog(ctx, "evaluate", "invalid", policy.Name, "invalid conditions_json; policy skipped", msg.ID)
			continue
		}

		matched, _ := EvaluateConditions(conditions, policy.ConditionMode, msg)
		if !matched {
			continue
		}

		// L4: Rate limit check (global 120/min, policy 30/min)
		if !pe.checkRateLimits(policy.ID) {
			_ = pe.appendLog(ctx, "rate_limit", "rate_limited", policy.Name, "Rate limit reached for policy", msg.ID)
			continue
		}

		pe.executePolicyActions(ctx, policy, msg, rawRFC822, getShareURL)

		if policy.StopOnMatch {
			break
		}
	}
}

// rawMessage reads the message as it came, for the forwards of every policy. The dedupe key is the sha256 of
// the raw message — the blob's content address — and storage.StorageKey
// renders it into the nested layout Put wrote; a flat hex never resolves.
func (pe *PolicyEngine) rawMessage(ctx context.Context, msg domain.TempMessage) []byte {
	if pe.blobStore == nil || msg.RawBlobID <= 0 {
		return nil
	}
	blob, err := pe.blobStore.Open(ctx, domain.BlobObject{ID: msg.RawBlobID, StorageKey: storage.StorageKey(msg.DedupeKey)})
	if err != nil {
		return nil
	}
	defer func() { _ = blob.Close() }()
	raw, _ := io.ReadAll(blob)
	return raw
}

// lazyShareURL — spec 6.6: share_url materialises lazily — only when a template references
// it or telegram's include_share_link asks for one — and at most once per
// message (the memo spans every policy evaluated for it).
func (pe *PolicyEngine) lazyShareURL(ctx context.Context, msg domain.TempMessage) func() string {
	return sync.OnceValue(func() string {
		if pe.share == nil {
			return ""
		}
		ttlHours := 24
		res, err := pe.share.CreateShare(ctx, CreateShareInput{Kind: "temp_message", TargetID: msg.ID, TTLHours: &ttlHours})
		if err != nil {
			_ = pe.appendLog(ctx, "share", "failed", msg.Recipients, "lazy share creation failed; share_url renders empty", msg.ID)
			return ""
		}
		return res.ShareURL
	})
}

func (pe *PolicyEngine) executePolicyActions(ctx context.Context, policy domain.MailPolicy, msg domain.TempMessage, rawRFC822 []byte, getShareURL func() string) {
	var actions []PolicyAction
	// Malformed actions JSON executes nothing — say so in the policy log rather
	// than failing open with an empty slice and a silent success path.
	if err := json.Unmarshal([]byte(policy.ActionsJSON), &actions); err != nil {
		_ = pe.appendLog(ctx, "evaluate", "invalid", policy.Name, "invalid actions_json; actions skipped", msg.ID)
		return
	}
	run := policyRun{policy: policy, msg: msg, raw: rawRFC822, secrets: pe.openPolicySecrets(policy), shareURL: getShareURL}
	for _, act := range actions {
		for _, target := range actionTargets(act) {
			outcome := pe.runAction(ctx, run, act, target)
			if outcome.mayPass && act.ID != "" {
				outcome.text += pe.keepRetry(ctx, run, act.ID, target)
			}
			_ = pe.appendLog(ctx, act.Type, outcome.status, policy.Name, outcome.text, msg.ID)
		}
	}
}

// policyRun is one policy at work on one message.
type policyRun struct {
	policy   domain.MailPolicy
	msg      domain.TempMessage
	raw      []byte
	secrets  map[string]map[string]string
	shareURL func() string
}

// actionOutcome is how one action went, for the log. mayPass: it failed in a way that another try may not.
type actionOutcome struct {
	status, text string
	mayPass      bool
}

func (pe *PolicyEngine) openPolicySecrets(policy domain.MailPolicy) map[string]map[string]string {
	secrets := make(map[string]map[string]string)
	if pe.box != nil && len(policy.SecretsCiphertext) > 0 {
		if plain, err := pe.box.Open(policy.SecretsCiphertext); err == nil {
			_ = json.Unmarshal(plain, &secrets)
		}
	}
	return secrets
}

// actionTargets are the parts of an action that succeed or fail by themselves: each chat of a Telegram action, and one
// nameless part of the others. An action of a type nobody knows has none.
func actionTargets(act PolicyAction) []string {
	switch act.Type {
	case "webhook", "forward":
		return []string{""}
	case "telegram":
		var config TelegramActionConfig
		_ = json.Unmarshal(act.Config, &config)
		targets := make([]string, len(config.ChatIDs))
		for i, chatID := range config.ChatIDs {
			targets[i] = strconv.FormatInt(chatID, 10)
		}
		return targets
	}
	return nil
}

func (pe *PolicyEngine) runAction(ctx context.Context, run policyRun, act PolicyAction, target string) actionOutcome {
	switch act.Type {
	case "webhook":
		return pe.runWebhook(ctx, run, act)
	case "telegram":
		return pe.runTelegram(ctx, run, act, target)
	case "forward":
		return pe.runForward(ctx, run, act)
	}
	return actionOutcome{status: "invalid", text: "unknown action type"}
}

func (pe *PolicyEngine) runWebhook(ctx context.Context, run policyRun, act PolicyAction) actionOutcome {
	var config notify.WebhookActionConfig
	_ = json.Unmarshal(act.Config, &config)
	templateCtx := ExtractTemplateContext(run.msg, "")
	if strings.Contains(config.Body, "{{share_url}}") {
		templateCtx.ShareURL = run.shareURL()
	}
	config.Body = RenderTemplate(config.Body, config.BodyType, templateCtx)
	config.Headers = resolveWebhookHeaders(config.Headers, run.secrets[act.ID])
	config.DeliveryID = pe.deliveryID(run, act.ID)
	secret := ""
	if config.Sign {
		secret = run.secrets[act.ID]["webhook_secret"]
	}
	status, err := pe.webhook.Send(ctx, config, secret)
	if err != nil {
		return actionOutcome{status: "failed", text: notify.Redact(err).Error(), mayPass: notify.MayPass(status, err)}
	}
	outcome := actionOutcome{status: "ok", text: fmt.Sprintf("HTTP %d", status)}
	if status < 200 || status > 299 {
		// The sender only reports that an answer came back. A 401 or 500 is the receiver saying it did not
		// take the message, and the log is where the owner looks for why nothing arrived.
		outcome.status, outcome.mayPass = "failed", notify.MayPass(status, nil)
	}
	return outcome
}

// deliveryID names one action for one message of this instance, without saying anything about either.
func (pe *PolicyEngine) deliveryID(run policyRun, actionID string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%d\n%d\n%s", pe.instanceID, run.policy.ID, run.msg.ID, actionID))
	return hex.EncodeToString(sum[:16])
}

func (pe *PolicyEngine) runTelegram(ctx context.Context, run policyRun, act PolicyAction, target string) actionOutcome {
	var config TelegramActionConfig
	_ = json.Unmarshal(act.Config, &config)
	templateCtx := ExtractTemplateContext(run.msg, "")
	if config.IncludeShareLink || strings.Contains(config.Message, "{{share_url}}") {
		templateCtx.ShareURL = run.shareURL()
	}
	rendered := RenderTemplate(config.Message, "html", templateCtx)
	if config.IncludeShareLink && templateCtx.ShareURL != "" && !strings.Contains(rendered, templateCtx.ShareURL) {
		// A newline, not <br>: Telegram's HTML mode has no <br>, and the Bot API
		// refuses the whole message over one unsupported tag.
		rendered += "\n" + `<a href="` + html.EscapeString(templateCtx.ShareURL) + `">查看完整邮件</a>`
	}
	chatID, err := strconv.ParseInt(target, 10, 64)
	if err != nil {
		return actionOutcome{status: "invalid", text: "the chat id cannot be read"}
	}
	if err := pe.telegram.SendMessage(ctx, run.secrets[act.ID]["bot_token"], chatID, rendered); err != nil {
		return actionOutcome{status: "failed", text: notify.Redact(err).Error(), mayPass: notify.MayPass(0, err)}
	}
	return actionOutcome{status: "ok", text: fmt.Sprintf("Chat %d notified", chatID)}
}

func (pe *PolicyEngine) runForward(ctx context.Context, run policyRun, act PolicyAction) actionOutcome {
	// L3: Respect Auto-Submitted header
	if raw := strings.ToLower(string(run.raw)); strings.Contains(raw, "auto-submitted: auto-forwarded") || strings.Contains(raw, "auto-submitted: auto-generated") {
		return actionOutcome{status: "skipped", text: "Auto-submitted header present, skipping forward"}
	}
	var config ForwardActionConfig
	_ = json.Unmarshal(act.Config, &config)
	// L1: Target blacklist check (target cannot be on temp_domains)
	for _, target := range config.To {
		if targetDomain := extractDomain(target); targetDomain != "" {
			if _, err := pe.domainRepo.GetTempDomainByName(ctx, targetDomain); err == nil {
				return actionOutcome{status: "rejected", text: "Forward target is in temp domains blacklist"}
			}
		}
	}
	if pe.forwarder == nil {
		return actionOutcome{status: "skipped", text: "forwarding is not set up"}
	}
	// Mode picks exactly one payload shape (spec 6.6): inline_text forwards
	// the body only; attach_original — the default — embeds the raw .eml.
	raw := run.raw
	if config.Mode == "inline_text" {
		raw = nil
	}
	err := pe.forwarder.Forward(ctx, send.ForwardInput{
		AccountID:  config.AccountID,
		To:         config.To,
		Subject:    "Fwd: " + run.msg.Subject,
		BodyText:   run.msg.BodyText,
		RawRFC822:  raw,
		LoopHeader: pe.instanceID,
	})
	switch {
	case err == nil:
		return actionOutcome{status: "ok", text: "Forwarded successfully"}
	case errors.Is(err, ports.ErrNotFound):
		return actionOutcome{status: "failed", text: "account_missing"}
	default:
		return actionOutcome{status: "failed", text: err.Error(), mayPass: send.ForwardMayPass(err)}
	}
}

func (pe *PolicyEngine) checkRateLimits(policyID int64) bool {
	pe.bucketMu.Lock()
	defer pe.bucketMu.Unlock()

	now := time.Now()
	// Global: 120 / min
	refillGlobal := float64(now.Sub(pe.globalBucket.lastRefill)) / float64(time.Minute) * 120
	pe.globalBucket.tokens = min(120, pe.globalBucket.tokens+refillGlobal)
	pe.globalBucket.lastRefill = now
	if pe.globalBucket.tokens < 1 {
		return false
	}

	// Per-policy: 30 / min
	pb, ok := pe.policyBuckets[policyID]
	if !ok {
		pb = &rateBucket{tokens: 30, lastRefill: now}
		pe.policyBuckets[policyID] = pb
	} else {
		refillPolicy := float64(now.Sub(pb.lastRefill)) / float64(time.Minute) * 30
		pb.tokens = min(30, pb.tokens+refillPolicy)
		pb.lastRefill = now
	}

	if pb.tokens < 1 {
		return false
	}

	pe.globalBucket.tokens--
	pb.tokens--
	return true
}

func (pe *PolicyEngine) appendLog(ctx context.Context, action, status, target, msg string, refID int64) error {
	if pe.logRepo == nil {
		return nil
	}
	level := "info"
	switch status {
	case "failed", "rejected", "invalid", "rate_limited", "skipped":
		level = "warn"
	}
	// An action cut off by the end of the shutdown grace still says so.
	return pe.logRepo.AppendGatewayLog(context.WithoutCancel(ctx), &domain.GatewayLog{
		Module:    "policy",
		Level:     level,
		Action:    action,
		Status:    status,
		Target:    target,
		Message:   msg,
		RefType:   stringPtr("message"),
		RefID:     &refID,
		CreatedAt: time.Now().UnixMilli(),
	})
}
