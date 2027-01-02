// Package pushnotify sends a notification of new inbox mail to the owner's own push service: Bark,
// ntfy, Gotify, or plain JSON for anything else. Rules (.agents/notes/implemented/feature/2026-12-21-selfhost-push-and-api-tokens.md):
//   - Only inbox mail, and only for the accounts a target names (all of them when it names none).
//   - By default a notification says the account and how many messages; the sender, the subject, a verification
//     code and a link to the web client are each the owner's choice, off until turned on. Never the body.
//   - Arrivals for one account within a few seconds become one notification; a code the body scan finds in that
//     time joins it.
//   - The address and token are sealed at rest and never logged; a public address must be https, plain http goes
//     only to a local address and only when the deployment allows local targets.
//   - Five failures in a row pause a target, with the reason kept for the settings page.
package pushnotify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

const (
	FormatBark   = "bark"
	FormatNtfy   = "ntfy"
	FormatGotify = "gotify"
	FormatJSON   = "json"

	// MaxTargets bounds how many destinations one server keeps.
	MaxTargets = 5
	// PauseAfter consecutive failures turns a target off until the owner turns it on again.
	PauseAfter = 5
	// coalesceDelay is how long the first arrival for an account waits for more, and for the body scan to find a
	// code: prefetching a body takes a second or two.
	coalesceDelay = 8 * time.Second
	// perTargetPerMinute bounds one target's notifications; past it they are dropped, not queued.
	perTargetPerMinute = 20
	maxNameLen         = 40
	maxURLLen          = 2048
	maxTokenLen        = 512
	maxAccountIDs      = 100
	maxConcurrent      = 4
)

// Repo is the persistence the service reads and writes.
type Repo interface {
	ports.PushTargetRepo
	GetAccount(context.Context, int64) (domain.Account, error)
	GetMailbox(context.Context, int64) (domain.Mailbox, error)
	GetMessage(context.Context, int64) (domain.Message, []domain.Attachment, error)
}

// Sealer protects the address and the token at rest.
type Sealer interface {
	Seal([]byte) ([]byte, error)
	Open([]byte) ([]byte, error)
}

// Service holds the targets' settings and delivers notifications.
type Service struct {
	repo         Repo
	box          Sealer
	publicURL    string
	allowPrivate bool
	client       Doer
	now          func() time.Time
	delay        time.Duration

	events  chan ports.Event
	dropped atomic.Int64

	rateMu sync.Mutex
	rate   map[string][]time.Time
}

// New returns a service. publicURL is where the web client is served (the notification's link); allowPrivate is
// the deployment's NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS, which also lets a target be a local address.
func New(repo Repo, box Sealer, publicURL string, allowPrivate bool) *Service {
	return &Service{
		repo: repo, box: box, publicURL: strings.TrimRight(publicURL, "/"), allowPrivate: allowPrivate,
		client: NewClient(allowPrivate), now: time.Now, delay: coalesceDelay,
		events: make(chan ports.Event, 512), rate: make(map[string][]time.Time),
	}
}

// AllowsPrivate reports whether a target may be a local address.
func (s *Service) AllowsPrivate() bool { return s.allowPrivate }

// HasLink reports whether a notification can carry a link to the web client.
func (s *Service) HasLink() bool { return s.publicURL != "" }

// Input is a create or an edit; a nil field keeps the stored value.
type Input struct {
	Name           *string  `json:"name"`
	Format         *string  `json:"format"`
	URL            *string  `json:"url"`
	Token          *string  `json:"token"`
	AccountIDs     *[]int64 `json:"account_ids"`
	IncludeSender  *bool    `json:"include_sender"`
	IncludeSubject *bool    `json:"include_subject"`
	IncludeCode    *bool    `json:"include_code"`
	IncludeLink    *bool    `json:"include_link"`
	Enabled        *bool    `json:"enabled"`
}

// View is what the settings page sees: never the address or the token.
type View struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Format          string  `json:"format"`
	URLHint         string  `json:"url_hint"`
	HasToken        bool    `json:"has_token"`
	AccountIDs      []int64 `json:"account_ids"`
	IncludeSender   bool    `json:"include_sender"`
	IncludeSubject  bool    `json:"include_subject"`
	IncludeCode     bool    `json:"include_code"`
	IncludeLink     bool    `json:"include_link"`
	Enabled         bool    `json:"enabled"`
	Failures        int     `json:"failures"`
	LastError       string  `json:"last_error"`
	LastDeliveredAt int64   `json:"last_delivered_at"`
	CreatedAt       int64   `json:"created_at"`
	UpdatedAt       int64   `json:"updated_at"`
}

func view(t domain.PushTarget) View {
	ids := t.AccountIDs
	if ids == nil {
		ids = []int64{}
	}
	return View{
		ID: t.ID, Name: t.Name, Format: t.Format, URLHint: t.URLHint, HasToken: len(t.TokenCiphertext) > 0,
		AccountIDs: ids, IncludeSender: t.IncludeSender, IncludeSubject: t.IncludeSubject,
		IncludeCode: t.IncludeCode, IncludeLink: t.IncludeLink, Enabled: t.Enabled, Failures: t.Failures,
		LastError: t.LastError, LastDeliveredAt: t.LastDeliveredAt, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
}

// List returns every target, oldest first.
func (s *Service) List(ctx context.Context) ([]View, error) {
	targets, err := s.repo.ListPushTargets(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]View, 0, len(targets))
	for _, t := range targets {
		views = append(views, view(t))
	}
	return views, nil
}

// Export lists every target whole, its address and token in the clear, for a backup that is sealed at once. Create takes
// each back.
func (s *Service) Export(ctx context.Context) ([]Input, error) {
	targets, err := s.repo.ListPushTargets(ctx)
	if err != nil {
		return nil, err
	}
	inputs := make([]Input, 0, len(targets))
	for _, t := range targets {
		address, err := s.box.Open(t.URLCiphertext)
		if err != nil {
			return nil, err
		}
		text, ids := string(address), slices.Clone(t.AccountIDs)
		in := Input{Name: &t.Name, Format: &t.Format, URL: &text, AccountIDs: &ids, IncludeSender: &t.IncludeSender, IncludeSubject: &t.IncludeSubject,
			IncludeCode: &t.IncludeCode, IncludeLink: &t.IncludeLink, Enabled: &t.Enabled}
		if len(t.TokenCiphertext) > 0 {
			token, err := s.box.Open(t.TokenCiphertext)
			if err != nil {
				return nil, err
			}
			plain := string(token)
			in.Token = &plain
		}
		inputs = append(inputs, in)
	}
	return inputs, nil
}

// Create adds a target, on unless the input says otherwise.
func (s *Service) Create(ctx context.Context, in Input) (View, error) {
	existing, err := s.repo.ListPushTargets(ctx)
	if err != nil {
		return View{}, err
	}
	if len(existing) >= MaxTargets {
		return View{}, ports.Conflictf("%w: at most %d push targets", ErrTargetLimit, MaxTargets)
	}
	if in.Format == nil || in.URL == nil {
		return View{}, ports.Invalidf("format and url are required")
	}
	now := s.now().UnixMilli()
	t := domain.PushTarget{ID: newID(), Enabled: true, CreatedAt: now, UpdatedAt: now}
	if err := s.apply(&t, in, true); err != nil {
		return View{}, err
	}
	if err := s.repo.CreatePushTarget(ctx, t); err != nil {
		return View{}, err
	}
	created, err := s.repo.GetPushTarget(ctx, t.ID)
	if err != nil {
		return View{}, err
	}
	return view(created), nil
}

// Update edits a target. A new address on another host drops the stored token unless a token comes with it, so a
// credential is never sent somewhere it was not given for.
func (s *Service) Update(ctx context.Context, id string, in Input) (View, error) {
	t, err := s.repo.GetPushTarget(ctx, id)
	if err != nil {
		return View{}, err
	}
	if err := s.apply(&t, in, false); err != nil {
		return View{}, err
	}
	t.UpdatedAt = s.now().UnixMilli()
	updated, err := s.repo.UpdatePushTarget(ctx, t)
	if err != nil {
		return View{}, err
	}
	return view(updated), nil
}

// Delete removes a target.
func (s *Service) Delete(ctx context.Context, id string) error {
	return s.repo.DeletePushTarget(ctx, id)
}

func (s *Service) apply(t *domain.PushTarget, in Input, creating bool) error {
	if in.Format != nil {
		switch *in.Format {
		case FormatBark, FormatNtfy, FormatGotify, FormatJSON:
		default:
			return ports.Invalidf("format must be bark, ntfy, gotify or json")
		}
		if !creating && *in.Format != t.Format && in.URL == nil {
			return ports.Invalidf("changing the format needs the address again")
		}
		t.Format = *in.Format
	}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if utf8.RuneCountInString(name) > maxNameLen || strings.ContainsAny(name, "\r\n") {
			return ports.Invalidf("name is at most %d characters on one line", maxNameLen)
		}
		t.Name = name
	}
	if t.Name == "" {
		t.Name = defaultName(t.Format)
	}
	hostChanged := false
	if in.URL != nil {
		target, err := s.parseURL(t.Format, *in.URL)
		if err != nil {
			return err
		}
		if len(t.URLCiphertext) > 0 {
			if old, err := s.box.Open(t.URLCiphertext); err != nil || !sameOrigin(string(old), target.String()) {
				hostChanged = true
			}
		}
		sealed, err := s.box.Seal([]byte(target.String()))
		if err != nil {
			return err
		}
		t.URLCiphertext = sealed
		t.URLHint = urlHint(target)
	}
	switch {
	case in.Token != nil:
		token := strings.TrimSpace(*in.Token)
		if token == "" {
			t.TokenCiphertext = nil
			break
		}
		if t.Format == FormatBark {
			return ports.Invalidf("bark takes its key in the address, not a token")
		}
		if len(token) > maxTokenLen || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return ports.Invalidf("token is at most %d printable characters without spaces", maxTokenLen)
		}
		sealed, err := s.box.Seal([]byte(token))
		if err != nil {
			return err
		}
		t.TokenCiphertext = sealed
	case hostChanged || t.Format == FormatBark:
		t.TokenCiphertext = nil
	}
	if t.Format == FormatGotify && len(t.TokenCiphertext) == 0 {
		return ports.Invalidf("gotify needs an application token")
	}
	if in.AccountIDs != nil {
		ids := slices.Clone(*in.AccountIDs)
		if len(ids) > maxAccountIDs || slices.ContainsFunc(ids, func(id int64) bool { return id <= 0 }) {
			return ports.Invalidf("account_ids is at most %d positive ids", maxAccountIDs)
		}
		slices.Sort(ids)
		t.AccountIDs = slices.Compact(ids)
	}
	set := func(dst *bool, src *bool) {
		if src != nil {
			*dst = *src
		}
	}
	set(&t.IncludeSender, in.IncludeSender)
	set(&t.IncludeSubject, in.IncludeSubject)
	set(&t.IncludeCode, in.IncludeCode)
	set(&t.IncludeLink, in.IncludeLink)
	set(&t.Enabled, in.Enabled)
	return nil
}

func defaultName(format string) string {
	switch format {
	case FormatBark:
		return "Bark"
	case FormatNtfy:
		return "ntfy"
	case FormatGotify:
		return "Gotify"
	}
	return "Webhook"
}

// parseURL checks a target's address and returns the one notifications are posted to.
func (s *Service) parseURL(format, raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxURLLen || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, ports.Invalidf("url must be one http(s) address without spaces")
	}
	target, err := url.Parse(raw)
	if err != nil || target.Host == "" || target.Hostname() == "" {
		return nil, ports.Invalidf("url must be one http(s) address")
	}
	if target.User != nil || target.Fragment != "" {
		return nil, ports.Invalidf("url must not carry a user name, password or fragment")
	}
	switch strings.ToLower(target.Scheme) {
	case "https":
	case "http":
		if !s.allowPrivate {
			return nil, ports.Invalidf("%w: a public address must use https; plain http to a local address needs NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS", ErrInsecureURL)
		}
	default:
		return nil, ports.Invalidf("url must be an http(s) address")
	}
	target.Scheme = strings.ToLower(target.Scheme)
	path := strings.TrimRight(target.Path, "/")
	switch format {
	case FormatBark, FormatNtfy:
		// Bark's address ends in the device key and ntfy's in the topic: without one there is nowhere to post.
		if path == "" {
			return nil, ports.Invalidf("url must end in the bark key or the ntfy topic")
		}
		target.Path = path
	case FormatGotify:
		if !strings.HasSuffix(path, "/message") {
			path += "/message"
		}
		target.Path = path
	}
	target.RawPath = ""
	return target, nil
}

// urlHint names a target without its secret: the host, and the last three characters of a path long enough that
// they give nothing away.
func urlHint(target *url.URL) string {
	path := strings.Trim(target.Path, "/")
	if path == "" {
		return target.Host
	}
	if utf8.RuneCountInString(path) < 8 {
		return target.Host + "/••••"
	}
	runes := []rune(path)
	return target.Host + "/••••" + string(runes[len(runes)-3:])
}

func sameOrigin(a, b string) bool {
	left, err1 := url.Parse(a)
	right, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && strings.EqualFold(left.Scheme, right.Scheme) && strings.EqualFold(left.Host, right.Host)
}

func newID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// ValidID reports whether id has the shape newID makes, so a handler can refuse anything else before a lookup.
func ValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// Test sends a test notification to one target now and records the outcome as a delivery.
func (s *Service) Test(ctx context.Context, id string) error {
	t, err := s.repo.GetPushTarget(ctx, id)
	if err != nil {
		return err
	}
	note := Notification{Account: "NexusMail", Count: 1, Test: true}
	if t.IncludeSender {
		note.Sender = "NexusMail <test@example.com>"
	}
	if t.IncludeSubject {
		note.Subject = "测试通知"
	}
	if t.IncludeCode {
		note.Code = "123456"
	}
	if t.IncludeLink && s.publicURL != "" {
		note.Link = s.publicURL + "/"
	}
	reason := s.send(ctx, t, note)
	s.record(t, reason)
	if reason != "" {
		return &DeliveryError{Reason: reason}
	}
	return nil
}

// DeliveryError is a failed delivery's stable reason code (see reasonOf).
type DeliveryError struct{ Reason string }

func (e *DeliveryError) Error() string { return "push delivery failed: " + e.Reason }

// Publish takes an event from the mail sync without ever blocking it: a full queue drops the event.
func (s *Service) Publish(event ports.Event) {
	if event.Type != "NEW_EMAIL" && event.Type != "MESSAGE_UPDATED" {
		return
	}
	select {
	case s.events <- event:
	default:
		// Logged on the first drop and then every hundredth, so a burst cannot flood the log.
		if n := s.dropped.Add(1); n == 1 || n%100 == 0 {
			slog.Warn("push notification queue full; events dropped", "dropped", n)
		}
	}
}

// group is one account's arrivals waiting to become a notification.
type group struct {
	accountID int64
	count     int
	messages  []int64
	code      string
	due       time.Time
}

const maxGroupMessages = 50

// Run delivers notifications until ctx ends, then waits for deliveries in flight.
func (s *Service) Run(ctx context.Context) {
	var inflight sync.WaitGroup
	defer inflight.Wait()
	slots := make(chan struct{}, maxConcurrent)
	pending := map[int64]*group{}
	byMessage := map[int64]int64{}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	flush := func() {
		now := s.now()
		next := time.Time{}
		for account, g := range pending {
			if g.due.After(now) {
				if next.IsZero() || g.due.Before(next) {
					next = g.due
				}
				continue
			}
			delete(pending, account)
			for _, id := range g.messages {
				delete(byMessage, id)
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			inflight.Add(1)
			go func(g group) {
				defer func() { <-slots; inflight.Done() }()
				s.deliver(ctx, g)
			}(*g)
		}
		if !next.IsZero() {
			timer.Reset(next.Sub(now))
		}
	}
	for {
		select {
		case <-ctx.Done():
			// What is still waiting is dropped: a notification sent during shutdown could not record its outcome.
			return
		case <-timer.C:
			flush()
		case event := <-s.events:
			s.take(ctx, event, pending, byMessage)
			flush()
		}
	}
}

func (s *Service) take(ctx context.Context, event ports.Event, pending map[int64]*group, byMessage map[int64]int64) {
	data, ok := event.Data.(map[string]any)
	if !ok {
		return
	}
	code, _ := data["otp_code"].(string)
	messageID, hasMessage := number(data["message_id"])
	if event.Type == "MESSAGE_UPDATED" {
		// The body scan found a code in a message still waiting: it joins the notification, which need not wait
		// any longer.
		if account, ok := byMessage[messageID]; ok && hasMessage && code != "" {
			if g := pending[account]; g != nil {
				g.code = code
				g.due = s.now()
			}
		}
		return
	}
	accountID, ok := number(data["account_id"])
	if !ok {
		return
	}
	mailboxID, ok := number(data["mailbox_id"])
	if !ok {
		return
	}
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	mailbox, err := s.repo.GetMailbox(lookup, mailboxID)
	cancel()
	if err != nil || mailbox.Role != "inbox" {
		return
	}
	g := pending[accountID]
	if g == nil {
		g = &group{accountID: accountID, due: s.now().Add(s.delay)}
		pending[accountID] = g
	}
	if bulk, _ := data["bulk"].(bool); bulk {
		count, _ := number(data["count"])
		g.count += int(max(count, 0))
		return
	}
	if !hasMessage {
		return
	}
	g.count++
	if len(g.messages) < maxGroupMessages {
		g.messages = append(g.messages, messageID)
		byMessage[messageID] = accountID
	}
	if code != "" {
		g.code = code
		g.due = s.now()
	}
}

func number(value any) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), true
	}
	return 0, false
}

func (s *Service) deliver(ctx context.Context, g group) {
	if g.count == 0 {
		return
	}
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	targets, err := s.repo.ListPushTargets(read)
	cancel()
	if err != nil {
		slog.Warn("push notification: list targets", "error", err)
		return
	}
	var chosen []domain.PushTarget
	for _, t := range targets {
		if t.Enabled && (len(t.AccountIDs) == 0 || slices.Contains(t.AccountIDs, g.accountID)) {
			chosen = append(chosen, t)
		}
	}
	if len(chosen) == 0 {
		return
	}
	read, cancel = context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	note := Notification{Count: g.count, Code: g.code}
	if account, err := s.repo.GetAccount(read, g.accountID); err == nil {
		note.Account = account.Email
		if account.DisplayName != "" {
			note.Account = account.DisplayName
		}
	}
	if len(g.messages) > 0 {
		if message, _, err := s.repo.GetMessage(read, g.messages[len(g.messages)-1]); err == nil {
			note.Sender = message.Sender
			note.Subject = message.Subject
		}
	}
	if s.publicURL != "" {
		note.Link = s.publicURL + "/"
	}
	for _, t := range chosen {
		if !s.allow(t.ID) {
			slog.Warn("push notification rate limited", "target", t.ID)
			continue
		}
		reason := s.send(ctx, t, note.For(t))
		s.record(t, reason)
	}
}

// allow reports whether a target has room for one more notification this minute.
func (s *Service) allow(id string) bool {
	now := s.now()
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	recent := s.rate[id][:0]
	for _, at := range s.rate[id] {
		if now.Sub(at) < time.Minute {
			recent = append(recent, at)
		}
	}
	if len(recent) >= perTargetPerMinute {
		s.rate[id] = recent
		return false
	}
	s.rate[id] = append(recent, now)
	return true
}

func (s *Service) send(ctx context.Context, t domain.PushTarget, note Notification) string {
	rawURL, err := s.box.Open(t.URLCiphertext)
	if err != nil {
		return ReasonStoredSecret
	}
	var token string
	if len(t.TokenCiphertext) > 0 {
		raw, err := s.box.Open(t.TokenCiphertext)
		if err != nil {
			return ReasonStoredSecret
		}
		token = string(raw)
	}
	sendCtx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()
	req, err := buildRequest(sendCtx, t.Format, string(rawURL), token, note)
	if err != nil {
		return ReasonConnect
	}
	return deliverRequest(s.client, req)
}

func (s *Service) record(t domain.PushTarget, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	paused, err := s.repo.RecordPushDelivery(ctx, t.ID, t.Revision, reason, s.now().UnixMilli(), PauseAfter)
	switch {
	case err != nil:
		slog.Warn("push notification: record delivery", "target", t.ID, "error", err)
	case paused:
		slog.Warn("push target paused after repeated failures", "target", t.ID, "reason", reason)
	case reason != "":
		slog.Info("push delivery failed", "target", t.ID, "reason", reason)
	}
}

var (
	// ErrTargetLimit is a create past MaxTargets.
	ErrTargetLimit = errors.New("push target limit reached")
	// ErrInsecureURL is a plain-http address the deployment does not allow.
	ErrInsecureURL = errors.New("push address must use https")
)

// errBlocked marks a dial refused by the address rules.
var errBlocked = errors.New("push target address blocked")
