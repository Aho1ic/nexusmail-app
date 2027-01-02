// Package apitoken issues personal API tokens for scripts: each one names what it may do, expires, and
// can be revoked on its own, so a script never needs the master API key. It can be for some mailboxes only. A token is "nmat_" and 32 random bytes in
// base64url; only its SHA-256 is stored, and it is shown once. Which requests a scope allows is decided where the
// routes are (transport/http), and anything not listed there is refused.
package apitoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// Prefix starts every token, so a credential is recognised as one before any lookup.
const Prefix = "nmat_"

// The scopes, in the order the settings page lists them.
const (
	ScopeMailRead        = "mail.read"
	ScopeMailAttachments = "mail.attachments"
	ScopeMailOrganize    = "mail.organize"
	ScopeMailDrafts      = "mail.drafts"
	ScopeTempRead        = "temp.read"
)

// Scopes is every scope a token can hold. Sending, deleting and managing the server are in none of them.
var Scopes = []string{ScopeMailRead, ScopeMailAttachments, ScopeMailOrganize, ScopeMailDrafts, ScopeTempRead}

// ExpiryDays are the lifetimes offered. There is no "never".
var ExpiryDays = []int{7, 30, 90, 365}

const (
	maxTokens  = 20
	maxNameLen = 40
	// maxMailboxes bounds how many mailboxes one token names.
	maxMailboxes = 50
	// touchEvery bounds how often a token's last use is written: one busy script must not turn every request into
	// a database write.
	touchEvery = time.Minute
)

var tokenPattern = regexp.MustCompile(`^nmat_[A-Za-z0-9_-]{43}$`)

var (
	// ErrInvalid is any credential that is not a live token: malformed, unknown or revoked.
	ErrInvalid = errors.New("invalid api token")
	// ErrExpired is a real token past its expiry. It never works again.
	ErrExpired = errors.New("api token expired")
	// ErrLimit is a create past the number of tokens one server keeps.
	ErrLimit = errors.New("api token limit reached")
)

// Service creates, lists, revokes and checks tokens.
type Service struct {
	repo ports.APITokenRepo
	now  func() time.Time

	touchMu sync.Mutex
	touched map[string]time.Time
}

func New(repo ports.APITokenRepo) *Service {
	return &Service{repo: repo, now: time.Now, touched: map[string]time.Time{}}
}

// View is a token as the settings page sees it: never the token itself.
type View struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
	// AccountIDs are the mail accounts its mail scopes reach and TempMailboxIDs the temporary mailboxes its temp scope
	// does; empty for all.
	AccountIDs     []int64 `json:"account_ids"`
	TempMailboxIDs []int64 `json:"temp_mailbox_ids"`
	CreatedAt      int64   `json:"created_at"`
	ExpiresAt      int64   `json:"expires_at"`
	LastUsedAt     int64   `json:"last_used_at"`
	Expired        bool    `json:"expired"`
}

func (s *Service) view(t domain.APIToken) View {
	return View{
		ID: t.ID, Name: t.Name, Scopes: parseScopes(t.Scopes), AccountIDs: parseIDs(t.AccountIDs), TempMailboxIDs: parseIDs(t.TempMailboxIDs), CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt,
		LastUsedAt: t.LastUsedAt, Expired: t.ExpiresAt <= s.now().UnixMilli(),
	}
}

// MayAccount and MayTempMailbox report whether the token is for this mailbox.
func (v View) MayAccount(id int64) bool     { return may(v.AccountIDs, id) }
func (v View) MayTempMailbox(id int64) bool { return may(v.TempMailboxIDs, id) }

func may(ids []int64, id int64) bool { return len(ids) == 0 || slices.Contains(ids, id) }

// parseIDs reads a stored list. One that cannot be read is no list for all mailboxes: it becomes one for none.
func parseIDs(raw string) []int64 {
	ids := []int64{}
	for _, field := range strings.Fields(raw) {
		id, err := strconv.ParseInt(field, 10, 64)
		if err != nil || id <= 0 {
			return []int64{0}
		}
		ids = append(ids, id)
	}
	return ids
}

func formatIDs(ids []int64) (string, error) {
	if len(ids) > maxMailboxes {
		return "", ports.Invalidf("a token names at most %d mailboxes", maxMailboxes)
	}
	sorted := slices.Compact(slices.Sorted(slices.Values(ids)))
	fields := make([]string, len(sorted))
	for i, id := range sorted {
		if id <= 0 {
			return "", ports.Invalidf("mailbox ids are positive")
		}
		fields[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(fields, " "), nil
}

// parseScopes keeps only known scopes, in canonical order: a scope removed in a later version grants nothing.
func parseScopes(raw string) []string {
	have := strings.Fields(raw)
	scopes := []string{}
	for _, scope := range Scopes {
		if slices.Contains(have, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// Created is a new token: the only time the token itself is returned.
type Created struct {
	Token string `json:"token"`
	Item  View   `json:"item"`
}

// Input is what a new token is made of. Whether the mailboxes exist is for the caller to have checked.
type Input struct {
	Name           string   `json:"name"`
	Scopes         []string `json:"scopes"`
	ExpiresInDays  int      `json:"expires_in_days"`
	AccountIDs     []int64  `json:"account_ids"`
	TempMailboxIDs []int64  `json:"temp_mailbox_ids"`
}

// Create issues a token with these scopes, for these mailboxes, for this many days.
func (s *Service) Create(ctx context.Context, input Input) (Created, error) {
	name, scopes, days := strings.TrimSpace(input.Name), input.Scopes, input.ExpiresInDays
	if name == "" || utf8.RuneCountInString(name) > maxNameLen || strings.ContainsAny(name, "\r\n") {
		return Created{}, ports.Invalidf("name is 1 to %d characters on one line", maxNameLen)
	}
	if len(scopes) == 0 {
		return Created{}, ports.Invalidf("choose at least one scope")
	}
	for _, scope := range scopes {
		if !slices.Contains(Scopes, scope) {
			return Created{}, ports.Invalidf("unknown scope %q", scope)
		}
	}
	if !slices.Contains(ExpiryDays, days) {
		return Created{}, ports.Invalidf("expires_in_days must be 7, 30, 90 or 365")
	}
	accounts, err := formatIDs(input.AccountIDs)
	if err != nil {
		return Created{}, err
	}
	tempMailboxes, err := formatIDs(input.TempMailboxIDs)
	if err != nil {
		return Created{}, err
	}
	existing, err := s.repo.ListAPITokens(ctx)
	if err != nil {
		return Created{}, err
	}
	if len(existing) >= maxTokens {
		return Created{}, ports.Conflictf("%w: at most %d tokens; revoke one first", ErrLimit, maxTokens)
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return Created{}, err
	}
	token := Prefix + base64.RawURLEncoding.EncodeToString(secret[:])
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Created{}, err
	}
	now := s.now()
	record := domain.APIToken{
		ID: hex.EncodeToString(id[:]), Name: name, TokenHash: Hash(token),
		Scopes:     strings.Join(parseScopes(strings.Join(scopes, " ")), " "),
		AccountIDs: accounts, TempMailboxIDs: tempMailboxes,
		CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour).UnixMilli(),
	}
	if err := s.repo.CreateAPIToken(ctx, record); err != nil {
		return Created{}, err
	}
	return Created{Token: token, Item: s.view(record)}, nil
}

// List returns every token, newest first, expired ones included so they can be deleted.
func (s *Service) List(ctx context.Context) ([]View, error) {
	tokens, err := s.repo.ListAPITokens(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]View, 0, len(tokens))
	for _, t := range tokens {
		views = append(views, s.view(t))
	}
	return views, nil
}

// Delete revokes a token; it stops working at once.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.repo.DeleteAPIToken(ctx, id); err != nil {
		return err
	}
	s.touchMu.Lock()
	delete(s.touched, id)
	s.touchMu.Unlock()
	return nil
}

// Hash is the stored form of a token.
func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// IsToken reports whether a credential has a token's shape.
func IsToken(credential string) bool { return tokenPattern.MatchString(credential) }

// Authenticate returns the live token a credential is, ErrInvalid or ErrExpired.
func (s *Service) Authenticate(ctx context.Context, credential string) (View, error) {
	if !IsToken(credential) {
		return View{}, ErrInvalid
	}
	t, err := s.repo.GetAPITokenByHash(ctx, Hash(credential))
	if errors.Is(err, ports.ErrNotFound) {
		return View{}, ErrInvalid
	}
	if err != nil {
		return View{}, err
	}
	now := s.now()
	if t.ExpiresAt <= now.UnixMilli() {
		return View{}, ErrExpired
	}
	s.touch(ctx, t.ID, now)
	t.LastUsedAt = max(t.LastUsedAt, now.UnixMilli())
	return s.view(t), nil
}

func (s *Service) touch(ctx context.Context, id string, now time.Time) {
	s.touchMu.Lock()
	last, seen := s.touched[id]
	if seen && now.Sub(last) < touchEvery {
		s.touchMu.Unlock()
		return
	}
	s.touched[id] = now
	s.touchMu.Unlock()
	// Last use is a hint for the settings page; a failed write must not fail the request.
	_ = s.repo.TouchAPIToken(ctx, id, now.UnixMilli())
}

// ValidID reports whether id has the shape Create makes.
func ValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}
