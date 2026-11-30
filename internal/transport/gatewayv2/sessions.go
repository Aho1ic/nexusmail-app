package gatewayv2

import (
	"sync"
	"time"

	"nexusmail/internal/controltoken"
)

// SessionRevocations is the set of Control sessions, and of deleted accounts, the gateway has been told ended
// (review round 2, S02/S05; round 3, S02).
//
// The gateway verifies an access token locally, so a session Control revoked keeps a token that verifies here for
// the rest of its lifetime. Control's session.end command names the session, and this set refuses it until every
// token minted for it has expired; an owner.purge does the same for every session of the account.
//
// It lives in memory, so it knows only what reached it since it was built. A token minted before then may belong
// to a session that ended while the gateway was down. Plain reads with such a token are bounded by the token's own
// lifetime, as before; what would outlive it (a Live Activity) asks MintedBeforeStart and sends the client to
// refresh at Control, which is where a revoked session is refused.
type SessionRevocations struct {
	mu      sync.Mutex
	until   map[string]time.Time
	owners  map[string]time.Time
	now     func() time.Time
	horizon time.Duration
	started time.Time
}

// RevokedSessionHorizon is how long a session stays refused after Control ends it: at least the access token's
// lifetime (Control mints them for ten minutes), with a margin for clock skew.
const RevokedSessionHorizon = 15 * time.Minute

// NewSessionRevocations builds an empty set, which starts knowing about revocations now.
func NewSessionRevocations(now func() time.Time) *SessionRevocations {
	if now == nil {
		now = time.Now
	}
	return &SessionRevocations{
		until: map[string]time.Time{}, owners: map[string]time.Time{}, now: now, horizon: RevokedSessionHorizon,
		started: now(),
	}
}

// Revoke refuses the sessions from now on.
func (r *SessionRevocations) Revoke(sessions []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.pruneLocked()
	for _, session := range sessions {
		if session != "" {
			r.until[session] = now.Add(r.horizon)
		}
	}
}

// RevokeOwner refuses every session of a deleted account from now on.
func (r *SessionRevocations) RevokeOwner(owner string) {
	if owner == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.pruneLocked()
	r.owners[owner] = now.Add(r.horizon)
}

// pruneLocked forgets entries past their horizon and returns the time it judged by.
func (r *SessionRevocations) pruneLocked() time.Time {
	now := r.now()
	for _, set := range []map[string]time.Time{r.until, r.owners} {
		for id, until := range set {
			if !now.Before(until) {
				delete(set, id)
			}
		}
	}
	return now
}

// Revoked reports whether a session was ended. An empty session (a token that names none) never is.
func (r *SessionRevocations) Revoked(session string) bool {
	if r == nil || session == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.until[session]
	return ok && r.now().Before(until)
}

// Ended reports whether a credential of the owner's named session may no longer act: the session was ended, or
// the account was deleted.
func (r *SessionRevocations) Ended(owner, session string) bool {
	if r == nil {
		return false
	}
	if r.Revoked(session) {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.owners[owner]
	return ok && r.now().Before(until)
}

// MintedBeforeStart reports whether a credential expiring at expiresAtMs was minted before this set started
// listening, so that a revocation of its session may have been missed. A credential with no known expiry is
// treated as one.
func (r *SessionRevocations) MintedBeforeStart(expiresAtMs int64) bool {
	if r == nil {
		return false
	}
	if expiresAtMs <= 0 {
		return true
	}
	return time.UnixMilli(expiresAtMs).Add(-controltoken.AccessTokenTTL).Before(r.started)
}

// SessionEnder ends what a Control session registered at this gateway. ControlCommandClient calls it for
// session.end and owner.purge commands.
type SessionEnder interface {
	// EndSessions ends what the owner's named sessions registered, and refuses those sessions from now on.
	EndSessions(owner string, sessions []string)
	// EndOwner ends everything the owner registered, for an account deleted at Control.
	EndOwner(owner string)
}

// SessionClosers is a SessionEnder over the parts of a gateway that hold per-session state. Any of them may be nil.
type SessionClosers struct {
	Revoked        *SessionRevocations
	LiveActivities *LiveActivities
	Events         *OwnedHub
}

// EndSessions implements SessionEnder.
func (s SessionClosers) EndSessions(owner string, sessions []string) {
	if s.Revoked != nil {
		s.Revoked.Revoke(sessions)
	}
	if s.LiveActivities != nil {
		s.LiveActivities.EndSessions(owner, sessions)
	}
	if s.Events != nil {
		s.Events.CloseSessions(owner, sessions)
	}
}

// EndOwner implements SessionEnder. The account's tokens are refused first, so a registration racing the purge
// is refused rather than left behind it.
func (s SessionClosers) EndOwner(owner string) {
	if s.Revoked != nil {
		s.Revoked.RevokeOwner(owner)
	}
	if s.LiveActivities != nil {
		s.LiveActivities.EndOwner(owner)
	}
	if s.Events != nil {
		s.Events.CloseOwner(owner)
	}
}
