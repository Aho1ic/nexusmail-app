package pushnotify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// fakeRepo keeps targets in memory and answers the lookups the delivery makes.
type fakeRepo struct {
	mu        sync.Mutex
	targets   []domain.PushTarget
	mailboxes map[int64]domain.Mailbox
	accounts  map[int64]domain.Account
	messages  map[int64]domain.Message
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		mailboxes: map[int64]domain.Mailbox{10: {ID: 10, AccountID: 1, Role: "inbox"}, 11: {ID: 11, AccountID: 1, Role: "junk"}, 20: {ID: 20, AccountID: 2, Role: "inbox"}},
		accounts:  map[int64]domain.Account{1: {ID: 1, Email: "me@example.com", DisplayName: "Work"}, 2: {ID: 2, Email: "home@example.com"}},
		messages:  map[int64]domain.Message{},
	}
}

func (r *fakeRepo) ListPushTargets(context.Context) ([]domain.PushTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.targets), nil
}

func (r *fakeRepo) GetPushTarget(_ context.Context, id string) (domain.PushTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.targets {
		if t.ID == id {
			return t, nil
		}
	}
	return domain.PushTarget{}, ports.NotFoundf("push target not found")
}

func (r *fakeRepo) CreatePushTarget(_ context.Context, t domain.PushTarget) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Revision = 1
	r.targets = append(r.targets, t)
	return nil
}

func (r *fakeRepo) UpdatePushTarget(_ context.Context, t domain.PushTarget) (domain.PushTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.targets {
		if r.targets[i].ID == t.ID {
			if t.Enabled && !r.targets[i].Enabled {
				t.Failures, t.LastError = 0, ""
			}
			t.Revision = r.targets[i].Revision + 1
			r.targets[i] = t
			return t, nil
		}
	}
	return domain.PushTarget{}, ports.NotFoundf("push target not found")
}

func (r *fakeRepo) DeletePushTarget(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = slices.DeleteFunc(r.targets, func(t domain.PushTarget) bool { return t.ID == id })
	return nil
}

func (r *fakeRepo) RecordPushDelivery(_ context.Context, id string, revision int64, errText string, at int64, pauseAfter int) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.targets {
		t := &r.targets[i]
		if t.ID != id || t.Revision != revision || !t.Enabled {
			continue
		}
		if errText == "" {
			t.Failures, t.LastError, t.LastDeliveredAt = 0, "", at
			return false, nil
		}
		t.Failures++
		t.LastError = errText
		if t.Failures >= pauseAfter {
			t.Enabled = false
			return true, nil
		}
	}
	return false, nil
}

func (r *fakeRepo) GetAccount(_ context.Context, id int64) (domain.Account, error) {
	return r.accounts[id], nil
}

func (r *fakeRepo) GetMailbox(_ context.Context, id int64) (domain.Mailbox, error) {
	mailbox, ok := r.mailboxes[id]
	if !ok {
		return domain.Mailbox{}, ports.NotFoundf("mailbox")
	}
	return mailbox, nil
}

func (r *fakeRepo) GetMessage(_ context.Context, id int64) (domain.Message, []domain.Attachment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.messages[id], nil, nil
}

// plainBox "seals" by prefixing, so a test can tell sealed bytes from the plaintext.
type plainBox struct{}

func (plainBox) Seal(p []byte) ([]byte, error) { return append([]byte("sealed:"), p...), nil }
func (plainBox) Open(p []byte) ([]byte, error) {
	if !strings.HasPrefix(string(p), "sealed:") {
		return nil, errors.New("not sealed")
	}
	return p[len("sealed:"):], nil
}

// recorder is the Doer: it keeps every request and answers with status.
type recorder struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	status   int
	sent     chan struct{}
}

func newRecorder() *recorder { return &recorder{status: http.StatusOK, sent: make(chan struct{}, 64)} }

func (r *recorder) Do(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.bodies = append(r.bodies, string(body))
	status := r.status
	r.mu.Unlock()
	r.sent <- struct{}{}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func (r *recorder) wait(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-r.sent:
		case <-time.After(3 * time.Second):
			t.Fatalf("waited for %d notifications", n)
		}
	}
}

func (r *recorder) none(t *testing.T) {
	t.Helper()
	select {
	case <-r.sent:
		t.Fatal("a notification was sent")
	case <-time.After(150 * time.Millisecond):
	}
}

func newTestService(t *testing.T) (*Service, *fakeRepo, *recorder) {
	t.Helper()
	repo := newFakeRepo()
	svc := New(repo, plainBox{}, "https://mail.example.com/", false)
	rec := newRecorder()
	svc.client = rec
	svc.delay = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("Run did not return after its context ended")
		}
	})
	return svc, repo, rec
}

func ptr[T any](v T) *T { return &v }

func mustCreate(t *testing.T, svc *Service, in Input) View {
	t.Helper()
	view, err := svc.Create(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func newMail(id, account, mailbox int64, code string) ports.Event {
	data := map[string]any{"message_id": id, "account_id": account, "mailbox_id": mailbox}
	if code != "" {
		data["otp_code"] = code
	}
	return ports.Event{Type: "NEW_EMAIL", Data: data}
}

func TestArrivalsForOneAccountBecomeOneNotification(t *testing.T) {
	svc, repo, rec := newTestService(t)
	mustCreate(t, svc, Input{Format: ptr(FormatBark), URL: ptr("https://api.day.app/KEY1234567")})
	repo.messages[3] = domain.Message{ID: 3, Subject: "Invoice", Sender: "Shop <shop@example.com>"}
	svc.Publish(newMail(1, 1, 10, ""))
	svc.Publish(newMail(2, 1, 10, ""))
	svc.Publish(newMail(3, 1, 10, ""))
	svc.Publish(ports.Event{Type: "NEW_EMAIL", Data: map[string]any{"bulk": true, "count": 4, "account_id": int64(1), "mailbox_id": int64(10)}})
	// Junk is not notified, and neither is an event the push service does not handle.
	svc.Publish(newMail(4, 1, 11, ""))
	svc.Publish(ports.Event{Type: "ACCOUNT_STATUS", Data: map[string]any{"account_id": int64(1)}})
	rec.wait(t, 1)
	rec.none(t)
	var payload map[string]any
	if err := json.Unmarshal([]byte(rec.bodies[0]), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["title"] != "Work · 7 封新邮件" || payload["body"] != "收到新邮件" || payload["group"] != "NexusMail" {
		t.Fatalf("payload = %v", payload)
	}
	// Nothing about the mail itself goes out unless it was turned on.
	if strings.Contains(rec.bodies[0], "Invoice") || strings.Contains(rec.bodies[0], "shop@") || payload["url"] != nil {
		t.Fatalf("payload carries more than it was allowed: %s", rec.bodies[0])
	}
	if rec.requests[0].URL.String() != "https://api.day.app/KEY1234567" {
		t.Fatalf("posted to %s", rec.requests[0].URL)
	}
}

func TestNotificationCarriesWhatTheTargetAllows(t *testing.T) {
	svc, repo, rec := newTestService(t)
	mustCreate(t, svc, Input{
		Format: ptr(FormatBark), URL: ptr("https://api.day.app/KEY1234567"), IncludeSender: ptr(true), IncludeSubject: ptr(true),
		IncludeCode: ptr(true), IncludeLink: ptr(true),
	})
	repo.messages[7] = domain.Message{ID: 7, Subject: "Your code", Sender: "Bank <no-reply@bank.example>"}
	svc.Publish(newMail(7, 1, 10, ""))
	// The body scan finds the code a moment later; it joins the waiting notification.
	svc.Publish(ports.Event{Type: "MESSAGE_UPDATED", Data: map[string]any{"message_id": int64(7), "otp_code": "482913"}})
	rec.wait(t, 1)
	var payload map[string]any
	_ = json.Unmarshal([]byte(rec.bodies[0]), &payload)
	body, _ := payload["body"].(string)
	if !strings.HasPrefix(body, "验证码 482913") || !strings.Contains(body, "Your code") || !strings.Contains(body, "发件人：Bank") {
		t.Fatalf("body = %q", body)
	}
	if payload["copy"] != "482913" || payload["url"] != "https://mail.example.com/" {
		t.Fatalf("payload = %v", payload)
	}
}

func TestTargetsOnlyHearTheirAccounts(t *testing.T) {
	svc, _, rec := newTestService(t)
	mustCreate(t, svc, Input{Format: ptr(FormatJSON), URL: ptr("https://hooks.example.com/a"), AccountIDs: ptr([]int64{2})})
	// A code makes a notification go at once, so "nothing was sent" is decided within none's wait.
	svc.Publish(newMail(1, 1, 10, "1"))
	rec.none(t)
	svc.Publish(newMail(2, 2, 20, "123456"))
	rec.wait(t, 1)
	var payload map[string]any
	_ = json.Unmarshal([]byte(rec.bodies[0]), &payload)
	if payload["event"] != "new_mail" || payload["account"] != "home@example.com" || payload["count"] != float64(1) || payload["code"] != nil {
		t.Fatalf("payload = %v", payload)
	}
}

func TestFormatsAreWhatEachServiceExpects(t *testing.T) {
	ctx := context.Background()
	note := Notification{Account: "Work", Count: 2, Subject: "Hi", Link: "https://mail.example.com/"}
	ntfy, err := buildRequest(ctx, FormatNtfy, "https://ntfy.example.com/topic", "tk", note)
	if err != nil {
		t.Fatal(err)
	}
	title := strings.TrimSuffix(strings.TrimPrefix(ntfy.Header.Get("Title"), "=?UTF-8?B?"), "?=")
	decoded, _ := base64.StdEncoding.DecodeString(title)
	if string(decoded) != "Work · 2 封新邮件" || ntfy.Header.Get("Authorization") != "Bearer tk" || ntfy.Header.Get("Click") != note.Link {
		t.Fatalf("ntfy headers = %v", ntfy.Header)
	}
	gotify, _ := buildRequest(ctx, FormatGotify, "https://gotify.example.com/message", "app-token", note)
	body, _ := io.ReadAll(gotify.Body)
	if gotify.Header.Get("X-Gotify-Key") != "app-token" || !strings.Contains(string(body), `"client::notification"`) {
		t.Fatalf("gotify = %v %s", gotify.Header, body)
	}
}

func TestSettingsAreChecked(t *testing.T) {
	svc, repo, _ := newTestService(t)
	ctx := context.Background()
	for name, in := range map[string]Input{
		"plain http":        {Format: ptr(FormatNtfy), URL: ptr("http://ntfy.example.com/t")},
		"no bark key":       {Format: ptr(FormatBark), URL: ptr("https://api.day.app/")},
		"credentials":       {Format: ptr(FormatJSON), URL: ptr("https://user:pass@hooks.example.com/")},
		"other scheme":      {Format: ptr(FormatJSON), URL: ptr("ftp://hooks.example.com/")},
		"unknown format":    {Format: ptr("slack"), URL: ptr("https://hooks.example.com/")},
		"gotify, no token":  {Format: ptr(FormatGotify), URL: ptr("https://gotify.example.com")},
		"bark with a token": {Format: ptr(FormatBark), URL: ptr("https://api.day.app/KEY1234567"), Token: ptr("x")},
		"token with spaces": {Format: ptr(FormatNtfy), URL: ptr("https://ntfy.sh/t"), Token: ptr("a b")},
		"bad account id":    {Format: ptr(FormatJSON), URL: ptr("https://hooks.example.com/"), AccountIDs: ptr([]int64{0})},
	} {
		if _, err := svc.Create(ctx, in); !errors.Is(err, ports.ErrInvalidInput) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := svc.Create(ctx, Input{Format: ptr(FormatNtfy), URL: ptr("http://ntfy.example.com/t")}); !errors.Is(err, ErrInsecureURL) {
		t.Errorf("plain http: err = %v", err)
	}
	gotify := mustCreate(t, svc, Input{Format: ptr(FormatGotify), URL: ptr("https://gotify.example.com/"), Token: ptr("app")})
	stored, _ := repo.GetPushTarget(ctx, gotify.ID)
	if url, _ := (plainBox{}).Open(stored.URLCiphertext); string(url) != "https://gotify.example.com/message" {
		t.Fatalf("gotify url = %s", url)
	}
	if gotify.Name != "Gotify" || !gotify.HasToken || gotify.URLHint != "gotify.example.com/••••" {
		t.Fatalf("gotify = %#v", gotify)
	}

	ntfy := mustCreate(t, svc, Input{Format: ptr(FormatNtfy), URL: ptr("https://ntfy.sh/private-topic"), Token: ptr("tk")})
	// A new address on another host drops the token, so it is never sent where it was not given for.
	moved, err := svc.Update(ctx, ntfy.ID, Input{URL: ptr("https://ntfy.example.org/private-topic")})
	if err != nil || moved.HasToken {
		t.Fatalf("moved = %#v err=%v", moved, err)
	}
	if _, err := svc.Update(ctx, ntfy.ID, Input{Format: ptr(FormatJSON)}); !errors.Is(err, ports.ErrInvalidInput) {
		t.Fatalf("format change without an address: err = %v", err)
	}
	for range MaxTargets - 2 {
		mustCreate(t, svc, Input{Format: ptr(FormatJSON), URL: ptr("https://hooks.example.com/")})
	}
	if _, err := svc.Create(ctx, Input{Format: ptr(FormatJSON), URL: ptr("https://hooks.example.com/")}); !errors.Is(err, ErrTargetLimit) {
		t.Fatalf("over the limit: err = %v", err)
	}
}

func TestRepeatedFailuresPauseATarget(t *testing.T) {
	svc, repo, rec := newTestService(t)
	rec.status = http.StatusInternalServerError
	target := mustCreate(t, svc, Input{Format: ptr(FormatJSON), URL: ptr("https://hooks.example.com/")})
	paused := func() domain.PushTarget {
		deadline := time.Now().Add(3 * time.Second)
		for {
			stored, _ := repo.GetPushTarget(context.Background(), target.ID)
			if !stored.Enabled || time.Now().After(deadline) {
				return stored
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for i := range PauseAfter {
		svc.Publish(newMail(int64(100+i), 1, 10, "1"))
		rec.wait(t, 1)
		// Each outcome is recorded before the next arrival, as it is when mail comes minutes apart.
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if stored, _ := repo.GetPushTarget(context.Background(), target.ID); stored.Failures == i+1 {
				break
			}
		}
	}
	stored := paused()
	if stored.Enabled || stored.Failures != PauseAfter || stored.LastError != "http_500" {
		t.Fatalf("stored = %#v", stored)
	}
	svc.Publish(newMail(200, 1, 10, "1"))
	rec.none(t)
	// Turning it on again starts from a clean count.
	again, err := svc.Update(context.Background(), target.ID, Input{Enabled: ptr(true)})
	if err != nil || !again.Enabled || again.Failures != 0 || again.LastError != "" {
		t.Fatalf("again = %#v err=%v", again, err)
	}
}

func TestPublishNeverBlocksTheSync(t *testing.T) {
	svc := New(newFakeRepo(), plainBox{}, "", false)
	done := make(chan struct{})
	go func() {
		for i := range cap(svc.events) * 2 {
			svc.Publish(newMail(int64(i), 1, 10, ""))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked with nobody reading")
	}
}

func TestAddressRules(t *testing.T) {
	public, local := "93.184.216.34:443", "192.168.1.20:80"
	if err := dialControl(false, false)("tcp", public, nil); err != nil {
		t.Errorf("https to a public address: %v", err)
	}
	if err := dialControl(false, false)("tcp", local, nil); !errors.Is(err, errBlocked) {
		t.Errorf("a local address without allowPrivate: %v", err)
	}
	if err := dialControl(true, true)("tcp", public, nil); !errors.Is(err, errInsecure) {
		t.Errorf("plain http to a public address: %v", err)
	}
	if err := dialControl(true, true)("tcp", local, nil); err != nil {
		t.Errorf("plain http to a local address with allowPrivate: %v", err)
	}
	if err := dialControl(false, false)("tcp", "[::1]:443", nil); !errors.Is(err, errBlocked) {
		t.Errorf("loopback: %v", err)
	}
}

func TestRealClientKeepsToTheRules(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "https://elsewhere.example.com/", http.StatusFound)
		}
	}))
	defer server.Close()
	send := func(allowPrivate bool, path string) string {
		req, _ := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader("{}"))
		return deliverRequest(NewClient(allowPrivate), req)
	}
	if reason := send(false, "/"); reason != ReasonBlocked {
		t.Errorf("a local server without allowPrivate: %q", reason)
	}
	if reason := send(true, "/"); reason != "" {
		t.Errorf("a local server with allowPrivate: %q", reason)
	}
	if reason := send(true, "/moved"); reason != ReasonRedirect {
		t.Errorf("a redirect: %q", reason)
	}
}
