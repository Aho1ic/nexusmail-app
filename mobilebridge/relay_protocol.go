package mobilebridge

// The mail relay lets a phone reach mail servers through a Mac of the same person on the same Wi-Fi, when the phone's
// own path does not work (Gmail without the phone's proxy). Both ends hold one 32-byte pairing key, which the apps
// keep in an iCloud Keychain item that only the person's own devices receive.
//
// Wire protocol NMR1, before any byte of the tunnel:
//
//	phone → Mac   "NMR1" | client nonce (32)
//	Mac → phone   server nonce (32) | HMAC(key, serverLabel | client nonce | server nonce)
//	phone → Mac   length (2, big endian) | request | HMAC(key, clientLabel | client nonce | server nonce | request)
//	Mac → phone   status (1)
//
// request is host length (1) | host | port (2) | device name length (1) | device name. The host relayPingHost with
// port 0 is a check-in: the Mac records the device and answers without connecting anywhere, so both ends can show
// that the pairing works before any mail needs the relay. Each side proves the key over
// both nonces, so neither proof can be replayed, and the key itself never crosses the network. The phone checks the
// Mac's proof before it names a server, so a device pretending to be the Mac learns nothing about where the phone
// connects. After status OK the connection carries the mail protocol's own bytes, which are TLS end to end with the
// mail server: the Mac forwards ciphertext.
//
// Note: design and rejected alternatives in .agents/notes/*/feature/2026-11-24-iphone-mail-through-mac-relay.md.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	relayMagic         = "NMR1"
	relayNonceSize     = 32
	relayProofSize     = sha256.Size
	relayKeySize       = 32
	relayMaxDeviceName = 64
	relayMaxRequest    = 1 + 255 + 2 + 1 + relayMaxDeviceName
	relayServerLabel   = "nexusmail relay v1 server"
	relayClientLabel   = "nexusmail relay v1 client"
	// relayPingHost (with port 0) asks for a check-in rather than a tunnel; .invalid can never be a real server.
	relayPingHost = "ping.nexusmail.invalid"
)

// The two halves of opening a tunnel have a time of their own, on both sides. Variables only so tests can shorten them.
var (
	// relayHandshakeTimeout bounds the exchange between phone and Mac, from the first byte to the sent request. Both are
	// on one network: a Mac that has not answered by then is asleep or gone.
	relayHandshakeTimeout = 10 * time.Second
	// relayConnectTimeout is how long the Mac then has to reach the mail server, through its own proxy perhaps, and how
	// long the phone waits for that. An older app at the other end has one limit of 10 seconds for all of it. What goes
	// over the wire is the same, so with one of those a server that takes longer fails as it always did.
	relayConnectTimeout = 15 * time.Second
)

// Status bytes the Mac answers a request with.
const (
	relayStatusOK byte = iota
	relayStatusUnauthenticated
	relayStatusNotAllowed
	relayStatusUnreachable
	relayStatusBusy
	relayStatusBadRequest
)

var (
	errRelayUnauthenticated = errors.New("mail relay authentication failed")
	errRelayNotAllowed      = errors.New("mail relay does not forward to this server")
	errRelayUnreachable     = errors.New("mail relay could not reach the server")
	errRelayBusy            = errors.New("mail relay is busy")
	errRelayBadRequest      = errors.New("mail relay request was malformed")
	// errRelayServerSlow is the Mac at work when the phone's wait for the mail server ran out.
	errRelayServerSlow = errors.New("the Mac could not reach the mail server in time")
)

// relayMailPorts are the ports the relay forwards to any public server: IMAPS, SMTPS, submission, IMAP, and POP3 over
// TLS (995) or with STLS (110).
var relayMailPorts = map[int]bool{993: true, 465: true, 587: true, 143: true, 995: true, 110: true}

// relayTokenHosts are the only HTTPS hosts the relay forwards to: the OAuth token endpoints a Google or Microsoft
// mailbox refreshes its access token at (without them such a mailbox would stop at the refresh, before IMAP), and
// Microsoft Graph with the host its attachment upload sessions are on, where an Outlook mailbox read over Graph
// receives and sends its mail.
var relayTokenHosts = map[string]bool{
	"oauth2.googleapis.com": true, "login.microsoftonline.com": true,
	"graph.microsoft.com": true, "outlook.office.com": true,
}

// Names that only mean something on a local network.
var relayLocalSuffixes = []string{".local", ".localhost", ".localdomain", ".internal", ".lan", ".home.arpa"}

var relayBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// relayFakeIPPrefix is the benchmarking range proxy apps in TUN / fake-ip mode (Clash, Surge) answer every name with,
// and map back to the name when the connection arrives. A name that resolves into it is reachable through that app; an
// address given as such is not, so only resolved addresses may fall in it.
var relayFakeIPPrefix = netip.MustParsePrefix("198.18.0.0/15")

var relayNAT64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// relayTargetAllowed is what may be reached through the relay: a mail port on any public server, or HTTPS on an OAuth
// token host. The phone checks it before asking; the Mac checks it again, and checks what a name resolves to.
func relayTargetAllowed(host string, port int) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	switch {
	case relayMailPorts[port]:
	case port == 443 && relayTokenHosts[host]:
	default:
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return relayPublicAddress(addr, false)
	}
	return relayHostnameAllowed(host)
}

func relayHostnameAllowed(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false // localhost and every other single-label name
	}
	for _, suffix := range relayLocalSuffixes {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// relayPublicAddress reports whether addr is a public unicast address. resolved says it came from resolving a name,
// which is the only way a fake-ip address is accepted.
func relayPublicAddress(addr netip.Addr, resolved bool) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if addr.Is6() && relayNAT64Prefix.Contains(addr) {
		// A NAT64 network writes an IPv4 server into the low 32 bits; that address is what gets reached.
		raw := addr.As16()
		return relayPublicAddress(netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]}), resolved)
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	if relayFakeIPPrefix.Contains(addr) {
		return resolved
	}
	for _, prefix := range relayBlockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func decodeRelayKey(keyBase64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyBase64))
	if err != nil || len(key) != relayKeySize {
		return nil, newError(CodeInvalidArgument, "relay key must be 32 bytes in base64")
	}
	return key, nil
}

func relayProof(key []byte, label string, parts ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(label))
	for _, part := range parts {
		mac.Write(part)
	}
	return mac.Sum(nil)
}

func relayNonce() ([]byte, error) {
	nonce := make([]byte, relayNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return nonce, nil
}

type relayRequest struct {
	host   string
	port   int
	device string
}

func (r relayRequest) isPing() bool { return r.host == relayPingHost && r.port == 0 }

func (r relayRequest) encode() ([]byte, error) {
	if r.host == "" || len(r.host) > 255 || r.port < 0 || r.port > 65535 || (r.port == 0 && !r.isPing()) {
		return nil, errRelayBadRequest
	}
	device := relayDeviceName(r.device)
	out := make([]byte, 0, 4+len(r.host)+len(device))
	out = append(out, byte(len(r.host)))
	out = append(out, r.host...)
	out = binary.BigEndian.AppendUint16(out, uint16(r.port))
	out = append(out, byte(len(device)))
	return append(out, device...), nil
}

func decodeRelayRequest(raw []byte) (relayRequest, error) {
	if len(raw) < 1 {
		return relayRequest{}, errRelayBadRequest
	}
	hostLength := int(raw[0])
	if hostLength == 0 || len(raw) < 1+hostLength+3 {
		return relayRequest{}, errRelayBadRequest
	}
	host := string(raw[1 : 1+hostLength])
	rest := raw[1+hostLength:]
	port := int(binary.BigEndian.Uint16(rest[:2]))
	nameLength := int(rest[2])
	request := relayRequest{host: host, port: port, device: relayDeviceName(string(rest[3:]))}
	if len(rest) != 3+nameLength || nameLength > relayMaxDeviceName || (port == 0 && !request.isPing()) {
		return relayRequest{}, errRelayBadRequest
	}
	return request, nil
}

// relayDeviceName keeps a device name short and printable: it is shown on the Mac, never parsed.
func relayDeviceName(name string) string {
	var out strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if r == utf8.RuneError || r < 0x20 || r == 0x7f {
			continue
		}
		if out.Len()+utf8.RuneLen(r) > relayMaxDeviceName {
			break
		}
		out.WriteRune(r)
	}
	return out.String()
}

func relayStatusError(status byte) error {
	switch status {
	case relayStatusOK:
		return nil
	case relayStatusUnauthenticated:
		return errRelayUnauthenticated
	case relayStatusNotAllowed:
		return errRelayNotAllowed
	case relayStatusUnreachable:
		return errRelayUnreachable
	case relayStatusBusy:
		return errRelayBusy
	default:
		return errRelayBadRequest
	}
}

// relayClientHandshake runs the phone's half of NMR1 on conn, bounded by ctx, relayHandshakeTimeout and, for the Mac's own
// connection to the server, relayConnectTimeout.
func relayClientHandshake(ctx context.Context, conn net.Conn, key []byte, request relayRequest) error {
	payload, err := request.encode()
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(relayHandshakeTimeout))
	// Closing the socket is what interrupts a blocked read when the caller cancels.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	fail := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	clientNonce, err := relayNonce()
	if err != nil {
		return err
	}
	if _, err := conn.Write(append([]byte(relayMagic), clientNonce...)); err != nil {
		return fail(err)
	}
	reply := make([]byte, relayNonceSize+relayProofSize)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fail(err)
	}
	serverNonce, serverProof := reply[:relayNonceSize], reply[relayNonceSize:]
	if !hmac.Equal(serverProof, relayProof(key, relayServerLabel, clientNonce, serverNonce)) {
		return errRelayUnauthenticated
	}
	message := binary.BigEndian.AppendUint16(nil, uint16(len(payload)))
	message = append(message, payload...)
	message = append(message, relayProof(key, relayClientLabel, clientNonce, serverNonce, payload)...)
	if _, err := conn.Write(message); err != nil {
		return fail(err)
	}
	if !request.isPing() {
		// The Mac has proved itself and has the request; what takes time from here is the mail server.
		_ = conn.SetDeadline(time.Now().Add(relayConnectTimeout))
	}
	status := make([]byte, 1)
	if _, err := io.ReadFull(conn, status); err != nil {
		err = fail(err)
		var timeout net.Error
		if !request.isPing() && errors.As(err, &timeout) && timeout.Timeout() {
			return errRelayServerSlow
		}
		return err
	}
	if err := relayStatusError(status[0]); err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Time{})
	return nil
}

// relayPipe copies both ways until either side ends, then closes both. Mail protocols do not half-close, and a
// tunnel that outlived one of its ends would only hold a socket.
func relayPipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	copyOne := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go copyOne(a, b)
	go copyOne(b, a)
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}
