//go:build sqlite_fts5

package tempmail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider/notify"
	smtpprovider "nexusmail/internal/provider/smtp"
	"nexusmail/internal/repository/sqlite"
	"nexusmail/internal/service/send"
)

// flakyTelegram fails for some chats, as often as is said for each.
type flakyTelegram struct {
	failures map[int64]int
	err      error
	sent     []int64
	tries    int
}

func (f *flakyTelegram) SendMessage(_ context.Context, _ string, chatID int64, _ string) error {
	f.tries++
	if f.failures[chatID] > 0 {
		f.failures[chatID]--
		return f.err
	}
	f.sent = append(f.sent, chatID)
	return nil
}

type flakyForwarder struct {
	errs  []error
	tries int
}

func (f *flakyForwarder) Forward(context.Context, send.ForwardInput) error {
	f.tries++
	if f.tries <= len(f.errs) {
		return f.errs[f.tries-1]
	}
	return nil
}

type retryFixture struct {
	*testing.T
	pe       *PolicyEngine
	repo     *sqlite.Store
	msg      domain.TempMessage
	policy   domain.MailPolicy
	telegram *flakyTelegram
	forward  *flakyForwarder
	webhook  *recordingWebhook
}

func newRetryFixture(t *testing.T, actions string) *retryFixture {
	t.Helper()
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("From: sender@remote.test\r\nTo: p.retry@retry.test\r\nSubject: code\r\n\r\n482913\r\n")
	digest := sha256.Sum256(raw)
	blob, err := blobStore.Put(ctx, bytes.NewReader(raw), "durable")
	if err != nil {
		t.Fatal(err)
	}
	f := &retryFixture{T: t, repo: repo, telegram: &flakyTelegram{failures: map[int64]int{}, err: notify.StatusError(http.StatusBadGateway)}, forward: &flakyForwarder{}, webhook: &recordingWebhook{}}
	f.msg = addSeededMessage(t, repo, blobStore, "retry", digest[:], blob.ID)
	f.pe = NewPolicyEngine(repo, repo, repo, nil, blobStore, f.forward, box, "inst", false)
	f.pe.telegram, f.pe.webhook = f.telegram, f.webhook
	f.pe.KeepRetries(repo, repo)
	f.policy = domain.MailPolicy{Name: "all three", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`, ActionsJSON: actions}
	if err := repo.CreateMailPolicy(ctx, &f.policy); err != nil {
		t.Fatal(err)
	}
	return f
}

const retryActions = `[
	{"id":"f1","type":"forward","config":{"account_id":7,"to":["final@elsewhere.test"],"mode":"attach_original"}},
	{"id":"t1","type":"telegram","config":{"chat_ids":[11,22],"message":"{{subject}}"}},
	{"id":"w1","type":"webhook","config":{"url":"https://hooks.example.test/x","method":"POST","body_type":"json","body":"{}"}}
]`

// waiting is everything kept, whenever it is due.
func (f *retryFixture) waiting() []domain.PolicyRetry {
	f.Helper()
	retries, err := f.repo.DuePolicyRetries(context.Background(), time.Now().Add(1000*time.Hour).UnixMilli(), 100)
	if err != nil {
		f.Fatal(err)
	}
	return retries
}

// later runs what is due by then.
func (f *retryFixture) later(after time.Duration) {
	f.pe.retryDue(context.Background(), context.Background(), time.Now().Add(after))
}

func (f *retryFixture) log() string {
	f.Helper()
	page, err := f.repo.ListGatewayLogs(context.Background(), ports.GatewayLogFilter{Module: "policy", Limit: 100})
	if err != nil {
		f.Fatal(err)
	}
	var lines []string
	for _, line := range page.Items {
		lines = append(lines, line.Action+" "+line.Status+": "+line.Message)
	}
	return strings.Join(lines, "\n")
}

func TestARetryDoesOnlyWhatFailed(t *testing.T) {
	f := newRetryFixture(t, retryActions)
	f.telegram.failures[22] = 2
	f.pe.processMessage(context.Background(), f.msg)
	if f.forward.tries != 1 || len(f.webhook.cfgs) != 1 || fmt.Sprint(f.telegram.sent) != "[11]" {
		t.Fatalf("first run: forwards %d, webhooks %d, chats %v", f.forward.tries, len(f.webhook.cfgs), f.telegram.sent)
	}
	if kept := f.waiting(); len(kept) != 1 || kept[0].ActionID != "t1" || kept[0].Target != "22" || kept[0].Attempts != 1 {
		t.Fatalf("kept = %+v", kept)
	}
	f.later(30 * time.Second)
	if f.telegram.tries != 2 {
		t.Fatalf("tried before it was due: %d", f.telegram.tries)
	}
	f.later(2 * time.Minute)
	if kept := f.waiting(); f.telegram.tries != 3 || len(kept) != 1 || kept[0].Attempts != 2 {
		t.Fatalf("after the second failure: tries %d, kept %+v", f.telegram.tries, kept)
	}
	f.later(10 * time.Minute)
	if len(f.waiting()) != 0 || fmt.Sprint(f.telegram.sent) != "[11 22]" {
		t.Fatalf("after success: kept %v, chats %v", f.waiting(), f.telegram.sent)
	}
	f.later(100 * time.Hour)
	if f.forward.tries != 1 || len(f.webhook.cfgs) != 1 || f.telegram.tries != 4 {
		t.Fatalf("something was done again: forwards %d, webhooks %d, telegram %d", f.forward.tries, len(f.webhook.cfgs), f.telegram.tries)
	}
	log := f.log()
	for _, want := range []string{"telegram failed: telegram request failed with status 502; next try in 1 min", "status 502 (try 2); next try in 5 min", "telegram ok: Chat 22 notified (try 3)", "forward ok: Forwarded successfully"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}
}

func TestWhatWasRefusedIsNotTriedAgain(t *testing.T) {
	f := newRetryFixture(t, retryActions)
	f.telegram.failures[11], f.telegram.failures[22], f.telegram.err = 9, 9, notify.StatusError(http.StatusForbidden)
	f.webhook.status = http.StatusNotFound
	f.forward.errs = []error{fmt.Errorf("smtp unknown delivery outcome: %w", &smtpprovider.DeliveryError{Stage: "data", Unknown: true, Temporary: true})}
	f.pe.processMessage(context.Background(), f.msg)
	if kept := f.waiting(); len(kept) != 0 {
		t.Fatalf("kept = %+v", kept)
	}
	if log := f.log(); strings.Contains(log, "next try") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestItGivesUpInTheEnd(t *testing.T) {
	f := newRetryFixture(t, `[{"id":"w1","type":"webhook","config":{"url":"https://hooks.example.test/x","method":"POST","body":"x"}}]`)
	f.webhook.status = http.StatusServiceUnavailable
	f.pe.processMessage(context.Background(), f.msg)
	for range 20 {
		f.later(1000 * time.Hour)
	}
	if got, want := len(f.webhook.cfgs), len(policyRetryWaits)+1; got != want || len(f.waiting()) != 0 {
		t.Fatalf("tries = %d, want %d; kept %v", got, want, f.waiting())
	}
	if !strings.Contains(f.log(), "HTTP 503 (try 6); given up") {
		t.Fatalf("log:\n%s", f.log())
	}
	// The receiver can tell that they were all one delivery.
	for _, config := range f.webhook.cfgs {
		if len(config.DeliveryID) != 32 || config.DeliveryID != f.webhook.cfgs[0].DeliveryID {
			t.Fatalf("delivery ids: %q and %q", f.webhook.cfgs[0].DeliveryID, config.DeliveryID)
		}
	}
}

func TestARetryGoesByThePolicyAsItIsNow(t *testing.T) {
	ctx := context.Background()
	for _, change := range []struct {
		name  string
		apply func(*retryFixture)
		tries int
		log   string
	}{
		{"switched off", func(f *retryFixture) {
			f.policy.Enabled = false
			if err := f.repo.UpdateMailPolicy(ctx, &f.policy, f.policy.Revision); err != nil {
				f.Fatal(err)
			}
		}, 1, "switched off; not tried again"},
		{"the chat taken out", func(f *retryFixture) {
			f.policy.ActionsJSON = `[{"id":"t1","type":"telegram","config":{"chat_ids":[33],"message":"x"}}]`
			if err := f.repo.UpdateMailPolicy(ctx, &f.policy, f.policy.Revision); err != nil {
				f.Fatal(err)
			}
		}, 1, "switched off; not tried again"},
		{"deleted", func(f *retryFixture) {
			if err := f.repo.DeleteMailPolicy(ctx, f.policy.ID); err != nil {
				f.Fatal(err)
			}
		}, 1, ""},
		{"the message deleted", func(f *retryFixture) {
			if err := f.repo.DeleteTempMessage(ctx, f.msg.ID); err != nil {
				f.Fatal(err)
			}
		}, 1, ""},
	} {
		t.Run(change.name, func(t *testing.T) {
			f := newRetryFixture(t, `[{"id":"t1","type":"telegram","config":{"chat_ids":[22],"message":"x"}}]`)
			f.telegram.failures[22] = 9
			f.pe.processMessage(ctx, f.msg)
			if len(f.waiting()) != 1 {
				t.Fatal("nothing kept")
			}
			change.apply(f)
			f.later(time.Hour)
			if f.telegram.tries != change.tries || len(f.waiting()) != 0 || !strings.Contains(f.log(), change.log) {
				t.Fatalf("tries %d, kept %v, log:\n%s", f.telegram.tries, f.waiting(), f.log())
			}
		})
	}
}

// The server went down in the middle of a try: a notification is tried again, a forward is not.
func TestAnInterruptedForwardIsNotSentTwice(t *testing.T) {
	ctx := context.Background()
	f := newRetryFixture(t, retryActions)
	f.telegram.failures[11] = 1
	f.forward.errs = []error{&smtpprovider.DeliveryError{Stage: "connect", Temporary: true}}
	f.pe.processMessage(ctx, f.msg)
	kept := f.waiting()
	if len(kept) != 2 {
		t.Fatalf("kept = %+v", kept)
	}
	for _, retry := range kept {
		if err := f.repo.StartPolicyRetry(ctx, retry.ID, 1); err != nil {
			t.Fatal(err)
		}
	}
	f.later(time.Hour)
	if f.forward.tries != 1 {
		t.Fatal("one that is under way was tried beside itself")
	}
	f.pe.settleInterrupted(ctx)
	f.later(time.Hour)
	if f.forward.tries != 1 || fmt.Sprint(f.telegram.sent) != "[22 11]" || len(f.waiting()) != 0 {
		t.Fatalf("forwards %d, chats %v, kept %v", f.forward.tries, f.telegram.sent, f.waiting())
	}
	if !strings.Contains(f.log(), "it may have gone out") {
		t.Fatalf("log:\n%s", f.log())
	}
}

func TestOnlySoManyWait(t *testing.T) {
	f := newRetryFixture(t, retryActions)
	ctx := context.Background()
	retry := domain.PolicyRetry{MessageID: f.msg.ID, PolicyID: f.policy.ID, ActionID: "t1", Attempts: 1}
	for i, want := range []bool{true, true, false} {
		retry.Target = fmt.Sprint(i)
		if kept, err := f.repo.AddPolicyRetry(ctx, retry, 2); err != nil || kept != want {
			t.Fatalf("%d: %v, %v", i, kept, err)
		}
	}
}

func TestWhatMayPass(t *testing.T) {
	for _, test := range []struct {
		status int
		err    error
		want   bool
	}{
		{500, nil, true}, {503, nil, true}, {429, nil, true}, {408, nil, true}, {400, nil, false}, {401, nil, false}, {404, nil, false}, {302, nil, false},
		{0, errors.New("connection reset"), true}, {0, context.DeadlineExceeded, true}, {0, notify.StatusError(502), true}, {0, notify.StatusError(400), false},
		{0, fmt.Errorf("Post: %w", notify.ErrPrivateIPBlocked), false}, {0, &url.Error{Op: "parse", URL: "::", Err: errors.New("bad")}, false},
	} {
		if got := notify.MayPass(test.status, test.err); got != test.want {
			t.Errorf("MayPass(%d, %v) = %v", test.status, test.err, got)
		}
	}
	for err, want := range map[error]bool{
		nil: false, ports.NotFoundf("account_missing"): false, ports.Invalidf("too large"): false, context.Canceled: true,
		fmt.Errorf("resolve oauth token: %w", errors.New("timeout")):               true,
		&smtpprovider.DeliveryError{Stage: "connect", Temporary: true}:             true,
		&smtpprovider.DeliveryError{Stage: "auth", Code: 535}:                      false,
		&smtpprovider.DeliveryError{Stage: "data", Temporary: true, Unknown: true}: false,
	} {
		if got := send.ForwardMayPass(err); got != want {
			t.Errorf("ForwardMayPass(%v) = %v", err, got)
		}
	}
}
