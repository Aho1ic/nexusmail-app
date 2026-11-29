package tempmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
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
	}
	return pe
}

func (pe *PolicyEngine) Start(ctx context.Context) {
	for i := 0; i < 4; i++ {
		pe.wg.Add(1)
		go func() {
			defer pe.wg.Done()
			pe.worker(ctx)
		}()
	}
}

func (pe *PolicyEngine) Stop() {
	pe.wg.Wait()
}

func (pe *PolicyEngine) Enqueue(msg domain.TempMessage) {
	select {
	case pe.queue <- msg:
	default:
		// Queue full: record dropped log
		if pe.logRepo != nil {
			_ = pe.logRepo.AppendGatewayLog(context.Background(), &domain.GatewayLog{
				Module:    "policy",
				Level:     "warn",
				Action:    "evaluate",
				Status:    "dropped",
				Target:    msg.Recipients,
				Message:   "Policy evaluation queue full; message dropped",
				RefType:   stringPtr("message"),
				RefID:     &msg.ID,
				CreatedAt: time.Now().UnixMilli(),
			})
		}
	}
}

func (pe *PolicyEngine) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-pe.queue:
			if !ok {
				return
			}
			pe.processMessage(ctx, msg)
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
		return
	}
	// Prepare raw blob bytes once for forwards. The dedupe key is the sha256 of
	// the raw message — the blob's content address — and storage.StorageKey
	// renders it into the nested layout Put wrote; a flat hex never resolves.
	var rawRFC822 []byte
	if pe.blobStore != nil && msg.RawBlobID > 0 {
		blob, err := pe.blobStore.Open(ctx, domain.BlobObject{ID: msg.RawBlobID, StorageKey: storage.StorageKey(msg.DedupeKey)})
		if err == nil {
			rawRFC822, _ = io.ReadAll(blob)
			_ = blob.Close()
		}
	}

	// Spec 6.6: share_url materialises lazily — only when a template references
	// it or telegram's include_share_link asks for one — and at most once per
	// message (the memo spans every policy evaluated for it).
	var lazyShareURL string
	var lazyShareDone bool
	getShareURL := func() string {
		if lazyShareDone {
			return lazyShareURL
		}
		lazyShareDone = true
		if pe.share == nil {
			return ""
		}
		ttlHours := 24
		res, err := pe.share.CreateShare(ctx, CreateShareInput{Kind: "temp_message", TargetID: msg.ID, TTLHours: &ttlHours})
		if err != nil {
			_ = pe.appendLog(ctx, "share", "failed", msg.Recipients, "lazy share creation failed; share_url renders empty", msg.ID)
			return ""
		}
		lazyShareURL = res.ShareURL
		return lazyShareURL
	}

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

func (pe *PolicyEngine) executePolicyActions(ctx context.Context, policy domain.MailPolicy, msg domain.TempMessage, rawRFC822 []byte, getShareURL func() string) {
	var actions []PolicyAction
	// Malformed actions JSON executes nothing — say so in the policy log rather
	// than failing open with an empty slice and a silent success path.
	if err := json.Unmarshal([]byte(policy.ActionsJSON), &actions); err != nil {
		_ = pe.appendLog(ctx, "evaluate", "invalid", policy.Name, "invalid actions_json; actions skipped", msg.ID)
		return
	}

	// Open secrets map from ciphertext
	secretsMap := make(map[string]map[string]string)
	if pe.box != nil && len(policy.SecretsCiphertext) > 0 {
		plain, err := pe.box.Open(policy.SecretsCiphertext)
		if err == nil {
			_ = json.Unmarshal(plain, &secretsMap)
		}
	}

	templateCtx := ExtractTemplateContext(msg, "")

	for _, act := range actions {
		actSecrets := secretsMap[act.ID]
		switch act.Type {
		case "webhook":
			var whCfg notify.WebhookActionConfig
			_ = json.Unmarshal(act.Config, &whCfg)
			actCtx := templateCtx
			if strings.Contains(whCfg.Body, "{{share_url}}") {
				actCtx.ShareURL = getShareURL()
			}
			renderedBody := RenderTemplate(whCfg.Body, whCfg.BodyType, actCtx)
			whCfg.Body = renderedBody
			whCfg.Headers = resolveWebhookHeaders(whCfg.Headers, actSecrets)

			secretVal := ""
			if whCfg.Sign {
				secretVal = actSecrets["webhook_secret"]
			}

			status, err := pe.webhook.Send(ctx, whCfg, secretVal)
			statusStr := "ok"
			msgText := fmt.Sprintf("HTTP %d", status)
			if err != nil {
				statusStr = "failed"
				msgText = notify.Redact(err).Error()
			}
			_ = pe.appendLog(ctx, "webhook", statusStr, policy.Name, msgText, msg.ID)

		case "telegram":
			var tgCfg TelegramActionConfig
			_ = json.Unmarshal(act.Config, &tgCfg)
			actCtx := templateCtx
			if tgCfg.IncludeShareLink || strings.Contains(tgCfg.Message, "{{share_url}}") {
				actCtx.ShareURL = getShareURL()
			}
			renderedMsg := RenderTemplate(tgCfg.Message, "html", actCtx)
			if tgCfg.IncludeShareLink && actCtx.ShareURL != "" && !strings.Contains(renderedMsg, actCtx.ShareURL) {
				// A newline, not <br>: Telegram's HTML mode has no <br>, and the Bot API
				// refuses the whole message over one unsupported tag.
				renderedMsg += "\n" + `<a href="` + html.EscapeString(actCtx.ShareURL) + `">查看完整邮件</a>`
			}
			botToken := actSecrets["bot_token"]

			for _, chatID := range tgCfg.ChatIDs {
				err := pe.telegram.SendMessage(ctx, botToken, chatID, renderedMsg)
				statusStr := "ok"
				msgText := fmt.Sprintf("Chat %d notified", chatID)
				if err != nil {
					statusStr = "failed"
					msgText = notify.Redact(err).Error()
				}
				_ = pe.appendLog(ctx, "telegram", statusStr, policy.Name, msgText, msg.ID)
			}

		case "forward":
			// L3: Respect Auto-Submitted header
			if strings.Contains(strings.ToLower(string(rawRFC822)), "auto-submitted: auto-forwarded") ||
				strings.Contains(strings.ToLower(string(rawRFC822)), "auto-submitted: auto-generated") {
				_ = pe.appendLog(ctx, "forward", "skipped", policy.Name, "Auto-submitted header present, skipping forward", msg.ID)
				continue
			}

			var fwdCfg ForwardActionConfig
			_ = json.Unmarshal(act.Config, &fwdCfg)

			// L1: Target blacklist check (target cannot be on temp_domains)
			targetAllowed := true
			for _, target := range fwdCfg.To {
				targetDomain := extractDomain(target)
				if targetDomain != "" {
					_, err := pe.domainRepo.GetTempDomainByName(ctx, targetDomain)
					if err == nil {
						targetAllowed = false
						break
					}
				}
			}
			if !targetAllowed {
				_ = pe.appendLog(ctx, "forward", "rejected", policy.Name, "Forward target is in temp domains blacklist", msg.ID)
				continue
			}

			// Mode picks exactly one payload shape (spec 6.6): inline_text forwards
			// the body only; attach_original — the default — embeds the raw .eml.
			rawForForward := rawRFC822
			if fwdCfg.Mode == "inline_text" {
				rawForForward = nil
			}
			if pe.forwarder != nil {
				fwdInput := send.ForwardInput{
					AccountID:  fwdCfg.AccountID,
					To:         fwdCfg.To,
					Subject:    "Fwd: " + msg.Subject,
					BodyText:   msg.BodyText,
					RawRFC822:  rawForForward,
					LoopHeader: pe.instanceID,
				}
				err := pe.forwarder.Forward(ctx, fwdInput)
				statusStr := "ok"
				msgText := "Forwarded successfully"
				if err != nil {
					statusStr = "failed"
					if errors.Is(err, ports.ErrNotFound) {
						msgText = "account_missing"
					} else {
						msgText = err.Error()
					}
				}
				_ = pe.appendLog(ctx, "forward", statusStr, policy.Name, msgText, msg.ID)
			}
		}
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
	return pe.logRepo.AppendGatewayLog(ctx, &domain.GatewayLog{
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
