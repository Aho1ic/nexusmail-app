package apitoken

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type memoryRepo struct {
	mu      sync.Mutex
	tokens  []domain.APIToken
	touches int
}

func (r *memoryRepo) CreateAPIToken(_ context.Context, t domain.APIToken) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens = append(r.tokens, t)
	return nil
}

func (r *memoryRepo) ListAPITokens(context.Context) ([]domain.APIToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.APIToken(nil), r.tokens...), nil
}

func (r *memoryRepo) GetAPITokenByHash(_ context.Context, hash []byte) (domain.APIToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.tokens {
		if bytes.Equal(t.TokenHash, hash) {
			return t, nil
		}
	}
	return domain.APIToken{}, ports.NotFoundf("api token not found")
}

func (r *memoryRepo) DeleteAPIToken(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, t := range r.tokens {
		if t.ID == id {
			r.tokens = append(r.tokens[:i], r.tokens[i+1:]...)
			return nil
		}
	}
	return ports.NotFoundf("api token not found")
}

func (r *memoryRepo) TouchAPIToken(context.Context, string, int64) error {
	r.mu.Lock()
	r.touches++
	r.mu.Unlock()
	return nil
}

func TestTokensExpireAndAreStoredOnlyAsHashes(t *testing.T) {
	repo := &memoryRepo{}
	svc := New(repo)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	created, err := svc.Create(context.Background(), Input{Name: " script ", Scopes: []string{ScopeTempRead, ScopeMailRead, ScopeMailRead}, ExpiresInDays: 7})
	if err != nil {
		t.Fatal(err)
	}
	if !IsToken(created.Token) || created.Item.Name != "script" {
		t.Fatalf("created = %#v", created)
	}
	// Canonical order, no repeats, and the token itself is nowhere in what is stored.
	if got := repo.tokens[0].Scopes; got != "mail.read temp.read" {
		t.Fatalf("scopes = %q", got)
	}
	if bytes.Contains(repo.tokens[0].TokenHash, []byte(created.Token)) || !bytes.Equal(repo.tokens[0].TokenHash, Hash(created.Token)) {
		t.Fatal("the token is not stored as its hash")
	}
	if _, err := svc.Authenticate(context.Background(), created.Token); err != nil {
		t.Fatal(err)
	}
	// One touch per minute, however busy.
	for range 5 {
		_, _ = svc.Authenticate(context.Background(), created.Token)
	}
	if repo.touches != 1 {
		t.Fatalf("touches = %d", repo.touches)
	}
	now = now.Add(7*24*time.Hour + time.Second)
	if _, err := svc.Authenticate(context.Background(), created.Token); !errors.Is(err, ErrExpired) {
		t.Fatalf("after 7 days: %v", err)
	}
	list, _ := svc.List(context.Background())
	if len(list) != 1 || !list[0].Expired {
		t.Fatalf("list = %#v", list)
	}
	if _, err := svc.Authenticate(context.Background(), "nmat_"+created.Token[5:len(created.Token)-1]); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed: %v", err)
	}
}

func TestAStoredScopeNoLongerKnownGrantsNothing(t *testing.T) {
	if got := parseScopes("mail.read mail.send admin"); len(got) != 1 || got[0] != ScopeMailRead {
		t.Fatalf("scopes = %v", got)
	}
}

func TestATokenIsForTheMailboxesItNames(t *testing.T) {
	repo := &memoryRepo{}
	svc := New(repo)
	input := Input{Name: "script", Scopes: []string{ScopeMailRead, ScopeTempRead}, ExpiresInDays: 7, AccountIDs: []int64{9, 4, 9}}
	created, err := svc.Create(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if got := repo.tokens[0]; got.AccountIDs != "4 9" || got.TempMailboxIDs != "" {
		t.Fatalf("stored = %q, %q", got.AccountIDs, got.TempMailboxIDs)
	}
	token, err := svc.Authenticate(context.Background(), created.Token)
	if err != nil || !token.MayAccount(4) || !token.MayAccount(9) || token.MayAccount(5) || !token.MayTempMailbox(5) {
		t.Fatalf("token = %#v, %v", token, err)
	}
	for _, ids := range [][]int64{{0}, {-1}, make([]int64, maxMailboxes+1)} {
		input.AccountIDs = ids
		if _, err := svc.Create(context.Background(), input); !errors.Is(err, ports.ErrInvalidInput) {
			t.Errorf("ids %v: %v", ids, err)
		}
	}
	// A list nobody can read is for no mailbox, not for every one.
	if broken := (View{AccountIDs: parseIDs("4 x")}); broken.MayAccount(4) || broken.MayAccount(1) {
		t.Fatalf("broken = %#v", broken)
	}
}
