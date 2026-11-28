package gatewayv2

import (
	"context"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
)

// The temporary-mailbox Live Activity (the iPhone's Dynamic Island and Lock Screen card), kept current by APNs so a
// code reaches the island while the app is not running. The app registers the activity's push token for one
// mailbox; the receiver reports each committed delivery; timed pushes recolour the island for the mailbox's last
// minutes and end the activity when the mailbox closes.
//
// Tokens are held in memory only. A mailbox lives about forty minutes, the app registers its token again whenever
// it runs, and a token is useless once its mailbox is gone, so a restart costs at most a few missed updates — not
// worth a table. Temporary mail is the official service's own mail, so the push may carry the sender's name and the
// code (the privacy policy says so); personal mail never comes through here.

// LiveActivitySender sends one Live Activity push. environment is "production" or "sandbox".
type LiveActivitySender interface {
	SendLiveActivity(ctx context.Context, environment, token string, payload map[string]any, urgent bool) (int, string, error)
}

// LiveActivityState is what the island shows, in the app's terms (TempMailboxActivityAttributes.ContentState).
type LiveActivityState struct {
	MessageCount int
	LatestSender string
	Code         string
}

type liveActivity struct {
	owner       string
	token       string
	environment string
	acceptUntil int64
	readUntil   int64
	address     string
	state       LiveActivityState
	timers      []*time.Timer
}

// LiveActivities is the in-memory registry of Live Activity tokens, by mailbox.
type LiveActivities struct {
	mu      sync.Mutex
	entries map[int64]*liveActivity
	sender  LiveActivitySender
	now     func() time.Time
	// after schedules a timed push; replaced in tests.
	after func(d time.Duration, f func()) *time.Timer
}

// lastMinutes is when the island turns amber before the mailbox stops receiving (ActivityTint.lastMinutes).
const lastMinutes = 5 * time.Minute

// NewLiveActivities builds the registry over a sender.
func NewLiveActivities(sender LiveActivitySender, now func() time.Time) *LiveActivities {
	if now == nil {
		now = time.Now
	}
	return &LiveActivities{entries: map[int64]*liveActivity{}, sender: sender, now: now, after: time.AfterFunc}
}

// Register keeps the token for the mailbox (replacing an older one) with what the app shows now, and schedules the
// pushes that recolour the island and end it.
func (l *LiveActivities) Register(mailbox domain.TenantMailbox, token, environment string, state LiveActivityState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if old := l.entries[mailbox.ID]; old != nil {
		stopAll(old.timers)
	}
	entry := &liveActivity{
		owner: mailbox.OwnerID, token: token, environment: environment, address: mailbox.Address,
		acceptUntil: mailbox.AcceptUntilMs, readUntil: mailbox.ReadUntilMs, state: state,
	}
	if state.MessageCount < mailbox.AcceptedMessageCount {
		entry.state.MessageCount = mailbox.AcceptedMessageCount
	}
	now := l.now()
	id := mailbox.ID
	schedule := func(at int64, event string) {
		if delay := time.UnixMilli(at).Sub(now); delay > 0 {
			entry.timers = append(entry.timers, l.after(delay, func() { l.timed(id, event) }))
		}
	}
	schedule(mailbox.AcceptUntilMs-lastMinutes.Milliseconds(), "update")
	schedule(mailbox.AcceptUntilMs, "update")
	schedule(mailbox.ReadUntilMs, "end")
	l.entries[id] = entry
}

// Unregister forgets the mailbox's token, if the owner registered it.
func (l *LiveActivities) Unregister(owner string, mailboxID int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry := l.entries[mailboxID]; entry != nil && entry.owner == owner {
		stopAll(entry.timers)
		delete(l.entries, mailboxID)
	}
}

// End ends the mailbox's activity now, for a mailbox the owner deleted: its timers stop, its token is
// forgotten, and an end push with the sender and code cleared dismisses it at once. Without it a deleted
// mailbox's code stayed on the Lock Screen until the read window would have closed.
func (l *LiveActivities) End(owner string, mailboxID int64) {
	l.mu.Lock()
	entry := l.entries[mailboxID]
	if entry == nil || entry.owner != owner {
		l.mu.Unlock()
		return
	}
	stopAll(entry.timers)
	delete(l.entries, mailboxID)
	snapshot := *entry
	snapshot.state = LiveActivityState{MessageCount: entry.state.MessageCount}
	snapshot.acceptUntil = l.now().UnixMilli()
	snapshot.readUntil = snapshot.acceptUntil
	l.mu.Unlock()
	l.send(mailboxID, snapshot, l.payload(snapshot, "end", false), false)
}

// Arrived updates the island after a committed delivery: the count, the sender and, when the message carried one,
// the code. A new code alerts; anything else is a quiet update.
func (l *LiveActivities) Arrived(mailbox domain.TenantMailbox, from, code string) {
	l.mu.Lock()
	entry := l.entries[mailbox.ID]
	if entry == nil {
		l.mu.Unlock()
		return
	}
	entry.state.MessageCount = max(entry.state.MessageCount+1, mailbox.AcceptedMessageCount)
	entry.state.LatestSender = displayName(from)
	urgent := code != "" && code != entry.state.Code
	if code != "" {
		entry.state.Code = code
	}
	snapshot := *entry
	l.mu.Unlock()
	l.send(mailbox.ID, snapshot, l.payload(snapshot, "update", urgent), urgent)
}

func (l *LiveActivities) timed(mailboxID int64, event string) {
	l.mu.Lock()
	entry := l.entries[mailboxID]
	if entry == nil {
		l.mu.Unlock()
		return
	}
	snapshot := *entry
	if event == "end" {
		delete(l.entries, mailboxID)
	}
	l.mu.Unlock()
	l.send(mailboxID, snapshot, l.payload(snapshot, event, false), false)
}

func (l *LiveActivities) send(mailboxID int64, entry liveActivity, payload map[string]any, urgent bool) {
	if l.sender == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		status, reason, err := l.sender.SendLiveActivity(ctx, entry.environment, entry.token, payload, urgent)
		switch {
		case err != nil:
			slog.Warn("live activity push failed", "mailbox_id", mailboxID, "err", err)
		case status == http.StatusGone || reason == "BadDeviceToken" || reason == "Unregistered":
			// The activity ended on the device; its token is of no further use.
			l.Unregister(entry.owner, mailboxID)
		case status != http.StatusOK:
			slog.Warn("live activity push refused", "mailbox_id", mailboxID, "status", status, "reason", reason)
		}
	}()
}

// payload is the ActivityKit push: aps.content-state decodes into the app's ContentState, whose dates use
// Foundation's default encoding (seconds since 2001-01-01).
func (l *LiveActivities) payload(entry liveActivity, event string, alert bool) map[string]any {
	now := l.now()
	state := map[string]any{
		"acceptUntil":  referenceSeconds(entry.acceptUntil),
		"readUntil":    referenceSeconds(entry.readUntil),
		"messageCount": entry.state.MessageCount,
	}
	if entry.state.LatestSender != "" {
		state["latestSender"] = entry.state.LatestSender
	}
	if entry.state.Code != "" {
		state["code"] = entry.state.Code
	}
	aps := map[string]any{
		"timestamp":     now.Unix(),
		"event":         event,
		"content-state": state,
		"stale-date":    entry.readUntil / 1000,
	}
	if event == "end" {
		aps["dismissal-date"] = now.Unix()
	}
	if alert {
		body := entry.state.LatestSender
		if body == "" {
			body = entry.address
		}
		aps["alert"] = map[string]any{"title": "收到验证码", "body": body}
	}
	return map[string]any{"aps": aps}
}

// referenceSeconds converts Unix milliseconds to Foundation's reference date (2001-01-01T00:00:00Z) in seconds.
func referenceSeconds(ms int64) float64 { return float64(ms)/1000 - 978307200 }

// displayName is the sender's name when the From header has one, else the address.
func displayName(from string) string {
	from = strings.TrimSpace(from)
	if address, err := mail.ParseAddress(from); err == nil {
		if address.Name != "" {
			return truncateRunes(address.Name, 40)
		}
		return truncateRunes(address.Address, 60)
	}
	return truncateRunes(from, 60)
}

func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

func stopAll(timers []*time.Timer) {
	for _, timer := range timers {
		timer.Stop()
	}
}

// validPushToken is a hex APNs token of a plausible length.
func validPushToken(token string) bool {
	if len(token) < 32 || len(token) > 256 {
		return false
	}
	for _, r := range token {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

// registerLiveActivity is PUT /mailboxes/:id/live-activity.
func (rt *Router) registerLiveActivity(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	if rt.deps.LiveActivities == nil {
		fail(c, http.StatusNotImplemented, "live_activities_not_configured", "this gateway does not push Live Activities")
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Token        string `json:"token"`
		Environment  string `json:"environment"`
		MessageCount int    `json:"message_count"`
		LatestSender string `json:"latest_sender"`
		Code         string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || !validPushToken(body.Token) ||
		(body.Environment != "production" && body.Environment != "sandbox") || body.MessageCount < 0 ||
		len(body.Code) > 32 {
		fail(c, http.StatusBadRequest, "invalid_request", "a hex push token and an environment of production or sandbox are required")
		return
	}
	mailbox, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, id)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	if mailbox.Status == "deleted" || serverTimeMs() >= mailbox.ReadUntilMs {
		fail(c, http.StatusGone, "content_expired", "mailbox content has expired")
		return
	}
	rt.deps.LiveActivities.Register(mailbox, strings.ToLower(body.Token), body.Environment, LiveActivityState{
		MessageCount: body.MessageCount, LatestSender: truncateRunes(body.LatestSender, 60), Code: body.Code,
	})
	c.Status(http.StatusNoContent)
}

// unregisterLiveActivity is DELETE /mailboxes/:id/live-activity.
func (rt *Router) unregisterLiveActivity(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		return
	}
	if rt.deps.LiveActivities != nil {
		rt.deps.LiveActivities.Unregister(principal.OwnerID, id)
	}
	c.Status(http.StatusNoContent)
}
