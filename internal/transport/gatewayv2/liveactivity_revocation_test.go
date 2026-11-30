package gatewayv2

import (
	"errors"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/controltoken"
)

// Review round 3, S02: a revoked session must not get a temp-mail Live Activity back, whether its registration
// arrives after the revocation, races it, or arrives after a gateway restart that lost the revocation.

func guardedLive(t *testing.T, now time.Time) (*LiveActivities, SessionClosers) {
	t.Helper()
	live, _ := newSessionLive(now)
	revoked := NewSessionRevocations(func() time.Time { return now })
	live.RefuseEnded(revoked)
	return live, SessionClosers{Revoked: revoked, LiveActivities: live}
}

// fresh is a credential Control minted at now, after the revocation set started.
func fresh(session string, now time.Time) LiveActivityCredential {
	return LiveActivityCredential{Session: session, ExpiresAtMs: now.Add(controltoken.AccessTokenTTL).UnixMilli()}
}

func registered(live *LiveActivities, session string) int {
	live.mu.Lock()
	defer live.mu.Unlock()
	count := 0
	for _, tokens := range live.entries {
		for _, entry := range tokens {
			if entry.session == session {
				count++
			}
		}
	}
	return count
}

func TestARegistrationAfterTheSessionEndedIsRefused(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	live, closers := guardedLive(t, now)
	closers.EndSessions("owner", []string{"session-a"})

	err := live.RegisterFor(testMailbox(now), fresh("session-a", now), tokenA, "production", LiveActivityState{})
	if !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("registration of an ended session = %v, want ErrSessionEnded", err)
	}
	if err := live.RegisterFor(testMailbox(now), fresh("session-b", now), tokenB, "production", LiveActivityState{}); err != nil {
		t.Fatalf("the account's other session was refused: %v", err)
	}
	if registered(live, "session-a") != 0 || registered(live, "session-b") != 1 {
		t.Fatalf("registrations: a=%d b=%d, want 0 and 1", registered(live, "session-a"), registered(live, "session-b"))
	}
}

// Whichever of the two takes the registry's lock first, nothing of the ended session is left.
func TestARegistrationRacingTheEndLeavesNothing(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < 200; i++ {
		live, closers := guardedLive(t, now)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = live.RegisterFor(testMailbox(now), fresh("session-a", now), tokenA, "production", LiveActivityState{})
		}()
		go func() {
			defer wg.Done()
			closers.EndSessions("owner", []string{"session-a"})
		}()
		wg.Wait()
		if n := registered(live, "session-a"); n != 0 {
			t.Fatalf("iteration %d: %d registration(s) of the ended session survived", i, n)
		}
	}
}

func TestACredentialMintedBeforeTheGatewayStartedIsSentToRefresh(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	live, _ := guardedLive(t, now)
	// Minted five minutes before the start: a session.end sent while the gateway was down would not be known.
	stale := LiveActivityCredential{Session: "session-a", ExpiresAtMs: now.Add(5 * time.Minute).UnixMilli()}
	if err := live.RegisterFor(testMailbox(now), stale, tokenA, "production", LiveActivityState{}); !errors.Is(err, ErrCredentialPredatesGateway) {
		t.Fatalf("stale credential = %v, want ErrCredentialPredatesGateway", err)
	}
	if err := live.RegisterFor(testMailbox(now), LiveActivityCredential{Session: "session-a"}, tokenA, "production", LiveActivityState{}); !errors.Is(err, ErrCredentialPredatesGateway) {
		t.Fatalf("credential with no expiry = %v, want ErrCredentialPredatesGateway", err)
	}
	if err := live.RegisterFor(testMailbox(now), fresh("session-a", now), tokenA, "production", LiveActivityState{}); err != nil {
		t.Fatalf("refreshed credential was refused: %v", err)
	}
}

func TestADeletedAccountCannotRegisterOrAuthenticate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	live, closers := guardedLive(t, now)
	closers.EndOwner("owner")

	if err := live.RegisterFor(testMailbox(now), fresh("session-a", now), tokenA, "production", LiveActivityState{}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("registration after the account was deleted = %v, want ErrSessionEnded", err)
	}
	if !closers.Revoked.Ended("owner", "") || closers.Revoked.Ended("someone-else", "session-a") {
		t.Fatal("owner revocation must cover the owner's sessions, and only the owner's")
	}
	// The refusal lasts as long as a token minted before the deletion can live, then is forgotten.
	later := NewSessionRevocations(func() time.Time { return now })
	later.RevokeOwner("owner")
	later.now = func() time.Time { return now.Add(RevokedSessionHorizon) }
	if later.Ended("owner", "") {
		t.Fatal("an owner revocation outlived the horizon")
	}
}

// A self-hosted gateway has no revocation set and no Control credential; registration is unchanged there.
func TestAnUnguardedRegistryAcceptsAsBefore(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	live, _ := newSessionLive(now)
	if err := live.Register(testMailbox(now), tokenA, "production", LiveActivityState{}); err != nil {
		t.Fatalf("unguarded registration = %v", err)
	}
}
