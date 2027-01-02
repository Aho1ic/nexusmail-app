// Package signincode is the second step of signing in to the web page: after the API key, a code of an authenticator app,
// or one of eight recovery codes when the phone is not there. Rules
// (.agents/notes/implemented/feature/2027-01-02-self-hosted-backup-and-sign-in-code.md):
//   - It is off until the owner turns it on with a code of the app, which proves that the app has the secret.
//   - While it is on the API key opens nothing by itself: requests with it in a header are refused, or whoever has the
//     key would walk past the code. Scripts use API tokens.
//   - A code is taken once. Wrong ones are counted for everybody together, not by address: a guess at six digits only needs
//     many of them.
//   - A lost phone and lost recovery codes are for somebody with access to the server: `nexusmail login-code off`.
package signincode

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/totp"
	"nexusmail/internal/ports"
)

const (
	// RecoveryCodes is how many are made.
	RecoveryCodes = 8
	// setupTTL is how long a new secret waits for the first code made with it.
	setupTTL = 10 * time.Minute
	// maxWrong codes within wrongWindow, and no more are looked at until some of them are older. Three codes are good at any
	// time, so that is one chance in eleven thousand an hour for whoever has the API key. Recovery codes are not held up:
	// there are 2^40 of them, and the owner can still get in while somebody guesses.
	maxWrong    = 30
	wrongWindow = time.Hour
	issuer      = "NexusMail"
	// recoveryAlphabet has no letter that is taken for a digit, and 32 of them, so that each is as likely.
	recoveryAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	recoveryLength   = 8
)

var (
	// ErrWrongCode is a code that is not right, was used before, or is too old.
	ErrWrongCode = errors.New("the code is not right")
	// ErrTooManyCodes is what every code is answered with for a while after too many wrong ones.
	ErrTooManyCodes = errors.New("too many wrong codes")
	// ErrNoSetup is a first code without a secret that waits for it.
	ErrNoSetup = errors.New("no setup is waiting for a code")
)

// Sealer protects the secret at rest.
type Sealer interface {
	Seal([]byte) ([]byte, error)
	Open([]byte) ([]byte, error)
}

type Service struct {
	repo        ports.SignInCodeRepo
	box         Sealer
	recoveryKey []byte
	codes       totp.TOTP
	now         func() time.Time

	// mu is held while a code is checked, so that guesses sent at once are counted one after the other.
	mu           sync.Mutex
	wrong        []time.Time
	setup        string
	setupExpires time.Time
}

func New(repo ports.SignInCodeRepo, box Sealer, masterKey []byte) *Service {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("nexusmail sign-in recovery codes v1"))
	return &Service{repo: repo, box: box, recoveryKey: mac.Sum(nil), codes: totp.Default(), now: time.Now}
}

// Status is what the settings show.
type Status struct {
	Enabled       bool `json:"enabled"`
	RecoveryCodes int  `json:"recovery_codes_left"`
}

func (s *Service) Status(ctx context.Context) (Status, error) {
	code, err := s.repo.SignInCode(ctx)
	if errors.Is(err, ports.ErrNotFound) {
		return Status{}, nil
	}
	if err != nil {
		return Status{}, err
	}
	return Status{Enabled: true, RecoveryCodes: code.RecoveryCodes}, nil
}

// Setup is a new secret, for the app to read.
type Setup struct {
	Secret string `json:"secret"`
	URL    string `json:"otpauth_url"`
}

// Begin makes a secret that Enable waits for the first code of. Nothing is asked for yet. host tells this server from
// another in the app's list.
func (s *Service) Begin(ctx context.Context, host string) (Setup, error) {
	status, err := s.Status(ctx)
	if err != nil {
		return Setup{}, err
	}
	if status.Enabled {
		return Setup{}, ports.Conflictf("sign-in codes are on already")
	}
	secret, err := totp.NewSecret()
	if err != nil {
		return Setup{}, err
	}
	s.mu.Lock()
	s.setup, s.setupExpires = secret, s.now().Add(setupTTL)
	s.mu.Unlock()
	return Setup{Secret: secret, URL: s.codes.URL(secret, issuer, host)}, nil
}

// Enable turns it on with the first code of the new secret, and returns the recovery codes, which nothing can show again.
// Every web session but keepSession ends.
func (s *Service) Enable(ctx context.Context, code string, keepSession []byte) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.setup == "" || now.After(s.setupExpires) {
		s.setup = ""
		return nil, ErrNoSetup
	}
	counter, ok, err := s.codes.Verify(s.setup, normalize(code), now)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrWrongCode
	}
	sealed, err := s.box.Seal([]byte(s.setup))
	if err != nil {
		return nil, err
	}
	recovery := make([]string, RecoveryCodes)
	hashes := make([][]byte, RecoveryCodes)
	for i := range recovery {
		plain, err := newRecoveryCode()
		if err != nil {
			return nil, err
		}
		recovery[i], hashes[i] = plain[:4]+"-"+plain[4:], s.hash(plain)
	}
	if err := s.repo.SetSignInCode(ctx, domain.SignInCode{SecretCiphertext: sealed, LastCounter: counter, CreatedAt: now.UnixMilli()}, hashes, keepSession); err != nil {
		return nil, err
	}
	s.setup = ""
	return recovery, nil
}

// Check takes a code of the app or a recovery code. nil means it was right, and it is used up now.
func (s *Service) Check(ctx context.Context, code string) error {
	code = normalize(code)
	if len(code) == recoveryLength {
		ok, err := s.repo.SpendRecoveryCode(ctx, s.hash(code))
		if err == nil && !ok {
			err = ErrWrongCode
		}
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	recent := s.wrong[:0]
	for _, at := range s.wrong {
		if now.Sub(at) < wrongWindow {
			recent = append(recent, at)
		}
	}
	s.wrong = recent
	if len(s.wrong) >= maxWrong {
		return ErrTooManyCodes
	}
	stored, err := s.repo.SignInCode(ctx)
	if err != nil {
		return err
	}
	secret, err := s.box.Open(stored.SecretCiphertext)
	if err != nil {
		return err
	}
	counter, ok, err := s.codes.Verify(string(secret), code, now)
	if err != nil {
		return err
	}
	if ok {
		// Right, unless somebody was faster with the same one.
		if ok, err = s.repo.SpendSignInCounter(ctx, counter); err != nil {
			return err
		}
	}
	if !ok {
		s.wrong = append(s.wrong, now)
		return ErrWrongCode
	}
	return nil
}

// TurnOff turns it off. Callers ask for a code first, so that a browser left open is not enough.
func (s *Service) TurnOff(ctx context.Context) error {
	_, err := s.repo.DeleteSignInCode(ctx)
	return err
}

func (s *Service) hash(code string) []byte {
	mac := hmac.New(sha256.New, s.recoveryKey)
	mac.Write([]byte(code))
	return mac.Sum(nil)
}

// normalize takes out what people put between the characters.
func normalize(code string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '\u00a0' {
			return -1
		}
		return r
	}, strings.TrimSpace(code)))
}

func newRecoveryCode() (string, error) {
	random := make([]byte, recoveryLength)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	for i, b := range random {
		random[i] = recoveryAlphabet[int(b)%len(recoveryAlphabet)]
	}
	return string(random), nil
}
