//go:build sqlite_fts5

package imap

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nexusmail/internal/domain"
)

// silentAfter passes traffic through until the client writes a command containing
// trigger, then withholds every byte the server sends back until the connection is
// closed: a provider that accepted the command and went quiet, or a half-open
// socket a NAT dropped without a RST.
type silentAfter struct {
	net.Conn
	trigger []byte
	tripped *atomic.Bool
	closed  chan struct{}
	once    sync.Once
}

func (c *silentAfter) Write(payload []byte) (int, error) {
	if bytes.Contains(bytes.ToUpper(payload), c.trigger) {
		c.tripped.Store(true)
	}
	return c.Conn.Write(payload)
}

func (c *silentAfter) Read(payload []byte) (int, error) {
	n, err := c.Conn.Read(payload)
	if c.tripped.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *silentAfter) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestStopClosesAStalledIdleConnection covers the connection nothing could close.
// Only the command connection was registered on the runtime, so Stop and
// StopAccount could cancel the IDLE loop's context but not reach its socket. When
// the loop was inside a blocking command — the SELECT before IDLE, or the DONE on a
// refresh — on a provider gone quiet, it waited out the 30-minute IDLE stall window,
// and Stop, which waits for every loop, held shutdown for that long.
func TestStopClosesAStalledIdleConnection(t *testing.T) {
	h := newHarness(t)
	var tripped atomic.Bool
	inner := h.supervisor.dial
	h.supervisor.dial = func(ctx context.Context, account domain.Account) (net.Conn, error) {
		conn, err := inner(ctx, account)
		if err != nil {
			return nil, err
		}
		// The command loop only EXAMINEs; SELECT is the IDLE loop's.
		return &silentAfter{Conn: conn, trigger: []byte(" SELECT "), tripped: &tripped, closed: make(chan struct{})}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, func() bool { return tripped.Load() })
	// Let the loop settle into the blocked Wait.
	time.Sleep(200 * time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		h.supervisor.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop is still waiting on an IDLE connection stalled inside a command")
	}
}
