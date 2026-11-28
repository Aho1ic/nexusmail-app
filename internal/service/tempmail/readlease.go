package tempmail

import (
	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// ReadDenial explains why a read was refused. It is a closed set so a handler can
// map each case to the right status without parsing a message, and so a new denial
// cannot be silently folded into a generic 404.
type ReadDenial string

const (
	// ReadAllowed is the zero value: the read is permitted.
	ReadAllowed ReadDenial = ""
	// ReadMailboxExpired: the mailbox was deleted or is past every deadline.
	ReadMailboxExpired ReadDenial = "mailbox_expired"
	// ReadContentExpired: the mailbox still exists but its read window has closed.
	ReadContentExpired ReadDenial = "content_expired"
	// ReadLeaseExpired: the official offline read lease (DEC-22) has elapsed, so the
	// content must be re-authorised online before it can be read again.
	ReadLeaseExpired ReadDenial = "read_lease_expired"
	// ReadClockUnverified: the caller's clock is not trustworthy (a rollback was
	// observed, or no online confirmation exists after a restart), so sensitive
	// content is withheld until the server confirms the time.
	ReadClockUnverified ReadDenial = "clock_unverified"
)

// ReadContext is everything the decision depends on. It is deliberately a value
// type with no repository: the decision must be a pure function of the authoritative
// server time and the stored deadlines, or it will drift between the HTTP read path,
// the WebSocket path and the OTP extension.
type ReadContext struct {
	Mailbox domain.TenantMailbox
	// NowMs is the authoritative server time, never the client's clock.
	NowMs int64
	// OnlineRenewed is true only when this request re-authorised against the server
	// in this same interaction. An offline read cannot set it.
	OnlineRenewed bool
	// ClockTrusted is false when the client has no trustworthy time reference — after
	// a restart with no online contact, or after observing the wall clock move
	// backwards. Sensitive content is withheld until it is true again (§9.7).
	ClockTrusted bool
}

// EvaluateRead decides whether content may be served, and why not.
//
// The rules, in the order they must be applied (§9.2, §9.7, DEC-22):
//
//  1. A trusted clock is required before anything else. Without it the client
//     cannot know whether a deadline has passed, and the whole point of the lease
//     is that stale access must not survive a restart or a rolled-back clock.
//  2. The mailbox must still be readable at all: a deleted or fully expired mailbox
//     yields nothing, not even a tombstone with content.
//  3. The read window must be open. The comparison is strict (`now < read_until`),
//     so `now == read_until` is already closed — the boundary is not approximated.
//  4. The official offline lease must not have elapsed. This is a server-issued
//     absolute instant, so it cannot be refreshed by being offline, and it never
//     exceeds read_until.
//
// The lease check runs last and on the official path only. A self-hosted node does
// not issue a lease (`OfflineReadLeaseUntilMs` is not enforced for it), so the
// function must not treat its value as authoritative — the caller passes a mailbox
// whose lease field is only meaningful when the deployment enforces it, which is
// what EnforcesReadLease gates at creation time.
func EvaluateRead(ctx ReadContext, leaseEnforced bool) ReadDenial {
	if !ctx.ClockTrusted {
		return ReadClockUnverified
	}
	m := ctx.Mailbox
	if m.Status == "deleted" || m.Status == "expired" {
		return ReadMailboxExpired
	}
	if ctx.NowMs >= m.ReadUntilMs {
		return ReadContentExpired
	}
	if leaseEnforced && ctx.NowMs >= m.OfflineReadLeaseUntilMs && !ctx.OnlineRenewed {
		return ReadLeaseExpired
	}
	return ReadAllowed
}

// Readable is the boolean form, for callers that only need a yes/no and not the
// reason.
func Readable(ctx ReadContext, leaseEnforced bool) bool {
	return EvaluateRead(ctx, leaseEnforced) == ReadAllowed
}

// RenewedLeaseUntil computes the lease to store when a client re-authorises
// online. It is capped at the shorter of the requested window and the mailbox's own
// read deadline, so a renewal can never outlive the content it protects (§12.2:
// 「最长 60 秒且不得晚于 read_until」).
//
// A renewal never shortens an existing lease: re-authorising must not take away
// access that is still valid, or a client that checks in early would be worse off
// than one that waited.
func RenewedLeaseUntil(mailbox domain.TenantMailbox, nowMs, windowMs int64) int64 {
	candidate := nowMs + windowMs
	if candidate > mailbox.ReadUntilMs {
		candidate = mailbox.ReadUntilMs
	}
	if candidate < mailbox.OfflineReadLeaseUntilMs {
		return mailbox.OfflineReadLeaseUntilMs
	}
	return candidate
}

// ClientClockTrusted applies the monotonic-clock rule to a client's reported view.
//
// The client sends the last server time it observed plus the monotonic elapsed
// time since. If the sum is behind the highest server time the client has already
// seen, the wall clock moved backwards: the only safe response is to distrust it and
// require an online check, because a rollback would otherwise extend every lease.
// When the client has no prior reference (first run, cleared state) it cannot be
// trusted either.
func ClientClockTrusted(lastServerTimeMs, monotonicElapsedMs, highestSeenServerTimeMs int64) bool {
	if lastServerTimeMs <= 0 || highestSeenServerTimeMs <= 0 {
		return false
	}
	if monotonicElapsedMs < 0 {
		return false
	}
	return lastServerTimeMs+monotonicElapsedMs >= highestSeenServerTimeMs
}

// LeaseEnforcedFor reports whether the DEC-22 offline lease applies to this
// deployment. It mirrors EnforcesReadLease on the principal so a read path holding
// only the mailbox can still make the decision correctly rather than defaulting to
// permissive.
func LeaseEnforcedFor(deployment domain.GatewayDeployment) bool {
	return deployment == domain.DeploymentOfficial
}

// ValidateReadDenial maps a denial to the transport error class. A lease or content
// deadline that has passed is a gone resource, not a permission problem: the client
// must clear its cache rather than retry with a different credential.
func ValidateReadDenial(denial ReadDenial) error {
	switch denial {
	case ReadAllowed:
		return nil
	case ReadMailboxExpired:
		return ports.Gonef("mailbox_expired")
	case ReadContentExpired:
		return ports.Gonef("content_expired")
	case ReadLeaseExpired:
		return ports.Conflictf("read_lease_expired: re-authorise online")
	case ReadClockUnverified:
		return ports.Conflictf("clock_unverified: confirm the server time online")
	default:
		return ports.Unavailablef("unexpected read denial")
	}
}
