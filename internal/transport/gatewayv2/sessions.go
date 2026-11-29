package gatewayv2

import (
	"sync"
	"time"
)

// SessionRevocations is the set of Control sessions the gateway has been told ended (review round 2, S02/S05).
//
// The gateway verifies an access token locally, so a session Control revoked keeps a token that verifies here for
// the rest of its lifetime. Control's session.end command names the session, and this set refuses it until every
// token minted for it has expired. It lives in memory: after a restart a revoked session's token is accepted again
// for at most the remainder of its lifetime (AccessTokenTTL, ten minutes), which is the pre-existing bound, while
// what it registered — Live Activities and sockets — did not survive the restart either.
type SessionRevocations struct {
	mu      sync.Mutex
	until   map[string]time.Time
	now     func() time.Time
	horizon time.Duration
}

// RevokedSessionHorizon is how long a session stays refused after Control ends it: at least the access token's
// lifetime (Control mints them for ten minutes), with a margin for clock skew.
const RevokedSessionHorizon = 15 * time.Minute

// NewSessionRevocations builds an empty set.
func NewSessionRevocations(now func() time.Time) *SessionRevocations {
	if now == nil {
		now = time.Now
	}
	return &SessionRevocations{until: map[string]time.Time{}, now: now, horizon: RevokedSessionHorizon}
}

// Revoke refuses the sessions from now on.
func (r *SessionRevocations) Revoke(sessions []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for id, until := range r.until {
		if !now.Before(until) {
			delete(r.until, id)
		}
	}
	for _, session := range sessions {
		if session != "" {
			r.until[session] = now.Add(r.horizon)
		}
	}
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

// EndOwner implements SessionEnder.
func (s SessionClosers) EndOwner(owner string) {
	if s.LiveActivities != nil {
		s.LiveActivities.EndOwner(owner)
	}
	if s.Events != nil {
		s.Events.CloseOwner(owner)
	}
}
