package session

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

type fakeStore struct {
	tokenHash  []byte
	csrfHash   []byte
	expiresAt  int64
	absoluteAt int64
	createErr  error

	validateHash  []byte
	validateNow   int64
	validateCSRF  []byte
	validateOK    bool
	validateErr   error
	touchHash     []byte
	touchDeadline int64
	touchCalls    int
	touchErr      error
	deletedHash   []byte
	deleteErr     error
	createdCalls  int
	validateCalls int
}

func (f *fakeStore) CreateSession(_ context.Context, token, csrf []byte, expires, absolute int64) error {
	f.createdCalls++
	if f.createErr != nil {
		return f.createErr
	}
	f.tokenHash, f.csrfHash, f.expiresAt, f.absoluteAt = token, csrf, expires, absolute
	return nil
}
func (f *fakeStore) ValidateSession(_ context.Context, token []byte, now int64) ([]byte, bool, error) {
	f.validateCalls++
	f.validateHash, f.validateNow = token, now
	return f.validateCSRF, f.validateOK, f.validateErr
}
func (f *fakeStore) TouchSession(_ context.Context, token []byte, idleExpiresAt int64) error {
	f.touchCalls++
	f.touchHash, f.touchDeadline = token, idleExpiresAt
	return f.touchErr
}
func (f *fakeStore) DeleteSession(_ context.Context, token []byte) error {
	f.deletedHash = token
	return f.deleteErr
}

const apiKey = "0123456789abcdef0123456789abcdef"

func newService(store Store) *Service {
	return New(store, apiKey, 30*time.Minute, 12*time.Hour)
}

func TestCheckAPIKey(t *testing.T) {
	service := newService(&fakeStore{})
	if !service.CheckAPIKey(apiKey) {
		t.Fatal("the configured key was rejected")
	}
	for _, wrong := range []string{"", apiKey + "x", apiKey[:len(apiKey)-1], "0123456789ABCDEF0123456789abcdef"} {
		if service.CheckAPIKey(wrong) {
			t.Fatalf("accepted %q", wrong)
		}
	}
}

func TestCreateRejectsAWrongKeyWithoutTouchingTheStore(t *testing.T) {
	store := &fakeStore{}
	service := newService(store)
	if _, _, _, err := service.Create(context.Background(), "wrong"); err == nil {
		t.Fatal("expected the wrong key to be refused")
	}
	if store.createdCalls != 0 {
		t.Fatal("a session row was written for a failed login")
	}
}

// Only hashes may reach the database: a stolen table must not yield usable tokens.
func TestCreateStoresOnlyHashes(t *testing.T) {
	store := &fakeStore{}
	service := newService(store)

	token, csrf, expires, err := service.Create(context.Background(), apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if token == "" || csrf == "" || token == csrf {
		t.Fatalf("token=%q csrf=%q", token, csrf)
	}
	tokenDigest := keyed(token)
	csrfDigest := keyed(csrf)
	if !bytes.Equal(store.tokenHash, tokenDigest) {
		t.Fatal("the stored token is not its keyed hash")
	}
	if !bytes.Equal(store.csrfHash, csrfDigest) {
		t.Fatal("the stored CSRF value is not its keyed hash")
	}
	if bytes.Contains(store.tokenHash, []byte(token)) {
		t.Fatal("the raw token reached the store")
	}
	// The returned expiry is the cookie's: the absolute cap, not the idle deadline
	// that slides server-side.
	if expires != store.absoluteAt {
		t.Fatalf("returned expiry %d, stored absolute deadline %d", expires, store.absoluteAt)
	}
}

// A fresh token must be minted per login; a fixed one would let an old cookie live
// forever.
func TestCreateMintsDistinctTokens(t *testing.T) {
	service := newService(&fakeStore{})
	seen := make(map[string]struct{}, 20)
	for i := 0; i < 20; i++ {
		token, csrf, _, err := service.Create(context.Background(), apiKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, dup := seen[token]; dup {
			t.Fatalf("token %q was issued twice", token)
		}
		seen[token] = struct{}{}
		if _, dup := seen[csrf]; dup {
			t.Fatalf("csrf %q collided with an earlier value", csrf)
		}
		seen[csrf] = struct{}{}
	}
}

// The idle window may extend the session repeatedly, but never past the absolute
// deadline: a session that keeps being used must still expire.
func TestCreateClampsIdleExpiryToTheAbsoluteDeadline(t *testing.T) {
	store := &fakeStore{}
	// Idle TTL longer than the max TTL is the case the clamp exists for.
	service := New(store, apiKey, 24*time.Hour, time.Hour)
	before := time.Now()

	if _, _, _, err := service.Create(context.Background(), apiKey); err != nil {
		t.Fatal(err)
	}
	expires := store.expiresAt
	if expires != store.absoluteAt {
		t.Fatalf("idle expiry %d was not clamped to the absolute deadline %d", expires, store.absoluteAt)
	}
	if limit := before.Add(2 * time.Hour).UnixMilli(); expires > limit {
		t.Fatalf("expiry %d exceeds the one-hour max TTL", expires)
	}
}

func TestCreateKeepsIdleExpiryWhenItIsSooner(t *testing.T) {
	store := &fakeStore{}
	service := New(store, apiKey, time.Minute, 12*time.Hour)
	_, _, cookieExpires, err := service.Create(context.Background(), apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if store.expiresAt >= store.absoluteAt {
		t.Fatalf("idle expiry %d should be before the absolute deadline %d", store.expiresAt, store.absoluteAt)
	}
	// The cookie outlives the idle window: it is the server that enforces idleness.
	if cookieExpires != store.absoluteAt {
		t.Fatalf("cookie expiry %d, want the absolute deadline %d", cookieExpires, store.absoluteAt)
	}
}

func TestCreatePropagatesStoreError(t *testing.T) {
	service := newService(&fakeStore{createErr: errors.New("busy")})
	if _, _, _, err := service.Create(context.Background(), apiKey); err == nil {
		t.Fatal("expected the store error")
	}
}

func TestValidateRequiresMatchingCSRFOnWrites(t *testing.T) {
	csrf := "csrf-value"
	digest := keyed(csrf)
	store := &fakeStore{validateCSRF: digest, validateOK: true}
	service := newService(store)

	valid, err := service.Validate(context.Background(), "token", csrf, true)
	if err != nil || !valid {
		t.Fatalf("Validate = %v, %v", valid, err)
	}
	// The lookup is by hash, never by the raw token.
	tokenDigest := keyed("token")
	if !bytes.Equal(store.validateHash, tokenDigest) {
		t.Fatal("looked the session up by something other than the token hash")
	}

	// Refused, and told apart from a session that is gone (review round 3, S13).
	valid, err = service.Validate(context.Background(), "token", "wrong-csrf", true)
	if !errors.Is(err, ErrCSRFMismatch) || valid {
		t.Fatalf("a mismatched CSRF token = %v, %v; want ErrCSRFMismatch", valid, err)
	}
	valid, err = service.Validate(context.Background(), "token", "", true)
	if !errors.Is(err, ErrCSRFMismatch) || valid {
		t.Fatalf("an absent CSRF token on a write = %v, %v; want ErrCSRFMismatch", valid, err)
	}
}

// Reads carry no CSRF token, so the check must be skipped rather than failed.
func TestValidateSkipsCSRFOnReads(t *testing.T) {
	digest := keyed("real-csrf")
	store := &fakeStore{validateCSRF: digest, validateOK: true}
	service := newService(store)
	valid, err := service.Validate(context.Background(), "token", "", false)
	if err != nil || !valid {
		t.Fatalf("Validate = %v, %v", valid, err)
	}
}

func TestValidateRejectsAnExpiredOrUnknownSession(t *testing.T) {
	store := &fakeStore{validateOK: false}
	service := newService(store)
	valid, err := service.Validate(context.Background(), "token", "csrf", false)
	if err != nil || valid {
		t.Fatalf("Validate = %v, %v", valid, err)
	}
	// Expiry is decided by the store against the timestamp handed to it.
	if store.validateNow == 0 {
		t.Fatal("no timestamp was passed to the store")
	}
}

func TestValidatePropagatesStoreError(t *testing.T) {
	want := errors.New("read failed")
	service := newService(&fakeStore{validateErr: want})
	valid, err := service.Validate(context.Background(), "token", "", false)
	if !errors.Is(err, want) || valid {
		t.Fatalf("Validate = %v, %v", valid, err)
	}
}

func TestDeleteHashesTheToken(t *testing.T) {
	store := &fakeStore{}
	service := newService(store)
	if err := service.Delete(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	digest := keyed("token")
	if !bytes.Equal(store.deletedHash, digest) {
		t.Fatal("deleted by something other than the token hash")
	}

	failing := newService(&fakeStore{deleteErr: errors.New("busy")})
	if err := failing.Delete(context.Background(), "token"); err == nil {
		t.Fatal("expected the store error")
	}
}

// Create is the only other writer of expires_at, so without a slide on every real
// request the session died idleTTL after login however actively it was used.
func TestValidateSlidesTheIdleDeadline(t *testing.T) {
	store := &fakeStore{validateOK: true}
	service := newService(store)
	before := time.Now()

	valid, err := service.Validate(context.Background(), "token", "", false)
	if err != nil || !valid {
		t.Fatalf("Validate = %v, %v", valid, err)
	}
	if store.touchCalls != 1 {
		t.Fatalf("TouchSession calls = %d, want 1", store.touchCalls)
	}
	tokenDigest := keyed("token")
	if !bytes.Equal(store.touchHash, tokenDigest) {
		t.Fatal("slid the deadline for something other than the token hash")
	}
	// The new deadline is one idle window out. The clamp to the absolute cap is the
	// repository's job, so what is checked here is the value handed to it.
	slid := time.UnixMilli(store.touchDeadline)
	if slid.Before(before.Add(29*time.Minute)) || slid.After(before.Add(31*time.Minute)) {
		t.Fatalf("new deadline = %v, want about 30 minutes out from %v", slid, before)
	}
}

// A request that fails CSRF is not activity by the session's owner. Renewing on it
// would let someone holding only the cookie keep the session alive indefinitely.
func TestValidateDoesNotSlideWhenTheRequestIsRejected(t *testing.T) {
	digest := keyed("real-csrf")
	for name, store := range map[string]*fakeStore{
		"bad csrf":        {validateCSRF: digest, validateOK: true},
		"unknown session": {validateOK: false},
		"store failure":   {validateErr: errors.New("read failed")},
	} {
		t.Run(name, func(t *testing.T) {
			service := newService(store)
			if valid, _ := service.Validate(context.Background(), "token", "wrong-csrf", true); valid {
				t.Fatal("a rejected request was accepted")
			}
			if store.touchCalls != 0 {
				t.Fatalf("TouchSession calls = %d for a rejected request", store.touchCalls)
			}
		})
	}
}

// The session is valid, so a failed slide must not turn a durability blip into a
// 401. The cost is that this one request did not count as activity.
func TestValidateSurvivesAFailedSlide(t *testing.T) {
	store := &fakeStore{validateOK: true, touchErr: errors.New("database is locked")}
	valid, err := newService(store).Validate(context.Background(), "token", "", false)
	if err != nil || !valid {
		t.Fatalf("a failed slide failed the request: %v, %v", valid, err)
	}
}

// Alive is what the WebSocket watcher polls every 30s. Going through Validate would
// make the watcher its own keep-alive: an open socket would renew its idle TTL
// forever, defeating the stolen-cookie case the watcher exists for.
func TestAliveChecksWithoutSliding(t *testing.T) {
	store := &fakeStore{validateOK: true}
	service := newService(store)

	alive, err := service.Alive(context.Background(), "token")
	if err != nil || !alive {
		t.Fatalf("Alive = %v, %v", alive, err)
	}
	if store.touchCalls != 0 {
		t.Fatalf("Alive slid the deadline %d times", store.touchCalls)
	}
	tokenDigest := keyed("token")
	if !bytes.Equal(store.validateHash, tokenDigest) {
		t.Fatal("looked the session up by something other than the token hash")
	}

	// Expiry and logout still have to disconnect the socket, and a store failure is
	// not a verdict.
	expired := &fakeStore{validateOK: false}
	if alive, err := newService(expired).Alive(context.Background(), "token"); err != nil || alive {
		t.Fatalf("Alive = %v, %v for an expired session", alive, err)
	}
	want := errors.New("read failed")
	if alive, err := newService(&fakeStore{validateErr: want}).Alive(context.Background(), "token"); !errors.Is(err, want) || alive {
		t.Fatalf("Alive = %v, %v", alive, err)
	}
}

func TestRandomIsURLSafeAndSized(t *testing.T) {
	value, err := random(32)
	if err != nil {
		t.Fatal(err)
	}
	// RawURLEncoding of 32 bytes is 43 characters with no padding, so the value is
	// safe to put in a Set-Cookie header verbatim.
	if len(value) != 43 {
		t.Fatalf("len = %d, want 43", len(value))
	}
	for _, c := range value {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			t.Fatalf("value %q contains %q, which is not cookie safe", value, c)
		}
	}
}

// keyed is the hash the store sees for value under the test API key.
func keyed(value string) []byte { return newService(&fakeStore{}).hash(value) }

// TestRotatingTheAPIKeyEndsEarlierSessions is S13 of review round 2: a session
// created under one API key must not validate once the server runs with another.
// The store is the same; only the key changed.
func TestRotatingTheAPIKeyEndsEarlierSessions(t *testing.T) {
	store := &memoryStore{rows: map[string][]byte{}}
	before := New(store, apiKey, time.Hour, 24*time.Hour)
	token, csrf, _, err := before.Create(context.Background(), apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := before.Validate(context.Background(), token, csrf, true); err != nil || !ok {
		t.Fatalf("fresh session = %v, %v", ok, err)
	}
	rotated := New(store, apiKey+"-rotated", time.Hour, 24*time.Hour)
	if ok, err := rotated.Validate(context.Background(), token, csrf, true); err != nil || ok {
		t.Fatalf("a session from the previous key validated after rotation: %v, %v", ok, err)
	}
	if ok, _ := rotated.Alive(context.Background(), token); ok {
		t.Fatal("the realtime liveness check kept a pre-rotation session alive")
	}
}

// memoryStore is a minimal Store keyed by token hash.
type memoryStore struct{ rows map[string][]byte }

func (m *memoryStore) CreateSession(_ context.Context, tokenHash, csrfHash []byte, _, _ int64) error {
	m.rows[string(tokenHash)] = csrfHash
	return nil
}
func (m *memoryStore) ValidateSession(_ context.Context, tokenHash []byte, _ int64) ([]byte, bool, error) {
	csrf, ok := m.rows[string(tokenHash)]
	return csrf, ok, nil
}
func (m *memoryStore) TouchSession(context.Context, []byte, int64) error { return nil }
func (m *memoryStore) DeleteSession(_ context.Context, tokenHash []byte) error {
	delete(m.rows, string(tokenHash))
	return nil
}
