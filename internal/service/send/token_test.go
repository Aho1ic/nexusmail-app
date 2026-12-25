//go:build sqlite_fts5

package send

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"nexusmail/internal/domain"
	providerauth "nexusmail/internal/provider/auth"
	"nexusmail/internal/provider/oauth"
)

type failingTokens struct{ err error }

func (f failingTokens) AccessToken(context.Context, domain.Account, string) (string, error) {
	return "", f.err
}

// Nothing has been sent when the token cannot be had, so only an answer that retrying
// cannot change ends the delivery.
func TestTokenFailureIsRetriedUnlessItIsFinal(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		err    error
		status string
	}{
		{"a timeout", errors.New("refresh OAuth token: context deadline exceeded"), "retry_wait"},
		{"a shutdown", fmt.Errorf("refresh OAuth token: %w", context.Canceled), "retry_wait"},
		{"a refused credential", fmt.Errorf("%w: invalid_grant", providerauth.ErrCredentialRejected), "failed"},
		{"no OAuth client", oauth.ErrClientNotConfigured, "failed"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, &backend{})
			database, err := sql.Open("sqlite3", "file:"+h.dbPath+"?_busy_timeout=5000")
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			if _, err := database.Exec("UPDATE accounts SET auth_type = 'oauth2', provider = 'gmail' WHERE id = ?", h.account.ID); err != nil {
				t.Fatal(err)
			}
			h.worker.tokens = failingTokens{testCase.err}
			draft := h.queueDraft(t, "Token", "hello")
			h.worker.deliver(context.Background(), draft.ID)
			stored := h.draft(t, draft.ID)
			if stored.Status != testCase.status {
				t.Fatalf("status = %q, want %q (%s)", stored.Status, testCase.status, errText(stored))
			}
			if due := stored.NextAttemptAt != nil; due != (testCase.status == "retry_wait") {
				t.Errorf("a next attempt is scheduled = %v", due)
			}
		})
	}
}
