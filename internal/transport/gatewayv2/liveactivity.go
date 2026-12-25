package gatewayv2

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/control/calllog"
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
	owner string
	// session is the Control session (the access token's sid) that registered the activity, or "" for a token
	// minted before sessions were named. Ending that session ends the activity (review round 2, S02).
	session     string
	token       string
	environment string
	acceptUntil int64
	readUntil   int64
	address     string
	state       LiveActivityState
	timers      []*time.Timer
}

// maxActivitiesPerMailbox bounds how many devices' activities one mailbox keeps: an account has at most a few
// devices, and the bound keeps a client that registers new tokens in a loop from growing the registry.
const maxActivitiesPerMailbox = 8

// LiveActivities is the in-memory registry of Live Activity tokens, by mailbox and then by token, so each of an
// account's devices showing the mailbox keeps its own activity.
type LiveActivities struct {
	mu      sync.Mutex
	entries map[int64]map[string]*liveActivity
	sender  LiveActivitySender
	now     func() time.Time
	// after schedules a timed push; replaced in tests.
	after func(d time.Duration, f func()) *time.Timer
	// revoked, when set, refuses a registration from a session Control ended, from a deleted account, or with a
	// credential minted before this gateway started (review round 3, S02). It is consulted under mu, the lock
	// EndSessions and EndOwner take after recording the revocation, so a registration cannot slip in between the
	// check and the end.
	revoked *SessionRevocations
}

// LiveActivityCredential is what a registration was authenticated with: the Control session and when the access
// token expires. A self-hosted gateway has neither.
type LiveActivityCredential struct {
	Session     string
	ExpiresAtMs int64
}

// ErrCredentialPredatesGateway is a credential minted before this gateway started. A revocation of its session may
// have been sent while the gateway was down; a refreshed credential settles it at Control.
var ErrCredentialPredatesGateway = errors.New("the credential was minted before this gateway started")

// RefuseEnded makes registrations consult the revocation set. The gateway wires it once at start, before serving.
func (l *LiveActivities) RefuseEnded(revoked *SessionRevocations) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revoked = revoked
}

// lastMinutes is when the island turns amber before the mailbox stops receiving (ActivityTint.lastMinutes).
const lastMinutes = 5 * time.Minute

// NewLiveActivities builds the registry over a sender.
func NewLiveActivities(sender LiveActivitySender, now func() time.Time) *LiveActivities {
	if now == nil {
		now = time.Now
	}
	return &LiveActivities{entries: map[int64]map[string]*liveActivity{}, sender: sender, now: now, after: time.AfterFunc}
}

// Register keeps a token for the mailbox with no session named. It is RegisterFor with an empty credential.
func (l *LiveActivities) Register(mailbox domain.TenantMailbox, token, environment string, state LiveActivityState) error {
	return l.RegisterFor(mailbox, LiveActivityCredential{}, token, environment, state)
}

// RegisterFor keeps the token for the mailbox (replacing an earlier registration of the same token) with what the
// app shows now, and schedules the pushes that recolour the island and end it. credential.Session is the Control
// session the request authenticated with; ending it ends this activity. It returns ErrSessionEnded or
// ErrCredentialPredatesGateway, and registers nothing, when the revocation set refuses the credential.
func (l *LiveActivities) RegisterFor(mailbox domain.TenantMailbox, credential LiveActivityCredential, token, environment string, state LiveActivityState) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.revoked != nil {
		if l.revoked.Ended(mailbox.OwnerID, credential.Session) {
			return ErrSessionEnded
		}
		if l.revoked.MintedBeforeStart(credential.ExpiresAtMs) {
			return ErrCredentialPredatesGateway
		}
	}
	session := credential.Session
	tokens := l.entries[mailbox.ID]
	if tokens == nil {
		tokens = map[string]*liveActivity{}
		l.entries[mailbox.ID] = tokens
	}
	if old := tokens[token]; old != nil {
		stopAll(old.timers)
		delete(tokens, token)
	}
	// The same session registering a new token for the mailbox has restarted its activity: the old one is gone.
	if session != "" {
		for other, entry := range tokens {
			if entry.session == session && entry.owner == mailbox.OwnerID {
				stopAll(entry.timers)
				delete(tokens, other)
			}
		}
	}
	for len(tokens) >= maxActivitiesPerMailbox {
		l.dropOldest(tokens)
	}
	entry := &liveActivity{
		owner: mailbox.OwnerID, session: session, token: token, environment: environment, address: mailbox.Address,
		acceptUntil: mailbox.AcceptUntilMs, readUntil: mailbox.ReadUntilMs, state: state,
	}
	if state.MessageCount < mailbox.AcceptedMessageCount {
		entry.state.MessageCount = mailbox.AcceptedMessageCount
	}
	l.armLocked(mailbox.ID, entry)
	tokens[token] = entry
	return nil
}

// armLocked (re)schedules the pushes that recolour the island and end it, from the entry's deadlines. The caller
// holds l.mu.
func (l *LiveActivities) armLocked(mailboxID int64, entry *liveActivity) {
	stopAll(entry.timers)
	entry.timers = nil
	now := l.now()
	schedule := func(at int64, event string) {
		if delay := time.UnixMilli(at).Sub(now); delay > 0 {
			entry.timers = append(entry.timers, l.after(delay, func() { l.timed(mailboxID, entry, event) }))
		}
	}
	schedule(entry.acceptUntil-lastMinutes.Milliseconds(), "update")
	schedule(entry.acceptUntil, "update")
	schedule(entry.readUntil, "end")
}

// dropOldest forgets the registration whose timers were set first (the map has no order, so by read deadline,
// then token, which is deterministic and good enough for a bound that real use never reaches).
func (l *LiveActivities) dropOldest(tokens map[string]*liveActivity) {
	var victim *liveActivity
	for _, entry := range tokens {
		if victim == nil || entry.readUntil < victim.readUntil ||
			entry.readUntil == victim.readUntil && entry.token < victim.token {
			victim = entry
		}
	}
	if victim != nil {
		stopAll(victim.timers)
		delete(tokens, victim.token)
	}
}

// Unregister forgets every token the owner registered for the mailbox.
func (l *LiveActivities) Unregister(owner string, mailboxID int64) {
	l.UnregisterSession(owner, mailboxID, "")
}

// UnregisterSession forgets the tokens one session of the owner registered for the mailbox; an empty session
// (a token minted before sessions were named) forgets all of the owner's, as before.
func (l *LiveActivities) UnregisterSession(owner string, mailboxID int64, session string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	tokens := l.entries[mailboxID]
	for token, entry := range tokens {
		if entry.owner == owner && (session == "" || entry.session == session) {
			stopAll(entry.timers)
			delete(tokens, token)
		}
	}
	l.pruneLocked(mailboxID)
}

// forget removes exactly this registration, if it is still the one held for its token. A late failure for an
// older registration must not remove a newer one that reused the slot (review round 2, S02).
func (l *LiveActivities) forget(mailboxID int64, entry *liveActivity) {
	l.mu.Lock()
	defer l.mu.Unlock()
	tokens := l.entries[mailboxID]
	if tokens != nil && tokens[entry.token] == entry {
		stopAll(entry.timers)
		delete(tokens, entry.token)
	}
	l.pruneLocked(mailboxID)
}

func (l *LiveActivities) pruneLocked(mailboxID int64) {
	if len(l.entries[mailboxID]) == 0 {
		delete(l.entries, mailboxID)
	}
}

// End ends the mailbox's activities now, for a mailbox the owner deleted: their timers stop, their tokens are
// forgotten, and an end push with the sender and code cleared dismisses each at once. Without it a deleted
// mailbox's code stayed on the Lock Screen until the read window would have closed.
func (l *LiveActivities) End(owner string, mailboxID int64) {
	l.endWhere(func(id int64, entry *liveActivity) bool { return id == mailboxID && entry.owner == owner })
}

// EndSessions ends every activity the named sessions of the owner registered, for sessions Control ended (signed
// out, device revoked or replaced). Each gets only the neutral end push — the count, never the sender or the code —
// and no further update; the owner's other sessions keep theirs (review round 2, S02).
func (l *LiveActivities) EndSessions(owner string, sessions []string) {
	ended := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		if session != "" {
			ended[session] = true
		}
	}
	if len(ended) == 0 {
		return
	}
	l.endWhere(func(_ int64, entry *liveActivity) bool { return entry.owner == owner && ended[entry.session] })
}

// EndOwner ends every activity of an owner, for an account deleted at Control.
func (l *LiveActivities) EndOwner(owner string) {
	l.endWhere(func(_ int64, entry *liveActivity) bool { return entry.owner == owner })
}

// endWhere removes the matching registrations and sends each a neutral end push.
func (l *LiveActivities) endWhere(match func(int64, *liveActivity) bool) {
	type ending struct {
		mailbox int64
		entry   liveActivity
	}
	var endings []ending
	l.mu.Lock()
	nowMs := l.now().UnixMilli()
	for mailboxID, tokens := range l.entries {
		for token, entry := range tokens {
			if !match(mailboxID, entry) {
				continue
			}
			stopAll(entry.timers)
			delete(tokens, token)
			snapshot := *entry
			snapshot.timers = nil
			snapshot.state = LiveActivityState{MessageCount: entry.state.MessageCount}
			snapshot.acceptUntil, snapshot.readUntil = nowMs, nowMs
			endings = append(endings, ending{mailboxID, snapshot})
		}
		l.pruneLocked(mailboxID)
	}
	l.mu.Unlock()
	for _, end := range endings {
		l.send(end.mailbox, nil, end.entry, l.payload(end.entry, "end", false), false)
	}
}

// Arrived updates the mailbox's islands after a committed delivery: the count, the sender and, when the message
// carried one, the code. A new code alerts; anything else is a quiet update.
func (l *LiveActivities) Arrived(mailbox domain.TenantMailbox, from, code string) {
	type update struct {
		entry   *liveActivity
		state   liveActivity
		urgent  bool
		payload map[string]any
	}
	var updates []update
	l.mu.Lock()
	for _, entry := range l.entries[mailbox.ID] {
		// The delivery that fills a mailbox closes it early: its read window shrinks to the closed read-only time.
		// The island ends at the new deadline rather than the one it was registered with, so its code is not shown
		// after the app has stopped letting the person read the mail (2026-12-01 R16).
		if mailbox.ReadUntilMs > 0 && mailbox.ReadUntilMs < entry.readUntil {
			entry.readUntil = mailbox.ReadUntilMs
			l.armLocked(mailbox.ID, entry)
		}
		entry.state.MessageCount = max(entry.state.MessageCount+1, mailbox.AcceptedMessageCount)
		entry.state.LatestSender = displayName(from)
		urgent := code != "" && code != entry.state.Code
		if code != "" {
			entry.state.Code = code
		}
		snapshot := *entry
		snapshot.timers = nil
		updates = append(updates, update{entry: entry, state: snapshot, urgent: urgent})
	}
	l.mu.Unlock()
	for _, u := range updates {
		l.send(mailbox.ID, u.entry, u.state, l.payload(u.state, "update", u.urgent), u.urgent)
	}
}

func (l *LiveActivities) timed(mailboxID int64, entry *liveActivity, event string) {
	l.mu.Lock()
	tokens := l.entries[mailboxID]
	if tokens == nil || tokens[entry.token] != entry {
		l.mu.Unlock()
		return
	}
	snapshot := *entry
	snapshot.timers = nil
	if event == "end" {
		delete(tokens, entry.token)
		l.pruneLocked(mailboxID)
	}
	l.mu.Unlock()
	l.send(mailboxID, entry, snapshot, l.payload(snapshot, event, false), false)
}

// send pushes one payload. live is the registration the push is for, or nil for an end push whose registration is
// already gone; a dead-token answer forgets that registration and no other.
//
// The log names the push by an id of its own, the mailbox and the error's class: never the error's text, which
// for a transport failure is a url.Error quoting the request URL, and the URL's path is the activity's push token
// (review round 2, S06).
func (l *LiveActivities) send(mailboxID int64, live *liveActivity, entry liveActivity, payload map[string]any, urgent bool) {
	if l.sender == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		status, reason, err := l.sender.SendLiveActivity(ctx, entry.environment, entry.token, payload, urgent)
		switch {
		case err != nil:
			slog.Warn("live activity push failed", "push_id", pushEventID(), "mailbox_id", mailboxID,
				"error_class", pushErrorClass(err))
		case status == http.StatusGone || reason == "BadDeviceToken" || reason == "Unregistered":
			// The activity ended on the device; its token is of no further use.
			if live != nil {
				l.forget(mailboxID, live)
			}
		case status != http.StatusOK:
			slog.Warn("live activity push refused", "push_id", pushEventID(), "mailbox_id", mailboxID,
				"status", status, "reason", safeReason(reason))
		}
	}()
}

// pushErrorClass names a push failure by kind, never by its text.
func pushErrorClass(err error) string {
	var timeout interface{ Timeout() bool }
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "transport"
	}
}

// safeReason passes APNs's documented reasons (short CamelCase words) and nothing else.
func safeReason(reason string) string {
	if len(reason) > 40 {
		return "other"
	}
	for _, r := range reason {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return "other"
		}
	}
	return reason
}

// pushEventID names one push in the log, so a failure can be followed without the token that addressed it.
func pushEventID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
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
	credential := LiveActivityCredential{Session: principal.SessionID, ExpiresAtMs: principal.CredentialExpiresAtMs}
	if err := rt.deps.LiveActivities.RegisterFor(mailbox, credential, strings.ToLower(body.Token), body.Environment, LiveActivityState{
		MessageCount: body.MessageCount, LatestSender: truncateRunes(body.LatestSender, 60), Code: body.Code,
	}); err != nil {
		// The client refreshes at Control and retries once: a live session gets a credential minted after this
		// gateway started, and an ended one is refused there. The log tells the two apart: a credential from before the
		// start is, for its holder, one to renew.
		reason := calllog.ReasonSessionEnded
		if errors.Is(err, ErrCredentialPredatesGateway) {
			reason = calllog.ReasonCredentialExpired
		}
		calllog.MarkReason(c, reason)
		fail(c, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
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
		rt.deps.LiveActivities.UnregisterSession(principal.OwnerID, id, principal.SessionID)
	}
	c.Status(http.StatusNoContent)
}
