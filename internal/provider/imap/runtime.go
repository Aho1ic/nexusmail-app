package imap

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"nexusmail/internal/domain"

	"github.com/emersion/go-imap/v2/imapclient"
)

// Per-account runtime state and the two-level lock over the command connection.

type runtime struct {
	account domain.Account
	cancel  context.CancelFunc
	syncReq chan int64
	cmdMu   sync.Mutex
	// urgent counts foreground waiters for cmdMu. Background body prefetch
	// yields while it is non-zero so a new-mail sync never queues behind a
	// backlog of body fetches.
	urgent atomic.Int32
	client atomic.Pointer[imapclient.Client]
	// idle is the IDLE loop's connection, registered so Stop and StopAccount can
	// close it. Cancelling the loop's context is not enough: the commands it sends
	// (SELECT, IDLE, DONE on a refresh) block on the socket where ctx cannot reach
	// them, for up to the 30-minute IDLE stall window on a provider gone quiet. It
	// may hold a client the loop has already closed; closing it again is harmless.
	idle atomic.Pointer[imapclient.Client]
	// authFailures counts consecutive IMAP auth rejections that no token-level
	// verdict corroborates, so one transient rejection cannot park the account.
	// Both loops write it: an account whose credentials are genuinely dead fails
	// on both, which reaches the threshold sooner, and either loop authenticating
	// successfully clears it. Reset via authSucceeded, never assigned directly.
	authFailures atomic.Int32
}

// authSucceeded records that this account authenticated, retiring any unconfirmed
// auth rejections counted against it.
func (rt *runtime) authSucceeded() { rt.authFailures.Store(0) }

// stop cancels both loops and closes both connections, which is what interrupts a
// loop blocked inside a command. The cancel comes first: a loop that registers a
// connection after the close below then sees its context done and closes it itself.
func (rt *runtime) stop() {
	rt.cancel()
	if client := rt.client.Load(); client != nil {
		_ = client.Close()
	}
	if client := rt.idle.Load(); client != nil {
		_ = client.Close()
	}
}

// lock claims the command connection for sync or user-facing work.
func (rt *runtime) lock() {
	rt.urgent.Add(1)
	rt.cmdMu.Lock()
	rt.urgent.Add(-1)
}

func (rt *runtime) unlock() { rt.cmdMu.Unlock() }

// withLock runs fn under the foreground command lock and releases it even if fn
// panics. runAccountLoop recovers that panic and parks the account, so an unwind
// that skipped the unlock would leave cmdMu held forever: FetchBody, Archive and
// every other user action on this account would then block on it, which is a
// quieter outage than the crash the recover was added to prevent.
func (rt *runtime) withLock(fn func() error) error {
	rt.lock()
	defer rt.unlock()
	return fn()
}

// lockBackground claims the command connection for opportunistic prefetch and
// steps aside whenever foreground work is waiting.
//
// It never parks in cmdMu.Lock(). A foreground holder has already brought urgent
// back to 0 by the time it owns the lock, so "no foreground waiter" is exactly
// what a long sync looks like from here, and a blocking Lock() then waited out the
// whole sync where ctx could not reach it: the prefetch deadline expired inside
// it, and the worker took the lock anyway for a fetch whose writes were bound to
// fail. TryLock with a short poll keeps ctx in charge, and both conditions are
// checked again once the lock is held — a foreground caller that arrived in
// between still goes first, and an expired caller does not keep the connection.
func (rt *runtime) lockBackground(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if rt.urgent.Load() == 0 && rt.cmdMu.TryLock() {
			if rt.urgent.Load() == 0 && ctx.Err() == nil {
				return true
			}
			rt.cmdMu.Unlock()
		}
		timer := time.NewTimer(backgroundLockRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (s *Supervisor) requestSync(rt *runtime) {
	select {
	case rt.syncReq <- 0:
	default:
	}
}

func (s *Supervisor) RequestMailbox(ctx context.Context, mailboxID int64) error {
	mailbox, err := s.repo.GetMailbox(ctx, mailboxID)
	if err != nil {
		return err
	}
	rt, err := s.runtime(mailbox.AccountID)
	if err != nil {
		return err
	}
	now := time.Now()
	if prev, ok := s.lastSyncReq.Load(mailboxID); ok {
		if now.Sub(prev.(time.Time)) < requestSyncCooldown {
			return nil
		}
	}
	s.lastSyncReq.Store(mailboxID, now)
	select {
	case rt.syncReq <- mailboxID:
	default:
	}
	return nil
}

func (s *Supervisor) closeCommand(rt *runtime, client *imapclient.Client) {
	rt.client.CompareAndSwap(client, nil)
	_ = client.Close()
}
