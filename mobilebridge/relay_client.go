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
	// relayHeadStart is how long the phone's own path has to connect before the relay is tried beside it. A network that
	// drops packets to the server answers nothing, and waiting out the connect timeout used up the time its callers
	// have (2026-12-07: the Gmail token request gave up before the Mac was asked).
	relayHeadStart = time.Second
	// relayHelloTimeout is how long a server on the phone's own path has to answer a TLS hello from the loopback entry
	// before the hello goes to it through the relay instead.
	relayHelloTimeout = 5 * time.Second
	// relayPreferFor is how long a server that failed on the phone's own path goes through the relay first.
	relayPreferFor = 30 * time.Minute
)

// relayTunnelTimeout bounds opening a tunnel as a whole: reaching the Mac, which takes milliseconds when it is there,
// and the Mac reaching the server. A login has 25 seconds (dialTimeout), and where the relay goes first the phone's own
// path needs the rest of them. A variable only so tests can shorten it.
var relayTunnelTimeout = 17 * time.Second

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
	// relayLastFailure is why the last tunnel through the Mac did not open; empty after one that did. The error a caller
	// sees is the own path's, so this is the only trace of the relay's.
	relayLastFailure atomic.Value
)

// relayTunnels holds the tunnels open now, so turning the relay off can close them: a connection left open (an
// IDLE above all) kept carrying mail through the Mac after the person turned it off (2026-12-01 R80).
var relayTunnels struct {
	sync.Mutex
	open map[*relayTunnelConn]struct{}
}

// closeRelayTunnels closes every tunnel open now. Their mail reconnects on the path the route now gives.
func closeRelayTunnels() {
	relayTunnels.Lock()
	open := relayTunnels.open
	relayTunnels.open = nil
	relayTunnels.Unlock()
	for tunnel := range open {
		_ = tunnel.Close()
	}
}

// directDial is a direct connection; a variable only so tests can make the phone's own path fail. Once an IPv6 path
// has stalled (preferIPv4), it tries IPv4 first and still falls back to any family: an IPv6-only network (NAT64 on
// cellular) has no IPv4 route, and the preference must not cut it off.
var directDial = func(ctx context.Context, address string, timeout time.Duration) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	if preferIPv4.Load() {
		if conn, err := dialer.DialContext(ctx, "tcp4", address); err == nil || ctx.Err() != nil {
			return conn, err
		}
	}
	return dialer.DialContext(ctx, "tcp", address)
}

// preferIPv4 is set for the rest of the process once a connection that went out over IPv6 stalled before TLS and
// the same connection over IPv4 worked.
var preferIPv4 atomic.Bool

// fallsBackToIPv4 is whether a failed attempt is worth repeating over IPv4: it went out directly (not through the
// mail proxy or the Mac relay, whose paths are theirs to choose) over IPv6, and the caller has time left.
func fallsBackToIPv4(ctx context.Context, conn net.Conn) bool {
	if conn == nil || ctx.Err() != nil || preferIPv4.Load() || mailProxied() || currentRelayRoute() != nil {
		return false
	}
	remote, ok := conn.RemoteAddr().(*net.TCPAddr)
	return ok && remote.IP.To4() == nil
}

// MailRelayRouteStatus is what the phone's settings show about its relay route.
type MailRelayRouteStatus struct {
	Configured bool
	// Tunnels is how many connections go through the relay now.
	Tunnels int
	// LastUsedMs is when a connection last went through it, in Unix milliseconds; 0 before the first.
	LastUsedMs int64
	// LastFailure is a fixed phrase for why the last tunnel through the relay did not open; empty after one that did.
	LastFailure string
}

// SetMailRelayRoute lets later mail connections fall back to the person's Mac when their own path fails. addresses
// are host:port pairs (newline or comma separated) where Bonjour found the Mac's relay; keyBase64 is the pairing key;
// deviceName is how this device appears on the Mac. No addresses or no key removes the route and closes the
// tunnels still open through it; a changed route leaves open connections on their path.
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
		closeRelayTunnels()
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
	failure, _ := relayLastFailure.Load().(string)
	return &MailRelayRouteStatus{
		Configured: configured, Tunnels: int(relayTunnelCount.Load()), LastUsedMs: relayLastUsed.Load(), LastFailure: failure,
	}
}

// noteRelayResult keeps the outcome of one attempt for GetMailRelayRouteStatus. An attempt that was cancelled (the own
// path won the race) says nothing about the relay.
func noteRelayResult(err error) {
	var timeout net.Error
	switch {
	case err == nil:
		relayLastFailure.Store("")
	case errors.Is(err, context.Canceled):
	case errors.Is(err, errRelayUnauthenticated), errors.Is(err, errRelayNotAllowed), errors.Is(err, errRelayUnreachable),
		errors.Is(err, errRelayServerSlow), errors.Is(err, errRelayBusy), errors.Is(err, errRelayBadRequest):
		relayLastFailure.Store(err.Error())
	case errors.As(err, &timeout) && timeout.Timeout():
		relayLastFailure.Store("the Mac did not answer in time")
	default:
		relayLastFailure.Store("the Mac could not be reached")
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
// as soon as the own path fails, or beside it when it has not connected within relayHeadStart. The first to connect
// is used. Targets the relay would refuse never try it.
func (r *relayRoute) mailDial(ctx context.Context, address string, directTimeout time.Duration) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	if err != nil || !relayTargetAllowed(host, port) {
		return primaryDial(ctx, address, directTimeout)
	}
	host = strings.ToLower(host)
	// Whether the relay has had its try in this call. One is enough: asked again, a Mac that could not reach the server
	// would spend what is left of the caller's time the same way.
	relayStarted := r.prefers(host)
	if relayStarted {
		if conn, err := r.dial(ctx, address); err == nil {
			return conn, nil
		}
		// The Mac is gone or could not reach the server either; the own path may work again.
	}
	if directTimeout == 0 {
		// Leaves the caller's deadline room for the relay after a direct attempt that never connects.
		directTimeout = tcpConnectTimeout
	}
	type attempt struct {
		conn    net.Conn
		err     error
		relayed bool
	}
	raceCtx, cancel := context.WithCancel(ctx)
	results := make(chan attempt, 2)
	pending := 1
	go func() {
		conn, err := primaryDial(raceCtx, address, directTimeout)
		results <- attempt{conn: conn, err: err}
	}()
	startRelay := func() {
		if relayStarted || ctx.Err() != nil {
			return
		}
		relayStarted = true
		pending++
		go func() {
			conn, err := r.dial(raceCtx, address)
			results <- attempt{conn: conn, err: err, relayed: true}
		}()
	}
	// The loser is cancelled, and closed if it connected meanwhile. A connection already made outlives the context.
	finish := func() {
		cancel()
		go func(left int) {
			for ; left > 0; left-- {
				if late := <-results; late.conn != nil {
					_ = late.conn.Close()
				}
			}
		}(pending)
	}
	headStart := time.NewTimer(relayHeadStart)
	defer headStart.Stop()
	var directErr error
	for pending > 0 {
		select {
		case <-headStart.C:
			startRelay()
		case result := <-results:
			pending--
			switch {
			case result.err == nil && result.relayed:
				finish()
				r.prefer(host)
				return result.conn, nil
			case result.err == nil:
				finish()
				return &relayWatchConn{Conn: result.conn, onSilentFailure: func() { r.prefer(host) }}, nil
			case !result.relayed:
				directErr = result.err
				startRelay()
			}
		}
	}
	cancel()
	// The own path's failure says more about the server than the relay's.
	return nil, directErr
}

// dial opens a tunnel to address through the Mac and notes how that went.
func (r *relayRoute) dial(ctx context.Context, address string) (net.Conn, error) {
	conn, err := r.openTunnel(ctx, address)
	noteRelayResult(err)
	return conn, err
}

// openTunnel tries the Mac's addresses, the one that worked last first.
func (r *relayRoute) openTunnel(ctx context.Context, address string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(portText)
	if !relayTargetAllowed(host, port) {
		return nil, errRelayNotAllowed
	}
	ctx, cancel := context.WithTimeout(ctx, relayTunnelTimeout)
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
		tunnel := &relayTunnelConn{Conn: conn}
		relayTunnels.Lock()
		if relayTunnels.open == nil {
			relayTunnels.open = map[*relayTunnelConn]struct{}{}
		}
		relayTunnels.open[tunnel] = struct{}{}
		relayTunnels.Unlock()
		return tunnel, nil
	}
	return nil, lastErr
}

// relayTunnelConn counts a tunnel while it is open.
type relayTunnelConn struct {
	net.Conn
	once sync.Once
}

func (c *relayTunnelConn) Close() error {
	c.once.Do(func() {
		relayTunnelCount.Add(-1)
		relayTunnels.Lock()
		delete(relayTunnels.open, c)
		relayTunnels.Unlock()
	})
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
// entry, so other apps on the device cannot use it.
type MailRelayLoopback struct {
	Host     string
	Port     int
	Username string
	Password string
}

// relayLoopbackProbeTimeout bounds asking the entry whether it still answers. A dead one refuses at once.
const relayLoopbackProbeTimeout = 500 * time.Millisecond

var relayLoopback struct {
	sync.Mutex
	info     *MailRelayLoopback
	listener net.Listener
}

// StartMailRelayLoopback returns where the loopback entry is, opening it when there is none or the one there no longer
// answers: iOS takes a suspended app's listening sockets away, and every request sent to the old port then failed at
// once until the app was started again (2026-12-08). Callers ask before each use instead of keeping the answer.
func StartMailRelayLoopback() (*MailRelayLoopback, error) {
	relayLoopback.Lock()
	defer relayLoopback.Unlock()
	if info := relayLoopback.info; info != nil {
		if relayLoopbackAnswers(info) {
			copied := *info
			return &copied, nil
		}
		// Connections it accepted earlier are their own sockets and stay open.
		_ = relayLoopback.listener.Close()
		relayLoopback.info, relayLoopback.listener = nil, nil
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
	relayLoopback.info, relayLoopback.listener = info, listener
	copied := *info
	return &copied, nil
}

// relayLoopbackAnswers runs the first exchange of SOCKS5 with the entry, which also proves its accept loop runs.
func relayLoopbackAnswers(info *MailRelayLoopback) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(info.Host, strconv.Itoa(info.Port)), relayLoopbackProbeTimeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(relayLoopbackProbeTimeout))
	if _, err := conn.Write([]byte{5, 1, 2}); err != nil {
		return false
	}
	answer := make([]byte, 2)
	_, err = io.ReadFull(conn, answer)
	return err == nil && answer[0] == 5 && answer[1] == 2
}

func serveRelayLoopback(listener net.Listener, user, password string) {
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return // replaced by a new entry
		}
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
	// The request is read; connecting has a time limit of its own, and the reply must still be writable after it.
	_ = conn.SetDeadline(time.Time{})
	address := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(portBytes))))
	ctx, cancel := context.WithTimeout(context.Background(), proxyConnectTimeout+relayHandshakeTimeout)
	defer cancel()
	upstream, err := mailDial(ctx, address, tcpConnectTimeout)
	if err != nil {
		reply(5)
		return
	}
	reply(0)
	if upstream = relayAnsweredUpstream(ctx, conn, upstream, address); upstream == nil {
		return
	}
	relayPipe(conn, upstream)
}

// relayAnsweredUpstream passes the client's TLS hello on and makes sure something answers it. A path that connects and
// then stays silent or is reset (a filtering network, or a VPN app that accepts every connection itself) gets
// relayHelloTimeout; the same hello then goes through the relay, so the app's one request succeeds instead of
// timing out. Nothing but the hello has been sent by then, so nothing is sent twice. Connections the relay could not
// take over are returned as they are. Nil means both ends are closed.
func relayAnsweredUpstream(ctx context.Context, client, upstream net.Conn, address string) net.Conn {
	route := currentRelayRoute()
	if _, direct := upstream.(*relayWatchConn); !direct || route == nil || !strings.HasSuffix(address, ":443") {
		return upstream
	}
	fail := func() net.Conn {
		_ = upstream.Close()
		return nil
	}
	_ = client.SetReadDeadline(time.Now().Add(relayHandshakeTimeout))
	hello := make([]byte, 5)
	if _, err := io.ReadFull(client, hello); err != nil {
		return fail()
	}
	if hello[0] == 22 { // a TLS handshake record: its length is in the last two bytes
		body := make([]byte, int(binary.BigEndian.Uint16(hello[3:])))
		if _, err := io.ReadFull(client, body); err != nil {
			return fail()
		}
		hello = append(hello, body...)
	}
	_ = client.SetReadDeadline(time.Time{})
	answer := make([]byte, 4096)
	n := 0
	_, err := upstream.Write(hello)
	if err == nil {
		_ = upstream.SetReadDeadline(time.Now().Add(relayHelloTimeout))
		n, err = upstream.Read(answer)
	}
	if n == 0 && err != nil {
		relayed, relayErr := route.dial(ctx, address)
		if relayErr != nil {
			return fail()
		}
		_ = upstream.Close()
		if _, err := relayed.Write(hello); err != nil {
			_ = relayed.Close()
			return nil
		}
		return relayed
	}
	_ = upstream.SetReadDeadline(time.Time{})
	if _, err := client.Write(answer[:n]); err != nil {
		return fail()
	}
	return upstream
}
