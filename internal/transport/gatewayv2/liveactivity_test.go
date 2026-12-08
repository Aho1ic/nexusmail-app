package gatewayv2

import (
	"context"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
)

type recordedPush struct {
	environment, token string
	payload            map[string]any
	urgent             bool
}

type fakeLiveSender struct {
	mu     sync.Mutex
	pushes []recordedPush
	status int
	done   chan struct{}
}

func (f *fakeLiveSender) SendLiveActivity(_ context.Context, environment, token string, payload map[string]any, urgent bool) (int, string, error) {
	f.mu.Lock()
	f.pushes = append(f.pushes, recordedPush{environment, token, payload, urgent})
	status := f.status
	f.mu.Unlock()
	f.done <- struct{}{}
	if status == 0 {
		return 200, "", nil
	}
	return status, "BadDeviceToken", nil
}

func (f *fakeLiveSender) wait(t *testing.T) recordedPush {
	t.Helper()
	select {
	case <-f.done:
	case <-time.After(2 * time.Second):
		t.Fatal("no push was sent")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pushes[len(f.pushes)-1]
}

func testMailbox(now time.Time) domain.TenantMailbox {
	return domain.TenantMailbox{
		ID: 7, OwnerID: "owner", Address: "maple@nexusmail.date", AcceptedMessageCount: 0,
		CreatedAtMs: now.UnixMilli(), AcceptUntilMs: now.Add(30 * time.Minute).UnixMilli(), ReadUntilMs: now.Add(40 * time.Minute).UnixMilli(),
	}
}

func TestLiveActivityArrivalWithACodeAlertsOnce(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	sender := &fakeLiveSender{done: make(chan struct{}, 4)}
	live := NewLiveActivities(sender, func() time.Time { return now })
	var scheduled []time.Duration
	live.after = func(d time.Duration, f func()) *time.Timer {
		scheduled = append(scheduled, d)
		return time.NewTimer(time.Hour)
	}
	mailbox := testMailbox(now)
	live.Register(mailbox, "abcdef0123456789abcdef0123456789", "sandbox", LiveActivityState{})
	if len(scheduled) != 3 || scheduled[0] != 25*time.Minute || scheduled[1] != 30*time.Minute || scheduled[2] != 40*time.Minute {
		t.Fatalf("timed pushes = %v, want 25m, 30m, 40m", scheduled)
	}

	mailbox.AcceptedMessageCount = 1
	live.Arrived(mailbox, `"Starmap" <noreply@starmap.example>`, "482913")
	push := sender.wait(t)
	if !push.urgent || push.environment != "sandbox" {
		t.Fatalf("first code: urgent=%v env=%s", push.urgent, push.environment)
	}
	aps := push.payload["aps"].(map[string]any)
	state := aps["content-state"].(map[string]any)
	if state["code"] != "482913" || state["latestSender"] != "Starmap" || state["messageCount"] != 1 {
		t.Fatalf("content-state = %v", state)
	}
	if got, want := state["acceptUntil"].(float64), float64(mailbox.AcceptUntilMs)/1000-978307200; got != want {
		t.Fatalf("acceptUntil = %v, want %v (seconds since 2001)", got, want)
	}
	if aps["alert"] == nil || aps["event"] != "update" {
		t.Fatalf("aps = %v", aps)
	}

	mailbox.AcceptedMessageCount = 2
	live.Arrived(mailbox, "news@example.com", "")
	push = sender.wait(t)
	state = push.payload["aps"].(map[string]any)["content-state"].(map[string]any)
	if push.urgent || state["code"] != "482913" || state["messageCount"] != 2 || state["latestSender"] != "news@example.com" {
		t.Fatalf("second message: urgent=%v state=%v", push.urgent, state)
	}
}

func TestLiveActivityEndsAndForgetsARefusedToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	sender := &fakeLiveSender{done: make(chan struct{}, 4)}
	live := NewLiveActivities(sender, func() time.Time { return now })
	var fire []func()
	live.after = func(d time.Duration, f func()) *time.Timer { fire = append(fire, f); return time.NewTimer(time.Hour) }
	mailbox := testMailbox(now)
	live.Register(mailbox, "abcdef0123456789abcdef0123456789", "production", LiveActivityState{Code: "111111"})

	fire[2]() // the read window closes
	push := sender.wait(t)
	aps := push.payload["aps"].(map[string]any)
	if aps["event"] != "end" || aps["dismissal-date"] == nil {
		t.Fatalf("end push = %v", aps)
	}
	live.Arrived(mailbox, "late@example.com", "")
	select {
	case <-sender.done:
		t.Fatal("a push was sent for an ended activity")
	case <-time.After(100 * time.Millisecond):
	}

	sender.mu.Lock()
	sender.status = 410
	sender.mu.Unlock()
	live.Register(mailbox, "abcdef0123456789abcdef0123456789", "production", LiveActivityState{})
	live.Arrived(mailbox, "x@example.com", "")
	sender.wait(t)
	time.Sleep(50 * time.Millisecond)
	live.mu.Lock()
	_, kept := live.entries[mailbox.ID]
	live.mu.Unlock()
	if kept {
		t.Fatal("a token APNs refused was kept")
	}
}

func TestLiveActivityTokensAreValidated(t *testing.T) {
	if validPushToken("short") || validPushToken("zz"+string(make([]byte, 40))) {
		t.Fatal("a malformed token passed")
	}
	if !validPushToken("ABCDEF0123456789abcdef0123456789") {
		t.Fatal("a hex token failed")
	}
	if displayName(`"Starmap" <a@b.c>`) != "Starmap" || displayName("a@b.c") != "a@b.c" {
		t.Fatal("displayName")
	}
}

// TestDeletingAMailboxEndsItsActivityNow: the end push goes at once with the code and sender
// cleared, the timers stop, and only the owner's delete ends it.
func TestDeletingAMailboxEndsItsActivityNow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	sender := &fakeLiveSender{done: make(chan struct{}, 4)}
	live := NewLiveActivities(sender, func() time.Time { return now })
	var timers []*time.Timer
	live.after = func(d time.Duration, f func()) *time.Timer {
		timer := time.NewTimer(time.Hour)
		timers = append(timers, timer)
		return timer
	}
	mailbox := testMailbox(now)
	live.Register(mailbox, "abcdef0123456789abcdef0123456789", "production", LiveActivityState{MessageCount: 1, LatestSender: "Bank", Code: "482913"})

	live.End("someone-else", mailbox.ID)
	select {
	case <-sender.done:
		t.Fatal("another owner's delete ended the activity")
	case <-time.After(50 * time.Millisecond):
	}

	live.End("owner", mailbox.ID)
	push := sender.wait(t)
	aps := push.payload["aps"].(map[string]any)
	state := aps["content-state"].(map[string]any)
	if aps["event"] != "end" || aps["dismissal-date"] != now.Unix() {
		t.Fatalf("aps = %v, want an end dismissed now", aps)
	}
	if _, ok := state["code"]; ok {
		t.Errorf("the end push still carries the code: %v", state)
	}
	if _, ok := state["latestSender"]; ok {
		t.Errorf("the end push still carries the sender: %v", state)
	}
	for _, timer := range timers {
		if timer.Stop() {
			t.Error("a timer was left running")
		}
	}
	live.mu.Lock()
	_, kept := live.entries[mailbox.ID]
	live.mu.Unlock()
	if kept {
		t.Error("the token was kept after the mailbox was deleted")
	}
}

// TestADeliveryThatClosesTheMailboxMovesTheEnd pins 2026-12-01 R16: the last permitted message shortens the read
// window, and the island ends at the new deadline instead of the one it was registered with.
func TestADeliveryThatClosesTheMailboxMovesTheEnd(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	sender := &fakeLiveSender{done: make(chan struct{}, 4)}
	live := NewLiveActivities(sender, func() time.Time { return now })
	type timed struct {
		delay time.Duration
		fire  func()
		timer *time.Timer
	}
	var scheduled []timed
	live.after = func(d time.Duration, f func()) *time.Timer {
		timer := time.NewTimer(time.Hour)
		scheduled = append(scheduled, timed{d, f, timer})
		return timer
	}
	mailbox := testMailbox(now)
	if err := live.Register(mailbox, "abcdef0123456789abcdef0123456789", "sandbox", LiveActivityState{}); err != nil {
		t.Fatal(err)
	}
	registered := len(scheduled)

	mailbox.AcceptedMessageCount = 1
	mailbox.ReadUntilMs = now.Add(10 * time.Minute).UnixMilli()
	live.Arrived(mailbox, "noreply@example.com", "482913")
	sender.wait(t)
	var end *timed
	for i := registered; i < len(scheduled); i++ {
		if scheduled[i].delay == 10*time.Minute {
			end = &scheduled[i]
		}
	}
	if end == nil {
		t.Fatalf("no push at the new deadline; scheduled %v", scheduled)
	}
	if scheduled[registered-1].timer.Stop() {
		t.Fatal("the end at the old deadline is still armed")
	}
	end.fire()
	push := sender.wait(t)
	if aps := push.payload["aps"].(map[string]any); aps["event"] != "end" {
		t.Fatalf("push at the new deadline = %v, want end", aps)
	}
}
