//go:build sqlite_fts5

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/repository/sqlite"
)

// The way back in for somebody who lost the phone and the recovery codes: it works beside a running server.
func TestTheSignInCodeCanBeTurnedOffOnTheServer(t *testing.T) {
	dir, _ := configure(t)
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(dir, "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.SetSignInCode(ctx, domain.SignInCode{SecretCiphertext: []byte("sealed")}, [][]byte{{1}}, nil); err != nil {
		t.Fatal(err)
	}
	run := func(want int, args ...string) string {
		t.Helper()
		var out strings.Builder
		if got := command(ctx, args, &out); got != want {
			t.Fatalf("%v: exit %d, want %d: %s", args, got, want, out.String())
		}
		return out.String()
	}
	for _, args := range [][]string{{"login-code"}, {"login-code", "on"}, {"--help"}, {"login-code", "off", "now"}} {
		if out := run(2, args...); !strings.Contains(out, "login-code off") {
			t.Errorf("%v: %s", args, out)
		}
	}
	if code, err := store.SignInCode(ctx); err != nil || code.RecoveryCodes != 1 {
		t.Fatalf("turned off by something else: %+v, %v", code, err)
	}
	if out := run(0, "login-code", "off"); !strings.Contains(out, "no longer asks") {
		t.Error(out)
	}
	if _, err := store.SignInCode(ctx); err == nil {
		t.Fatal("it is still on")
	}
	if out := run(0, "login-code", "off"); !strings.Contains(out, "nothing was changed") {
		t.Error(out)
	}
}
