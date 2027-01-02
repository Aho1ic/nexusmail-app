package session

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"log/slog"
	"time"
)

// ErrCSRFMismatch is a live session presented with a CSRF token that is not its own.
var ErrCSRFMismatch = errors.New("the CSRF token does not match the session")

const CookieName = "nexusmail_session"

// Store is the slice of persistence this service uses. DeleteExpiredSessions is
// driven by the maintenance ticker in main.go, not from here.
type Store interface {
	CreateSession(context.Context, []byte, []byte, int64, int64) error
	ValidateSession(context.Context, []byte, int64) ([]byte, bool, error)
	TouchSession(context.Context, []byte, int64) error
	DeleteSession(context.Context, []byte) error
}

type Service struct {
	repo       Store
	apiKeyHash [32]byte
	// generation keys every stored token and CSRF hash to the API key the
	// session was created under. Rotating NEXUSMAIL_API_KEY therefore changes
	// what a cookie hashes to, and no earlier session can be found again: a
	// stolen cookie stops working with the key that minted it, without a
	// revocation list. The rows themselves age out through DeleteExpiredSessions.
	generation []byte
	idleTTL    time.Duration
	maxTTL     time.Duration
}

// generationLabel separates the session-hash key from every other use of the API
// key; changing it would end every session once, like a key rotation.
const generationLabel = "nexusmail web session generation v1\x00"

func New(repo Store, apiKey string, idleTTL, maxTTL time.Duration) *Service {
	generation := sha256.Sum256([]byte(generationLabel + apiKey))
	return &Service{repo: repo, apiKeyHash: sha256.Sum256([]byte(apiKey)), generation: generation[:], idleTTL: idleTTL, maxTTL: maxTTL}
}

func (s *Service) CheckAPIKey(value string) bool {
	hash := sha256.Sum256([]byte(value))
	return subtle.ConstantTimeCompare(hash[:], s.apiKeyHash[:]) == 1
}

// Create starts a session and returns its token, its CSRF value and cookieExpiresAt,
// the absolute cap: the last moment the session can be valid, and so how long the
// browser should keep the cookie. The stored idle deadline is earlier and slides on
// every validated request (Validate); a cookie that expired with the first idle
// deadline cut every session off idleTTL after login however active it was, because
// the browser stopped sending it while the server was still extending it.
func (s *Service) Create(ctx context.Context, apiKey string) (token, csrf string, cookieExpiresAt int64, err error) {
	if !s.CheckAPIKey(apiKey) {
		return "", "", 0, errors.New("invalid API key")
	}
	token, err = random(32)
	if err != nil {
		return "", "", 0, err
	}
	csrf, err = random(24)
	if err != nil {
		return "", "", 0, err
	}
	now := time.Now()
	expires := now.Add(s.idleTTL)
	absolute := now.Add(s.maxTTL)
	if expires.After(absolute) {
		expires = absolute
	}
	if err := s.repo.CreateSession(ctx, s.hash(token), s.hash(csrf), expires.UnixMilli(), absolute.UnixMilli()); err != nil {
		return "", "", 0, err
	}
	return token, csrf, absolute.UnixMilli(), nil
}

// lookup is the shared half of Validate and Alive: the store decides expiry
// against the timestamp it is handed. Factored out so the two callers cannot drift
// on what "still valid" means — the only difference between them is whether the
// check counts as activity.
func (s *Service) lookup(ctx context.Context, token string) (csrfHash []byte, valid bool, err error) {
	return s.repo.ValidateSession(ctx, s.hash(token), time.Now().UnixMilli())
}

// Validate authenticates a real request, so it slides the idle deadline: without
// this the session died idleTTL after login no matter how actively it was used,
// because Create is the only writer of expires_at. The slide happens after the CSRF
// check, not before — a request that fails CSRF is not activity by the session's
// owner, and renewing on it would let an attacker who only has the cookie keep the
// session alive.
//
// The three ways it can refuse are told apart (review round 3, S13): a session that does not exist or has expired
// is (false, nil); a live session presented with the wrong CSRF token is (false, ErrCSRFMismatch), because the
// session is still valid and whoever holds the cookie still holds it; a store that could not answer is (false,
// err). A sign-out that heard "not valid" for the last two used to tell the person the session was gone.
func (s *Service) Validate(ctx context.Context, token, csrf string, requireCSRF bool) (bool, error) {
	csrfHash, valid, err := s.lookup(ctx, token)
	if err != nil || !valid {
		return false, err
	}
	if requireCSRF && subtle.ConstantTimeCompare(csrfHash, s.hash(csrf)) != 1 {
		return false, ErrCSRFMismatch
	}
	// The repo clamps the new deadline to the absolute cap, so sliding can never
	// extend a session past it. A failed slide is logged rather than returned: the
	// session is valid and the request should proceed; the cost is that this one
	// request did not count as activity.
	if err := s.repo.TouchSession(ctx, s.hash(token), time.Now().Add(s.idleTTL).UnixMilli()); err != nil {
		slog.Warn("slide session idle deadline", "error", err)
	}
	return true, nil
}

// Alive reports whether a session is still valid without counting the check as user
// activity: the idle deadline is not slid. The WebSocket watcher re-checks an open
// socket every 30s so logout and expiry actually disconnect it, and going through
// Validate would make that watcher its own keep-alive — an open socket would renew
// its TTL forever, which is exactly the stolen-cookie case the watcher exists for.
// No CSRF argument: there is no request body to protect, only a liveness question.
func (s *Service) Alive(ctx context.Context, token string) (bool, error) {
	_, valid, err := s.lookup(ctx, token)
	return valid, err
}

// Key is what the store knows a session by.
func (s *Service) Key(token string) []byte { return s.hash(token) }

func (s *Service) Delete(ctx context.Context, token string) error {
	return s.repo.DeleteSession(ctx, s.hash(token))
}

func random(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

// hash is what the store keeps for a token or CSRF value: HMAC-SHA256 under the
// key generation, so the same cookie maps to a different row under another key.
func (s *Service) hash(value string) []byte {
	mac := hmac.New(sha256.New, s.generation)
	mac.Write([]byte(value))
	return mac.Sum(nil)
}
