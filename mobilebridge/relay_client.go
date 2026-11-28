package mobilebridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// relayLANConnectTimeout bounds reaching the Mac itself, which is on the same network.
	relayLANConnectTimeout = 3 * time.Second
	// relayPreferFor is how long a server that failed on the phone's own path goes through the relay first.
	relayPreferFor = 30 * time.Minute
)

// relayRoute is the phone's way to its Mac: the addresses Bonjour found, the pairing key and the name the phone gives
// itself. Servers whose own path failed are remembered here, so the next connection to them does not wait out a
// timeout again.
type relayRoute struct {
	addresses []string
	key       []byte
	device    string

	mu        sync.Mutex
	working   string
	preferred map[string]time.Time
}

var relayClient struct {
	sync.RWMutex
	route *relayRoute
}

var (
	relayTunnelCount atomic.Int64
	relayLastUsed    atomic.Int64
)

// directDial is a direct connection; a variable only so tests can make the phone's own path fail.
var directDial = func(ctx context.Context, address string, timeout time.Duration) (net.Conn, error) {
	return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", address)
}

// MailRelayRouteStatus is what the phone's settings show about its relay route.
type MailRelayRouteStatus struct {
	Configured bool
	// Tunnels is how many connections go through the relay now.
	Tunnels int
	// LastUsedMs is when a connection last went through it, in Unix milliseconds; 0 before the first.
	LastUsedMs int64
}

// SetMailRelayRoute lets later mail connections fall back to the person's Mac when their own path fails. addresses
// are host:port pairs (newline or comma separated) where Bonjour found the Mac's relay; keyBase64 is the pairing key;
// deviceName is how this device appears on the Mac. No addresses or no key removes the route. Connections already
// open keep their path.
func SetMailRelayRoute(addresses string, keyBase64 string, deviceName string) error {
	var list []string
	for _, field := range strings.FieldsFunc(addresses, func(r rune) bool { return r == '\n' || r == ',' }) {
		field = strings.TrimSpace(field)
		host, port, err := net.SplitHostPort(field)
		if err != nil || host == "" {
			return newError(CodeInvalidArgument, "relay address must be host:port")
		}
		if value, err := strconv.Atoi(port); err != nil || value < 1 || value > 65535 {
			return newError(CodeInvalidArgument, "relay address must be host:port")
		}
		list = append(list, field)
	}
	if len(list) == 0 || strings.TrimSpace(keyBase64) == "" {
		relayClient.Lock()
		relayClient.route = nil
		relayClient.Unlock()
		return nil
	}
	key, err := decodeRelayKey(keyBase64)
	if err != nil {
		return err
	}
	route := &relayRoute{addresses: list, key: key, device: relayDeviceName(deviceName), preferred: map[string]time.Time{}}
	relayClient.Lock()
	if old := relayClient.route; old != nil {
		// The Mac moved or another one appeared: what failed on the phone's own path still does.
		old.mu.Lock()
		for host, until := range old.preferred {
			route.preferred[host] = until
		}
		old.mu.Unlock()
	}
	relayClient.route = route
	relayClient.Unlock()
	return nil
}

// PingMailRelay checks in with the relay at address (host:port): both ends prove the pairing key, the Mac records
// this device as connected, and nothing is forwarded. A Mac with another key fails with auth_failed.
func PingMailRelay(address string, keyBase64 string, deviceName string) error {
	key, err := decodeRelayKey(keyBase64)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayLANConnectTimeout+relayHandshakeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: relayLANConnectTimeout}).DialContext(ctx, "tcp", address)
	if err != nil {
		return classify(err, ctx)
	}
	defer conn.Close()
	err = relayClientHandshake(ctx, conn, key, relayRequest{host: relayPingHost, port: 0, device: relayDeviceName(deviceName)})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errRelayUnauthenticated):
		return newError(CodeAuthFailed, "mail relay pairing key does not match")
	default:
		return classify(err, ctx)
	}
}

// GetMailRelayRouteStatus reports the phone's relay route.
func GetMailRelayRouteStatus() *MailRelayRouteStatus {
	relayClient.RLock()
	configured := relayClient.route != nil
	relayClient.RUnlock()
	return &MailRelayRouteStatus{
		Configured: configured, Tunnels: int(relayTunnelCount.Load()), LastUsedMs: relayLastUsed.Load(),
	}
}

func currentRelayRoute() *relayRoute {
	relayClient.RLock()
	defer relayClient.RUnlock()
	return relayClient.route
}

func (r *relayRoute) prefers(host string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.preferred[host]
	if ok && time.Now().After(until) {
		delete(r.preferred, host)
		return false
	}
	return ok
}

func (r *relayRoute) prefer(host string) {
	r.mu.Lock()
	r.preferred[host] = time.Now().Add(relayPreferFor)
	r.mu.Unlock()
}

// mailDial is mailDial with a route: the phone's own path first, unless that server already failed on it; the relay
// when the own path fails before the server answered. Targets the relay would refuse never try it.
func (r *relayRoute) mailDial(ctx context.Context, address string, directTimeout time.Duration) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	if err != nil || !relayTargetAllowed(host, port) {
		return primaryDial(ctx, address, directTimeout)
	}
	host = strings.ToLower(host)
	if r.prefers(host) {
		if conn, err := r.dial(ctx, address); err == nil {
			return conn, nil
		}
		// The Mac is gone or could not reach the server either; the own path may work again.
	}
	if directTimeout == 0 {
		// Leaves the caller's deadline room for the relay after a direct attempt that never connects.
		directTimeout = tcpConnectTimeout
	}
	conn, err := primaryDial(ctx, address, directTimeout)
	if err == nil {
		return &relayWatchConn{Conn: conn, onSilentFailure: func() { r.prefer(host) }}, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	relayed, relayErr := r.dial(ctx, address)
	if relayErr != nil {
		// The own path's failure says more about the server than the relay's.
		return nil, err
	}
	r.prefer(host)
	return relayed, nil
}

// dial opens a tunnel to address through the Mac, trying the address that worked last first.
func (r *relayRoute) dial(ctx context.Context, address string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(portText)
	if !relayTargetAllowed(host, port) {
		return nil, errRelayNotAllowed
	}
	ctx, cancel := context.WithTimeout(ctx, proxyConnectTimeout)
	defer cancel()
	r.mu.Lock()
	order := make([]string, 0, len(r.addresses))
	if r.working != "" {
		order = append(order, r.working)
	}
	for _, candidate := range r.addresses {
		if candidate != r.working {
			order = append(order, candidate)
		}
	}
	r.mu.Unlock()
	lastErr := errRelayUnreachable
	for _, relay := range order {
		conn, err := (&net.Dialer{Timeout: relayLANConnectTimeout, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", relay)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		err = relayClientHandshake(ctx, conn, r.key, relayRequest{host: host, port: port, device: r.device})
		if err != nil {
			_ = conn.Close()
			lastErr = err
			if errors.Is(err, errRelayUnauthenticated) && ctx.Err() == nil {
				continue // another device answering at that address, or a Mac with an older key
			}
			break
		}
		r.mu.Lock()
		r.working = relay
		r.mu.Unlock()
		relayTunnelCount.Add(1)
		relayLastUsed.Store(time.Now().UnixMilli())
		return &relayTunnelConn{Conn: conn}, nil
	}
	return nil, lastErr
}

// relayTunnelConn counts a tunnel while it is open.
type relayTunnelConn struct {
	net.Conn
	once sync.Once
}

func (c *relayTunnelConn) Close() error {
	c.once.Do(func() { relayTunnelCount.Add(-1) })
	return c.Conn.Close()
}

// relayWatchConn is a connection on the phone's own path to a server the relay could also reach. A path that is cut
// after the connect (a reset on the TLS hello, or silence) fails the first read before the server sent a byte; the
// server then goes through the relay for a while, and the caller's retry takes it.
type relayWatchConn struct {
	net.Conn
	onSilentFailure func()
	answered        atomic.Bool
	once            sync.Once
}

func (c *relayWatchConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.answered.Store(true)
	} else if err != nil && !c.answered.Load() && !errors.Is(err, net.ErrClosed) {
		c.once.Do(c.onSilentFailure)
	}
	return n, err
}

// MailRelayLoopback is a SOCKS5 entry on this device's loopback interface for the app's own HTTPS requests (OAuth
// token refresh, server discovery): URLSession takes a SOCKS5 proxy but not the relay's handshake. What it receives
// takes the same path as every mail connection, the relay included. The user name and password are new for every
// process, so other apps on the device cannot use it.
type MailRelayLoopback struct {
	Host     string
	Port     int
	Username string
	Password string
}

var relayLoopback struct {
	sync.Mutex
	info *MailRelayLoopback
}

// StartMailRelayLoopback starts the loopback entry once per process and returns where it is.
func StartMailRelayLoopback() (*MailRelayLoopback, error) {
	relayLoopback.Lock()
	defer relayLoopback.Unlock()
	if info := relayLoopback.info; info != nil {
		copied := *info
		return &copied, nil
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, newError(CodeNetwork, "loopback proxy could not listen")
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		_ = listener.Close()
		return nil, newError(CodeInternal, "loopback proxy could not create a password")
	}
	info := &MailRelayLoopback{
		Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
		Username: hex.EncodeToString(secret[:16]), Password: hex.EncodeToString(secret[16:]),
	}
	go serveRelayLoopback(listener, info.Username, info.Password)
	relayLoopback.info = info
	copied := *info
	return &copied, nil
}

func serveRelayLoopback(listener net.Listener, user, password string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go handleRelayLoopback(conn, user, password)
	}
}

// handleRelayLoopback serves one SOCKS5 CONNECT (RFC 1928) with user name and password (RFC 1929).
func handleRelayLoopback(conn net.Conn, user, password string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(relayHandshakeTimeout))
	header := make([]byte, 2)
	if _, err := io.ReadFull(conn, header); err != nil || header[0] != 5 {
		return
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	offered := false
	for _, method := range methods {
		offered = offered || method == 2
	}
	if !offered {
		_, _ = conn.Write([]byte{5, 0xff})
		return
	}
	if _, err := conn.Write([]byte{5, 2}); err != nil {
		return
	}
	readField := func() ([]byte, bool) {
		size := make([]byte, 1)
		if _, err := io.ReadFull(conn, size); err != nil {
			return nil, false
		}
		field := make([]byte, int(size[0]))
		_, err := io.ReadFull(conn, field)
		return field, err == nil
	}
	version := make([]byte, 1)
	if _, err := io.ReadFull(conn, version); err != nil || version[0] != 1 {
		return
	}
	gotUser, ok := readField()
	if !ok {
		return
	}
	gotPassword, ok := readField()
	if !ok {
		return
	}
	userOK := subtle.ConstantTimeCompare(gotUser, []byte(user)) == 1
	passwordOK := subtle.ConstantTimeCompare(gotPassword, []byte(password)) == 1
	if !userOK || !passwordOK {
		_, _ = conn.Write([]byte{1, 1})
		return
	}
	if _, err := conn.Write([]byte{1, 0}); err != nil {
		return
	}
	request := make([]byte, 4)
	if _, err := io.ReadFull(conn, request); err != nil || request[0] != 5 {
		return
	}
	reply := func(code byte) { _, _ = conn.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0}) }
	var host string
	switch request[3] {
	case 1:
		raw := make([]byte, 4)
		if _, err := io.ReadFull(conn, raw); err != nil {
			return
		}
		host = net.IP(raw).String()
	case 3:
		name, ok := readField()
		if !ok || len(name) == 0 {
			return
		}
		host = string(name)
	case 4:
		raw := make([]byte, 16)
		if _, err := io.ReadFull(conn, raw); err != nil {
			return
		}
		host = net.IP(raw).String()
	default:
		reply(8)
		return
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBytes); err != nil {
		return
	}
	if request[1] != 1 {
		reply(7)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxyConnectTimeout+relayHandshakeTimeout)
	upstream, err := mailDial(ctx, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(portBytes)))), tcpConnectTimeout)
	cancel()
	if err != nil {
		reply(5)
		return
	}
	reply(0)
	_ = conn.SetDeadline(time.Time{})
	relayPipe(conn, upstream)
}
