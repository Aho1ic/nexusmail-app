package mobilebridge

import (
	"context"
	"crypto/hmac"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// relayPreferredPort is tried first so a phone that last saw the Mac before it restarted still finds it there; any
// free port is used when it is taken, and Bonjour announces whichever it is.
const relayPreferredPort = 47993

// relayMaxConnections bounds handshakes and tunnels together. A phone keeps a few per mailbox (commands, IDLE).
const relayMaxConnections = 64

// relaySeenWindow is how long a device counts as connected after its last check-in or tunnel. The phone checks in
// every minute while it is in front; a sync's tunnels last seconds, so open tunnels alone would hardly ever show it.
const relaySeenWindow = 3 * time.Minute

// MailRelayStatus is what the Mac's settings show about its relay.
type MailRelayStatus struct {
	Running bool
	Port    int
	// Tunnels is how many connections are being forwarded now.
	Tunnels int
	// Devices names the devices connected now (a tunnel open, or a check-in or tunnel within the last three minutes),
	// one per line, as the devices named themselves.
	Devices string
	// Refused counts connections turned away since the relay started: a wrong key or a target it does not forward.
	Refused int
	// LastActiveMs is when a tunnel last opened, in Unix milliseconds; 0 before the first.
	LastActiveMs int64
}

type relayServer struct {
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc

	// resolve and dial are the Mac's own network: its resolver and its mail path (the in-app proxy or a direct
	// connection). Both paths receive a checked address, never a name. Tests replace them.
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	dial    func(ctx context.Context, address string) (net.Conn, error)

	mu         sync.Mutex
	key        []byte
	conns      map[net.Conn]struct{}
	tunnels    map[net.Conn]string
	seen       map[string]time.Time
	refused    int
	lastActive time.Time
	wg         sync.WaitGroup
}

var relayHost struct {
	sync.Mutex
	server *relayServer
}

// StartMailRelay starts forwarding for the person's other devices on this machine's network, or, when it already
// runs, replaces its key. keyBase64 is the 32-byte pairing key. It returns the TCP port, which the app announces with
// Bonjour. Outgoing connections take this machine's mail path: the proxy set with SetMailProxy, or a direct connection.
func StartMailRelay(keyBase64 string) (int, error) {
	key, err := decodeRelayKey(keyBase64)
	if err != nil {
		return 0, err
	}
	relayHost.Lock()
	defer relayHost.Unlock()
	if relayHost.server != nil {
		relayHost.server.setKey(key)
		return relayHost.server.port(), nil
	}
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(relayPreferredPort))
	if err != nil {
		listener, err = net.Listen("tcp", ":0")
	}
	if err != nil {
		return 0, newError(CodeNetwork, "mail relay could not listen")
	}
	server := newRelayServer(listener, key)
	relayHost.server = server
	go server.serve()
	return server.port(), nil
}

// StopMailRelay stops listening and closes every tunnel. Without a running relay it does nothing.
func StopMailRelay() {
	relayHost.Lock()
	server := relayHost.server
	relayHost.server = nil
	relayHost.Unlock()
	if server != nil {
		server.close()
	}
}

// GetMailRelayStatus reports the relay of this process; Running is false when it is stopped.
func GetMailRelayStatus() *MailRelayStatus {
	relayHost.Lock()
	server := relayHost.server
	relayHost.Unlock()
	if server == nil {
		return &MailRelayStatus{}
	}
	return server.status()
}

func newRelayServer(listener net.Listener, key []byte) *relayServer {
	ctx, cancel := context.WithCancel(context.Background())
	return &relayServer{
		listener: listener,
		ctx:      ctx,
		cancel:   cancel,
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial: func(ctx context.Context, address string) (net.Conn, error) {
			return mailDial(ctx, address, tcpConnectTimeout)
		},
		key:     key,
		conns:   map[net.Conn]struct{}{},
		tunnels: map[net.Conn]string{},
		seen:    map[string]time.Time{},
	}
}

func (s *relayServer) port() int {
	if address, ok := s.listener.Addr().(*net.TCPAddr); ok {
		return address.Port
	}
	return 0
}

func (s *relayServer) setKey(key []byte) {
	s.mu.Lock()
	s.key = key
	s.mu.Unlock()
}

func (s *relayServer) currentKey() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key
}

func (s *relayServer) status() *MailRelayStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := map[string]bool{}
	for _, name := range s.tunnels {
		names[relayShownName(name)] = true
	}
	for name, at := range s.seen {
		if time.Since(at) <= relaySeenWindow {
			names[relayShownName(name)] = true
		} else {
			delete(s.seen, name)
		}
	}
	devices := make([]string, 0, len(names))
	for name := range names {
		devices = append(devices, name)
	}
	sort.Strings(devices)
	status := &MailRelayStatus{
		Running: s.ctx.Err() == nil, Port: s.port(), Tunnels: len(s.tunnels), Devices: strings.Join(devices, "\n"),
		Refused: s.refused,
	}
	if !s.lastActive.IsZero() {
		status.LastActiveMs = s.lastActive.UnixMilli()
	}
	return status
}

func relayShownName(name string) string {
	if name == "" {
		return "?"
	}
	return name
}

func (s *relayServer) markSeen(device string) {
	s.mu.Lock()
	s.seen[device] = time.Now()
	s.mu.Unlock()
}

func (s *relayServer) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			var transient interface{ Timeout() bool }
			if errors.As(err, &transient) && transient.Timeout() {
				continue
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if s.ctx.Err() != nil || len(s.conns) >= relayMaxConnections {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer s.forget(conn)
			s.handle(conn)
		}()
	}
}

func (s *relayServer) forget(conn net.Conn) {
	_ = conn.Close()
	s.mu.Lock()
	delete(s.conns, conn)
	delete(s.tunnels, conn)
	s.mu.Unlock()
}

func (s *relayServer) close() {
	s.cancel()
	_ = s.listener.Close()
	s.mu.Lock()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *relayServer) countRefused() {
	s.mu.Lock()
	s.refused++
	s.mu.Unlock()
}

func (s *relayServer) handle(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(relayHandshakeTimeout))
	request, ok := s.handshake(conn)
	if !ok {
		return
	}
	reply := func(status byte) { _, _ = conn.Write([]byte{status}) }
	if request.isPing() {
		s.markSeen(request.device)
		reply(relayStatusOK)
		return
	}
	if !relayTargetAllowed(request.host, request.port) {
		s.countRefused()
		reply(relayStatusNotAllowed)
		return
	}
	// Reaching the server has a time of its own, and the answer must still be writable after it.
	_ = conn.SetDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(s.ctx, relayConnectTimeout)
	upstream, status := s.connect(ctx, request.host, request.port)
	cancel()
	if status != relayStatusOK {
		if status == relayStatusNotAllowed {
			s.countRefused()
		}
		reply(status)
		return
	}
	reply(relayStatusOK)
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		_ = upstream.Close()
		return
	}
	s.tunnels[conn] = request.device
	s.lastActive = time.Now()
	s.seen[request.device] = s.lastActive
	s.mu.Unlock()
	relayPipe(conn, upstream)
	s.markSeen(request.device)
}

// handshake runs the Mac's half of NMR1. A connection that does not speak it, or proves a different key, gets no
// tunnel; nothing about it is logged.
func (s *relayServer) handshake(conn net.Conn) (relayRequest, bool) {
	hello := make([]byte, len(relayMagic)+relayNonceSize)
	if _, err := io.ReadFull(conn, hello); err != nil || string(hello[:len(relayMagic)]) != relayMagic {
		return relayRequest{}, false
	}
	key := s.currentKey()
	clientNonce := hello[len(relayMagic):]
	serverNonce, err := relayNonce()
	if err != nil {
		return relayRequest{}, false
	}
	if _, err := conn.Write(append(serverNonce, relayProof(key, relayServerLabel, clientNonce, serverNonce)...)); err != nil {
		return relayRequest{}, false
	}
	header := make([]byte, 2)
	if _, err := io.ReadFull(conn, header); err != nil {
		return relayRequest{}, false
	}
	length := int(binary.BigEndian.Uint16(header))
	if length < 4 || length > relayMaxRequest {
		_, _ = conn.Write([]byte{relayStatusBadRequest})
		return relayRequest{}, false
	}
	body := make([]byte, length+relayProofSize)
	if _, err := io.ReadFull(conn, body); err != nil {
		return relayRequest{}, false
	}
	payload, proof := body[:length], body[length:]
	if !hmac.Equal(proof, relayProof(key, relayClientLabel, clientNonce, serverNonce, payload)) {
		s.countRefused()
		_, _ = conn.Write([]byte{relayStatusUnauthenticated})
		return relayRequest{}, false
	}
	request, err := decodeRelayRequest(payload)
	if err != nil {
		_, _ = conn.Write([]byte{relayStatusBadRequest})
		return relayRequest{}, false
	}
	return request, true
}

// connect reaches an allowed target on the Mac's own path. A name is resolved here, and any address of it inside a
// private or reserved range refuses the whole name. The tunnel then goes to one of the checked addresses, directly or
// through the in-app proxy alike: the proxy is handed the address, never the name, so a second resolution on the
// proxy's side cannot point the tunnel somewhere this check did not see. The phone's TLS runs end to end inside the
// tunnel and still verifies the certificate against the name it asked for; the Mac never terminates it. A name the
// Mac cannot resolve is not connected at all, proxy or not: there is nothing to check it against.
func (s *relayServer) connect(ctx context.Context, host string, port int) (net.Conn, byte) {
	portText := strconv.Itoa(port)
	if addr, err := netip.ParseAddr(host); err == nil {
		conn, err := s.dial(ctx, net.JoinHostPort(addr.String(), portText))
		if err != nil {
			return nil, relayStatusUnreachable
		}
		return conn, relayStatusOK
	}
	addresses, resolveErr := s.resolve(ctx, host)
	for _, addr := range addresses {
		if !relayPublicAddress(addr, true) {
			return nil, relayStatusNotAllowed
		}
	}
	if resolveErr != nil || len(addresses) == 0 {
		return nil, relayStatusUnreachable
	}
	for _, addr := range addresses {
		conn, err := s.dial(ctx, net.JoinHostPort(addr.Unmap().String(), portText))
		if err == nil {
			return conn, relayStatusOK
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, relayStatusUnreachable
}
