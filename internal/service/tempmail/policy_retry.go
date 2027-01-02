package tempmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// An action that failed in a way that may pass (notify.MayPass, send.ForwardMayPass) is tried again by itself. What the
// same policy did with success is not repeated: a forward that went out stays one forward, however often the notification
// after it has to be tried. What is left to do is in the database, so a restart does not forget it.

// policyRetryWaits is how long after each try the next one comes. After the last one it is given up.
var policyRetryWaits = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

const (
	// maxPolicyRetries bounds what waits at a time: with a receiver that is down for good and a busy mailbox it would grow
	// with every message.
	maxPolicyRetries = 1000
	// policyRetryTick is how often is looked for what is due, policyRetryBatch how much is done of it at once.
	policyRetryTick  = 15 * time.Second
	policyRetryBatch = 20
)

// KeepRetries has actions that failed tried again. Without it, and in most tests, they are done with.
func (pe *PolicyEngine) KeepRetries(retries ports.PolicyRetryRepo, messages ports.TempMessageRepo) {
	pe.retries, pe.messages = retries, messages
}

// keepRetry keeps a first failure, and says so for its line in the log.
func (pe *PolicyEngine) keepRetry(ctx context.Context, run policyRun, actionID, target string) string {
	if pe.retries == nil {
		return ""
	}
	now := time.Now()
	kept, err := pe.retries.AddPolicyRetry(context.WithoutCancel(ctx), domain.PolicyRetry{
		MessageID: run.msg.ID, PolicyID: run.policy.ID, ActionID: actionID, Target: target,
		Attempts: 1, NextAt: now.Add(policyRetryWaits[0]).UnixMilli(), CreatedAt: now.UnixMilli(),
	}, maxPolicyRetries)
	switch {
	case err != nil:
		slog.Warn("keep policy retry", "err", err)
		return "; not tried again"
	case !kept:
		return "; not tried again, too many are waiting"
	}
	return "; next try in " + waitText(policyRetryWaits[0])
}

func (pe *PolicyEngine) retryLoop(ctx, work context.Context) {
	pe.settleInterrupted(work)
	ticker := time.NewTicker(policyRetryTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pe.retryDue(ctx, work, time.Now())
		}
	}
}

// settleInterrupted deals with tries the server went down in the middle of. A notification is tried again, for twice is
// better than not at all. A forward may have gone out, and is not sent a second time.
func (pe *PolicyEngine) settleInterrupted(ctx context.Context) {
	interrupted, err := pe.retries.InterruptedPolicyRetries(ctx)
	if err != nil {
		slog.Warn("read interrupted policy retries", "err", err)
		return
	}
	for _, retry := range interrupted {
		policy, err := pe.policyRepo.GetMailPolicy(ctx, retry.PolicyID)
		if err != nil {
			continue
		}
		if act, ok := findAction(policy, retry); ok && act.Type == "forward" {
			pe.dropRetry(ctx, retry, act.Type, "failed", policy.Name, "the server stopped during this try; it may have gone out, so it is not sent again")
			continue
		}
		if err := pe.retries.EndPolicyRetry(ctx, retry.ID, retry.Attempts, retry.NextAt); err != nil {
			slog.Warn("settle policy retry", "err", err)
		}
	}
}

func (pe *PolicyEngine) retryDue(ctx, work context.Context, now time.Time) {
	due, err := pe.retries.DuePolicyRetries(work, now.UnixMilli(), policyRetryBatch)
	if err != nil {
		slog.Warn("read due policy retries", "err", err)
		return
	}
	for _, retry := range due {
		// What has not begun can wait for the next start.
		if ctx.Err() != nil {
			return
		}
		pe.retryOne(work, retry)
	}
}

// retryOne does one action once more, by the policy as it is now: whoever corrected an address meanwhile has the mail sent
// there, and whoever switched the policy off does not want it any more.
func (pe *PolicyEngine) retryOne(ctx context.Context, retry domain.PolicyRetry) {
	policy, err := pe.policyRepo.GetMailPolicy(ctx, retry.PolicyID)
	if err != nil {
		// Gone takes its retries along; anything else is for the next round.
		return
	}
	act, found := findAction(policy, retry)
	if !policy.Enabled || !found {
		kind := act.Type
		if kind == "" {
			kind = "evaluate"
		}
		pe.dropRetry(ctx, retry, kind, "skipped", policy.Name, "the policy was changed or switched off; not tried again")
		return
	}
	msg, err := pe.messages.GetTempMessage(ctx, retry.MessageID)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			_ = pe.retries.DeletePolicyRetry(context.WithoutCancel(ctx), retry.ID)
		}
		return
	}
	if err := pe.retries.StartPolicyRetry(ctx, retry.ID, time.Now().UnixMilli()); err != nil {
		slog.Warn("start policy retry", "err", err)
		return
	}
	run := policyRun{policy: policy, msg: msg, secrets: pe.openPolicySecrets(policy), shareURL: pe.lazyShareURL(ctx, msg)}
	if act.Type == "forward" {
		run.raw = pe.rawMessage(ctx, msg)
	}
	outcome := pe.runAction(ctx, run, act, retry.Target)
	attempts := retry.Attempts + 1
	text := fmt.Sprintf("%s (try %d)", outcome.text, attempts)
	if !outcome.mayPass {
		pe.dropRetry(ctx, retry, act.Type, outcome.status, policy.Name, text)
		return
	}
	if attempts > len(policyRetryWaits) {
		pe.dropRetry(ctx, retry, act.Type, "failed", policy.Name, text+"; given up")
		return
	}
	wait := policyRetryWaits[attempts-1]
	if err := pe.retries.EndPolicyRetry(context.WithoutCancel(ctx), retry.ID, attempts, time.Now().Add(wait).UnixMilli()); err != nil {
		slog.Warn("end policy retry", "err", err)
	}
	_ = pe.appendLog(ctx, act.Type, "failed", policy.Name, text+"; next try in "+waitText(wait), msg.ID)
}

// dropRetry ends the tries of an action and records how.
func (pe *PolicyEngine) dropRetry(ctx context.Context, retry domain.PolicyRetry, action, status, policy, text string) {
	if err := pe.retries.DeletePolicyRetry(context.WithoutCancel(ctx), retry.ID); err != nil {
		slog.Warn("drop policy retry", "err", err)
	}
	_ = pe.appendLog(ctx, action, status, policy, text, retry.MessageID)
}

// findAction is the action a retry is about, as the policy has it now. A chat that was taken out of it is not there.
func findAction(policy domain.MailPolicy, retry domain.PolicyRetry) (PolicyAction, bool) {
	var actions []PolicyAction
	if json.Unmarshal([]byte(policy.ActionsJSON), &actions) != nil {
		return PolicyAction{}, false
	}
	for _, act := range actions {
		if act.ID == retry.ActionID {
			return act, slices.Contains(actionTargets(act), retry.Target)
		}
	}
	return PolicyAction{}, false
}

func waitText(wait time.Duration) string {
	if wait >= time.Hour {
		return fmt.Sprintf("%d h", int(wait.Hours()))
	}
	return fmt.Sprintf("%d min", int(wait.Minutes()))
}
