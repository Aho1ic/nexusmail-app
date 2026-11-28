package tempmail

import (
	"errors"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// leasedMailbox builds an official mailbox with explicit deadlines so each boundary
// can be stated exactly rather than derived.
func leasedMailbox(readUntil, leaseUntil int64) domain.TenantMailbox {
	return domain.TenantMailbox{
		ID: 1, OwnerID: "owner", Status: "receiving",
		ReadUntilMs: readUntil, OfflineReadLeaseUntilMs: leaseUntil,
	}
}

// TestEvaluateReadBoundaries pins the exact instants §9.2 fixes: the deadline is
// exclusive, so `now == read_until` is already closed and `now == lease` is already
// expired. An off-by-one here is an access window nobody intended.
func TestEvaluateReadBoundaries(t *testing.T) {
	const readUntil = 10_000
	const leaseUntil = 5_000

	cases := []struct {
		name          string
		now           int64
		onlineRenewed bool
		want          ReadDenial
	}{
		{"well inside both windows", leaseUntil - 1000, false, ReadAllowed},
		{"one ms before lease expiry", leaseUntil - 1, false, ReadAllowed},
		{"exactly at lease expiry", leaseUntil, false, ReadLeaseExpired},
		{"past lease expiry", leaseUntil + 1, false, ReadLeaseExpired},
		// Past the lease but renewing online: allowed, because the lease is what was
		// spent, not the content deadline.
		{"past lease, renewing online", readUntil - 1, true, ReadAllowed},
		{"exactly at read deadline", readUntil, false, ReadContentExpired},
		{"past read deadline", readUntil + 1, false, ReadContentExpired},
		{"lease expired but renewing online", leaseUntil + 1, true, ReadAllowed},
		{"read deadline passed, online or not", readUntil, true, ReadContentExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ReadContext{Mailbox: leasedMailbox(readUntil, leaseUntil), NowMs: tc.now, OnlineRenewed: tc.onlineRenewed, ClockTrusted: true}
			if got := EvaluateRead(ctx, true); got != tc.want {
				t.Errorf("EvaluateRead(now=%d, renewed=%v) = %q, want %q", tc.now, tc.onlineRenewed, got, tc.want)
			}
		})
	}
}

// TestEvaluateReadUntrustedClockWithholdsContent is the restart and rollback rule:
// without a trustworthy time reference the client cannot know whether a deadline
// passed, so sensitive content is withheld even when the stored deadlines look
// comfortable. Returning allowed here would make every other check decorative.
func TestEvaluateReadUntrustedClockWithholdsContent(t *testing.T) {
	ctx := ReadContext{
		Mailbox:      leasedMailbox(1_000_000, 900_000),
		NowMs:        1000,
		ClockTrusted: false,
	}
	if got := EvaluateRead(ctx, true); got != ReadClockUnverified {
		t.Errorf("untrusted clock = %q, want %q", got, ReadClockUnverified)
	}
	if err := ValidateReadDenial(ReadClockUnverified); !errors.Is(err, ports.ErrConflict) {
		t.Errorf("clock denial class = %v, want conflict", err)
	}
}

// TestEvaluateReadDeletedMailboxYieldsNothing pins that a deleted or fully expired
// mailbox never serves content, regardless of how comfortable its timestamps look.
func TestEvaluateReadDeletedMailboxYieldsNothing(t *testing.T) {
	for _, status := range []string{"deleted", "expired"} {
		t.Run(status, func(t *testing.T) {
			m := leasedMailbox(1_000_000, 900_000)
			m.Status = status
			got := EvaluateRead(ReadContext{Mailbox: m, NowMs: 1000, ClockTrusted: true}, true)
			if got != ReadMailboxExpired {
				t.Errorf("status %s = %q, want %q", status, got, ReadMailboxExpired)
			}
			if err := ValidateReadDenial(got); !errors.Is(err, ports.ErrGone) {
				t.Errorf("class = %v, want gone (410)", err)
			}
		})
	}
}

// TestSelfHostedDoesNotEnforceTheLease proves the DEC-22 window is an official-only
// rule: a self-hosted node must not have a 60-second read window silently applied to
// it because the mailbox carries a zero-value lease field.
func TestSelfHostedDoesNotEnforceTheLease(t *testing.T) {
	m := leasedMailbox(10_000, 0) // a node that never issues a lease
	ctx := ReadContext{Mailbox: m, NowMs: 9_000, ClockTrusted: true}
	if got := EvaluateRead(ctx, false); got != ReadAllowed {
		t.Errorf("self-hosted read = %q, want allowed", got)
	}
	if got := EvaluateRead(ctx, true); got != ReadLeaseExpired {
		t.Errorf("official read with a spent lease = %q, want lease expired", got)
	}
	if LeaseEnforcedFor(domain.DeploymentSelfHosted) {
		t.Error("self-hosted must not enforce the official lease")
	}
	if !LeaseEnforcedFor(domain.DeploymentOfficial) {
		t.Error("official must enforce the lease")
	}
}

// TestRenewedLeaseNeverExceedsReadUntil pins the cap §12.2 requires: a renewal
// grants at most its window and never outlives the content's own deadline.
func TestRenewedLeaseNeverExceedsReadUntil(t *testing.T) {
	const now = 1_000
	const window = 60_000

	t.Run("capped by read_until", func(t *testing.T) {
		m := domain.TenantMailbox{ReadUntilMs: now + 30_000, OfflineReadLeaseUntilMs: now}
		got := RenewedLeaseUntil(m, now, window)
		if got != m.ReadUntilMs {
			t.Errorf("renewed = %d, want the read deadline %d", got, m.ReadUntilMs)
		}
	})

	t.Run("full window when the content outlives it", func(t *testing.T) {
		m := domain.TenantMailbox{ReadUntilMs: now + 600_000, OfflineReadLeaseUntilMs: now}
		got := RenewedLeaseUntil(m, now, window)
		if got != now+window {
			t.Errorf("renewed = %d, want %d", got, now+window)
		}
	})

	t.Run("never shortens an existing lease", func(t *testing.T) {
		m := domain.TenantMailbox{ReadUntilMs: now + 600_000, OfflineReadLeaseUntilMs: now + 120_000}
		got := RenewedLeaseUntil(m, now, window)
		if got != m.OfflineReadLeaseUntilMs {
			t.Errorf("renewed = %d, want the existing later lease %d", got, m.OfflineReadLeaseUntilMs)
		}
	})
}

// TestClientClockTrustedRejectsRollback is the wall-clock rule §9.7 states: a clock
// that moved backwards must not be able to extend a lease, and a client with no
// prior reference has nothing trustworthy to compare against.
func TestClientClockTrustedRejectsRollback(t *testing.T) {
	cases := map[string]struct {
		last, elapsed, highest int64
		want                   bool
	}{
		"advancing normally":                {1000, 500, 1400, true},
		"exactly reaching the high water":   {1000, 400, 1400, true},
		"rolled back behind the high water": {1000, 100, 1400, false},
		"no prior server time":              {0, 500, 1400, false},
		"no high water mark":                {1000, 500, 0, false},
		"negative elapsed time":             {1000, -1, 1400, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ClientClockTrusted(tc.last, tc.elapsed, tc.highest); got != tc.want {
				t.Errorf("ClientClockTrusted(%d,%d,%d) = %v, want %v", tc.last, tc.elapsed, tc.highest, got, tc.want)
			}
		})
	}
}

// TestDenialMappingIsTotal keeps the closed set honest: every denial must map to a
// distinguishable class, so a handler cannot accidentally treat a spent lease as a
// missing resource.
func TestDenialMappingIsTotal(t *testing.T) {
	if err := ValidateReadDenial(ReadAllowed); err != nil {
		t.Errorf("allowed denial produced %v", err)
	}
	seen := map[error]ReadDenial{}
	for _, denial := range []ReadDenial{ReadMailboxExpired, ReadContentExpired, ReadLeaseExpired, ReadClockUnverified} {
		err := ValidateReadDenial(denial)
		if err == nil {
			t.Errorf("%q mapped to no error", denial)
			continue
		}
		seen[err] = denial
	}
	if len(seen) != 4 {
		t.Errorf("four denials mapped to %d distinct outcomes", len(seen))
	}
}
