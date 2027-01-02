//go:build sqlite_fts5

package signincode

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/platform/totp"
	"nexusmail/internal/repository/sqlite"
)

type fixture struct {
	*testing.T
	*Service
	store  *sqlite.Store
	at     time.Time
	secret string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key := make([]byte, 32)
	box, err := cryptobox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{T: t, Service: New(store, box, key), store: store, at: time.Unix(1_800_000_000, 0)}
	f.now = func() time.Time { return f.at }
	return f
}

// code is what the app shows, so many steps from now.
func (f *fixture) code(steps int) string {
	f.Helper()
	code, err := totp.Default().Code(f.secret, f.at.Add(time.Duration(steps)*30*time.Second))
	if err != nil {
		f.Fatal(err)
	}
	return code
}

func (f *fixture) turnOn() []string {
	f.Helper()
	setup, err := f.Begin(context.Background(), "mail.example.com")
	if err != nil {
		f.Fatal(err)
	}
	f.secret = setup.Secret
	codes, err := f.Enable(context.Background(), f.code(0), []byte("this session"))
	if err != nil {
		f.Fatal(err)
	}
	return codes
}

func TestItIsOnOnlyAfterACodeOfTheApp(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	if _, err := f.Enable(ctx, "123456", nil); !errors.Is(err, ErrNoSetup) {
		t.Fatalf("without a setup: %v", err)
	}
	setup, err := f.Begin(ctx, "mail.example.com")
	if err != nil || !strings.Contains(setup.URL, setup.Secret) {
		t.Fatalf("setup = %+v, %v", setup, err)
	}
	f.secret = setup.Secret
	if _, err := f.Enable(ctx, wrongFor(f), nil); !errors.Is(err, ErrWrongCode) {
		t.Fatalf("a wrong first code: %v", err)
	}
	if status, err := f.Status(ctx); err != nil || status.Enabled {
		t.Fatalf("on without a code: %+v, %v", status, err)
	}
	f.at = f.at.Add(setupTTL + time.Second)
	if _, err := f.Enable(ctx, f.code(0), nil); !errors.Is(err, ErrNoSetup) {
		t.Fatalf("an old setup: %v", err)
	}
	codes := f.turnOn()
	if status, err := f.Status(ctx); err != nil || !status.Enabled || status.RecoveryCodes != RecoveryCodes || len(codes) != RecoveryCodes {
		t.Fatalf("status %+v, %v, codes %v", status, err, codes)
	}
	if _, err := f.Begin(ctx, "x"); err == nil {
		t.Fatal("a second setup would replace the app without a code")
	}
}

func wrongFor(f *fixture) string {
	for _, code := range []string{"000000", "111111", "222222", "333333"} {
		if code != f.code(-1) && code != f.code(0) && code != f.code(1) {
			return code
		}
	}
	return ""
}

func TestACodeIsTakenOnce(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	f.turnOn()
	if err := f.Check(ctx, f.code(0)); !errors.Is(err, ErrWrongCode) {
		t.Fatalf("the code it was turned on with: %v", err)
	}
	next := f.code(1)
	if err := f.Check(ctx, next[:3]+" "+next[3:]); err != nil {
		t.Fatalf("the next code, written with a space: %v", err)
	}
	if err := f.Check(ctx, next); !errors.Is(err, ErrWrongCode) {
		t.Fatalf("taken twice: %v", err)
	}
	f.at = f.at.Add(5 * time.Minute)
	for _, steps := range []int{-3, 3} {
		if err := f.Check(ctx, f.code(steps)); !errors.Is(err, ErrWrongCode) {
			t.Fatalf("%d steps off: %v", steps, err)
		}
	}
	var passed atomic.Int32
	var wait sync.WaitGroup
	for range 8 {
		wait.Go(func() {
			if f.Check(ctx, f.code(0)) == nil {
				passed.Add(1)
			}
		})
	}
	wait.Wait()
	if passed.Load() != 1 {
		t.Fatalf("one code passed %d times", passed.Load())
	}
}

func TestARecoveryCodeIsUsedUp(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	codes := f.turnOn()
	if err := f.Check(ctx, strings.ToLower(codes[2])); err != nil {
		t.Fatal(err)
	}
	if err := f.Check(ctx, codes[2]); !errors.Is(err, ErrWrongCode) {
		t.Fatalf("used twice: %v", err)
	}
	if status, _ := f.Status(ctx); status.RecoveryCodes != RecoveryCodes-1 {
		t.Fatalf("status = %+v", status)
	}
	for _, code := range codes {
		if len(code) != 9 || strings.ContainsAny(code, "01IO") {
			t.Errorf("recovery code %q", code)
		}
	}
}

func TestGuessingStops(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	codes := f.turnOn()
	f.at = f.at.Add(time.Minute)
	for range maxWrong {
		if err := f.Check(ctx, wrongFor(f)); !errors.Is(err, ErrWrongCode) {
			t.Fatal(err)
		}
	}
	if err := f.Check(ctx, f.code(0)); !errors.Is(err, ErrTooManyCodes) {
		t.Fatalf("a right code after %d wrong ones: %v", maxWrong, err)
	}
	if err := f.Check(ctx, codes[0]); err != nil {
		t.Fatalf("the owner's recovery code meanwhile: %v", err)
	}
	f.at = f.at.Add(wrongWindow)
	if err := f.Check(ctx, f.code(0)); err != nil {
		t.Fatalf("an hour later: %v", err)
	}
}

func TestTurningItOnEndsOtherSessions(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	until := time.Now().Add(time.Hour).UnixMilli()
	for _, key := range []string{"this session", "another"} {
		if err := f.store.CreateSession(ctx, []byte(key), []byte("csrf"), until, until); err != nil {
			t.Fatal(err)
		}
	}
	f.turnOn()
	for key, want := range map[string]bool{"this session": true, "another": false} {
		if _, valid, err := f.store.ValidateSession(ctx, []byte(key), time.Now().UnixMilli()); err != nil || valid != want {
			t.Errorf("%s: valid %v, %v", key, valid, err)
		}
	}
	if err := f.TurnOff(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := f.Status(ctx); err != nil || status != (Status{}) {
		t.Fatalf("after turning it off: %+v, %v", status, err)
	}
}
