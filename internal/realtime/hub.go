package realtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"nexusmail/internal/ports"

	"github.com/coder/websocket"
)

type Hub struct {
	mu      sync.RWMutex
	clients map[*client]struct{}
	seq     atomic.Uint64
}

type client struct {
	conn *websocket.Conn
	send chan []byte
	done chan struct{}
	once sync.Once
}

func (c *client) stop() {
	c.once.Do(func() {
		close(c.done)
		if c.conn != nil {
			_ = c.conn.CloseNow()
		}
	})
}

func New() *Hub { return &Hub{clients: make(map[*client]struct{})} }

func (h *Hub) Publish(event ports.Event) {
	event.Sequence = h.seq.Add(1)
	if event.OccurredAt == 0 {
		event.OccurredAt = time.Now().UnixMilli()
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		select {
		case c.send <- payload:
		default:
			// A client that cannot take an event within a 64-deep buffer is not
			// reading, so it is dropped rather than allowed to block every other
			// subscriber behind it. Logged because the browser sees this as a
			// socket that closed for no stated reason and reconnects, and without
			// a line here there is nothing on the server that says why.
			slog.Warn("realtime client dropped: send buffer full",
				"buffer", cap(c.send), "event_type", event.Type, "sequence", event.Sequence)
			c.stop()
		}
	}
}

// keepaliveInterval bounds how long a silently dead connection can look
// healthy. Without it a client can wait indefinitely for events that are being
// written into a broken socket.
const keepaliveInterval = 20 * time.Second

func (h *Hub) Serve(ctx context.Context, conn *websocket.Conn) {
	readCtx := conn.CloseRead(ctx)
	c := &client{conn: conn, send: make(chan []byte, 64), done: make(chan struct{})}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		c.stop()
	}()
	keepalive := time.NewTicker(keepaliveInterval)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-readCtx.Done():
			return
		case <-c.done:
			return
		case <-keepalive.C:
			pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return
			}
		case payload := <-c.send:
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(writeCtx, websocket.MessageText, payload)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// OwnedHub publishes events scoped to a single owner, so a subscriber only receives
// events for resources it owns.
//
// The unscoped Hub is what the embedded single-user instance uses, where every
// socket belongs to the one owner and filtering would be ceremony. A multi-tenant
// deployment cannot use it: an event carrying another tenant's mailbox or message id
// is an existence oracle even when it carries no content, and the ids are enough to
// confirm that a mailbox exists and is receiving. This type exists so the hosted data
// plane has something correct to subscribe to rather than a note in a task log.
//
// The owner is a property of the connection, not of the event's payload: the
// publisher states which owner an event belongs to, and the hub trusts that field
// only because it is set by the server-side publisher from the resource it just
// committed. A client-supplied owner never reaches this path.
type OwnedHub struct {
	mu      sync.RWMutex
	clients map[*ownedClient]struct{}
	seq     atomic.Uint64
}

type ownedClient struct {
	owner string
	conn  *websocket.Conn
	send  chan []byte
	done  chan struct{}
	once  sync.Once
}

func (c *ownedClient) stop() {
	c.once.Do(func() {
		close(c.done)
		if c.conn != nil {
			_ = c.conn.CloseNow()
		}
	})
}

// NewOwnedHub builds an owner-scoped hub.
func NewOwnedHub() *OwnedHub {
	return &OwnedHub{clients: make(map[*ownedClient]struct{})}
}

// PublishOwned delivers an event to the owner's subscribers only. An empty owner
// publishes to nobody: an event with no owner is a bug in the caller, and delivering
// it to everyone would turn that bug into a cross-tenant leak.
func (h *OwnedHub) PublishOwned(owner string, event ports.Event) {
	if owner == "" {
		slog.Warn("realtime: refusing to publish an ownerless event", "event_type", event.Type)
		return
	}
	// The owner is echoed on the wire so a client can assert it received nothing for
	// anyone else; it is not required to route.
	event.Sequence = h.seq.Add(1)
	if event.OccurredAt == 0 {
		event.OccurredAt = time.Now().UnixMilli()
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		if c.owner != owner {
			continue
		}
		select {
		case c.send <- payload:
		default:
			slog.Warn("realtime: owner client dropped, send buffer full",
				"buffer", cap(c.send), "event_type", event.Type, "sequence", event.Sequence)
			c.stop()
		}
	}
}

// ServeOwned registers a connection for one owner and streams that owner's events
// until the context ends.
func (h *OwnedHub) ServeOwned(ctx context.Context, conn *websocket.Conn, owner string) {
	if owner == "" {
		_ = conn.Close(websocket.StatusPolicyViolation, "owner required")
		return
	}
	readCtx := conn.CloseRead(ctx)
	c := &ownedClient{owner: owner, conn: conn, send: make(chan []byte, 64), done: make(chan struct{})}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		c.stop()
	}()

	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-readCtx.Done():
			return
		case <-c.done:
			return
		case <-ticker.C:
			if err := conn.Ping(readCtx); err != nil {
				return
			}
		case payload := <-c.send:
			writeCtx, cancel := context.WithTimeout(readCtx, 10*time.Second)
			err := conn.Write(writeCtx, websocket.MessageText, payload)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// SubscriberCount reports how many sockets are attached to an owner. Used by tests to
// assert that a revoked or finished connection actually left the hub.
func (h *OwnedHub) SubscriberCount(owner string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	count := 0
	for c := range h.clients {
		if c.owner == owner {
			count++
		}
	}
	return count
}
