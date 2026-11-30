package gatewayv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/control/internalapi"
)

// Review round 2, S02: a Live Activity is tied to the session that registered it. Ending that session (Control's
// session.end) ends the activity with a neutral push only, while another device's activity for the same mailbox
// keeps updating; and a late failure for an old registration does not remove a newer one.

const (
	tokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// pushesTo returns what was sent to one token, waiting for at least n.
func (f *fakeLiveSender) pushesTo(t *testing.T, token string, n int) []recordedPush {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		var out []recordedPush
		for _, push := range f.pushes {
			if push.token == token {
				out = append(out, push)
			}
		}
		f.mu.Unlock()
		if len(out) >= n || time.Now().After(deadline) {
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newSessionLive(now time.Time) (*LiveActivities, *fakeLiveSender) {
	sender := &fakeLiveSender{done: make(chan struct{}, 64)}
	live := NewLiveActivities(sender, func() time.Time { return now })
	live.after = func(time.Duration, func()) *time.Timer { return time.NewTimer(time.Hour) }
	return live, sender
}

func TestEndingASessionEndsOnlyItsLiveActivity(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	live, sender := newSessionLive(now)
	mailbox := testMailbox(now)
	live.RegisterFor(mailbox, LiveActivityCredential{Session: "session-a"}, tokenA, "production", LiveActivityState{})
	live.RegisterFor(mailbox, LiveActivityCredential{Session: "session-b"}, tokenB, "production", LiveActivityState{})

	mailbox.AcceptedMessageCount = 1
	live.Arrived(mailbox, `"Bank" <noreply@bank.example>`, "111111")
	if len(sender.pushesTo(t, tokenA, 1)) != 1 || len(sender.pushesTo(t, tokenB, 1)) != 1 {
		t.Fatal("both devices' activities should get the code while both sessions are live")
	}

	live.EndSessions("owner", []string{"session-a"})
	ended := sender.pushesTo(t, tokenA, 2)
	if len(ended) != 2 {
		t.Fatalf("pushes to A = %d, want the code and then an end", len(ended))
	}
	aps := ended[1].payload["aps"].(map[string]any)
	state := aps["content-state"].(map[string]any)
	if aps["event"] != "end" || aps["alert"] != nil || state["code"] != nil || state["latestSender"] != nil {
		t.Fatalf("the revoked session's end push = %v; want an end with no code, sender or alert", aps)
	}

	mailbox.AcceptedMessageCount = 2
	live.Arrived(mailbox, `"Bank" <noreply@bank.example>`, "222222")
	toB := sender.pushesTo(t, tokenB, 2)
	if len(toB) != 2 || toB[1].payload["aps"].(map[string]any)["content-state"].(map[string]any)["code"] != "222222" {
		t.Fatalf("the other device's activity stopped updating: %v", toB)
	}
	time.Sleep(50 * time.Millisecond)
	if got := len(sender.pushesTo(t, tokenA, 0)); got != 2 {
		t.Fatalf("the revoked session's activity got %d pushes, want no new code after its end", got)
	}
}

func TestEndingAnotherOwnersSessionEndsNothing(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	live, sender := newSessionLive(now)
	mailbox := testMailbox(now)
	live.RegisterFor(mailbox, LiveActivityCredential{Session: "session-a"}, tokenA, "production", LiveActivityState{})
	live.EndSessions("someone-else", []string{"session-a"})
	live.EndSessions("owner", []string{""})
	time.Sleep(50 * time.Millisecond)
	if got := sender.pushesTo(t, tokenA, 0); len(got) != 0 {
		t.Fatalf("pushes = %v; another owner's session end, or an empty session, ended the activity", got)
	}
}

func TestALateFailureForAnOldRegistrationKeepsTheNewOne(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	release := make(chan struct{})
	sender := &blockingLiveSender{release: release, started: make(chan struct{}, 4)}
	live := NewLiveActivities(sender, func() time.Time { return now })
	live.after = func(time.Duration, func()) *time.Timer { return time.NewTimer(time.Hour) }
	mailbox := testMailbox(now)
	live.RegisterFor(mailbox, LiveActivityCredential{Session: "session-a"}, tokenA, "production", LiveActivityState{})

	// A push for the first registration is in flight, and will come back 410.
	live.Arrived(mailbox, "x@example.com", "")
	<-sender.started
	// The app restarts its activity with the same token before the answer arrives.
	live.RegisterFor(mailbox, LiveActivityCredential{Session: "session-a"}, tokenA, "production", LiveActivityState{})
	close(release)
	time.Sleep(100 * time.Millisecond)

	live.mu.Lock()
	_, kept := live.entries[mailbox.ID][tokenA]
	live.mu.Unlock()
	if !kept {
		t.Fatal("a late failure for the old registration removed the new one")
	}
}

type blockingLiveSender struct {
	release chan struct{}
	started chan struct{}
}

func (b *blockingLiveSender) SendLiveActivity(context.Context, string, string, map[string]any, bool) (int, string, error) {
	b.started <- struct{}{}
	<-b.release
	return 410, "Unregistered", nil
}

// Review round 2, S06: the token is in the APNs request path, so a transport failure's url.Error quotes it. The
// log keeps the error's class, the status and a push id, never the error's text.
func TestALiveActivityTransportFailureLogsNoToken(t *testing.T) {
	var logged strings.Builder
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &logged}, nil)))
	defer slog.SetDefault(previous)

	now := time.Unix(1_800_000_000, 0)
	failing := &erroringLiveSender{err: &url.Error{Op: "Post", URL: "https://api.push.apple.com/3/device/" + tokenA, Err: errors.New("connection reset")}, done: make(chan struct{}, 1)}
	live := NewLiveActivities(failing, func() time.Time { return now })
	live.after = func(time.Duration, func()) *time.Timer { return time.NewTimer(time.Hour) }
	mailbox := testMailbox(now)
	live.RegisterFor(mailbox, LiveActivityCredential{Session: "session-a"}, tokenA, "production", LiveActivityState{})
	live.Arrived(mailbox, `"Bank" <noreply@bank.example>`, "123456")
	<-failing.done
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	out := logged.String()
	mu.Unlock()
	if !strings.Contains(out, "live activity push failed") || !strings.Contains(out, "error_class=transport") {
		t.Fatalf("log = %q; want the failure with its class", out)
	}
	for _, secret := range []string{tokenA, "api.push.apple.com", "123456", "Bank", "connection reset"} {
		if strings.Contains(out, secret) {
			t.Fatalf("the log carries %q: %q", secret, out)
		}
	}
}

type erroringLiveSender struct {
	err  error
	done chan struct{}
}

func (e *erroringLiveSender) SendLiveActivity(context.Context, string, string, map[string]any, bool) (int, string, error) {
	defer func() { e.done <- struct{}{} }()
	return 0, "", e.err
}

type lockedWriter struct {
	mu  *sync.Mutex
	out *strings.Builder
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

// The session.end command reaches every part of the gateway that holds per-session state.
type recordingEnder struct {
	mu       sync.Mutex
	sessions map[string][]string
	owners   []string
}

func (r *recordingEnder) EndSessions(owner string, sessions []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions == nil {
		r.sessions = map[string][]string{}
	}
	r.sessions[owner] = append(r.sessions[owner], sessions...)
}

func (r *recordingEnder) EndOwner(owner string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owners = append(r.owners, owner)
}

func TestTheSessionEndCommandIsApplied(t *testing.T) {
	ender := &recordingEnder{}
	client := &ControlCommandClient{now: time.Now, ender: ender}
	payload, _ := json.Marshal(internalapi.EndSessionsPayload{UserID: "owner", SessionIDs: []string{"session-a"}, Reason: "device_revoked"})
	status, _, errText := client.perform(context.Background(), internalapi.PendingCommand{
		ID: "session-end:session-a", Kind: internalapi.CommandKindEndSessions, Payload: payload, TargetUserID: "owner",
	})
	if status != internalapi.CommandStatusApplied || errText != "" {
		t.Fatalf("status %q, error %q", status, errText)
	}
	if got := ender.sessions["owner"]; len(got) != 1 || got[0] != "session-a" {
		t.Fatalf("ended %v", ender.sessions)
	}
	// A payload naming another owner than the command's target is refused, not guessed at.
	payload, _ = json.Marshal(internalapi.EndSessionsPayload{UserID: "someone-else", SessionIDs: []string{"session-a"}})
	if status, _, _ := client.perform(context.Background(), internalapi.PendingCommand{
		ID: "x", Kind: internalapi.CommandKindEndSessions, Payload: payload, TargetUserID: "owner",
	}); status != internalapi.CommandStatusFailed {
		t.Fatalf("a mismatched owner was applied: %q", status)
	}
	if internalapi.CommandKindEndSessions != "session.end" {
		t.Fatal("the wire kind changed")
	}
}

func TestRevokedSessionsAreRefusedUntilTheirTokensExpire(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	revoked := NewSessionRevocations(clock)
	revoked.Revoke([]string{"session-a", ""})
	if !revoked.Revoked("session-a") || revoked.Revoked("session-b") || revoked.Revoked("") {
		t.Fatal("revocation set")
	}
	now = now.Add(RevokedSessionHorizon + time.Second)
	if revoked.Revoked("session-a") {
		t.Fatal("a revocation outlived every token its session could hold")
	}
}
