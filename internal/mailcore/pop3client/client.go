// Package pop3client implements the POP3 client side (RFC 1939, with CAPA and response codes from RFC 2449 and
// RFC 3206, STLS from RFC 2595 and AUTH PLAIN from RFC 5034) without depending on server-side account, service or
// persistence types. mobilebridge and the official watcher share it; each passes its own dialer.
//
// Only TLS is spoken: implicit TLS (995) or STLS (110). A server that refuses STLS is refused, never logged in to
// in the clear. Errors carry a stable kind and the server's response code, never the server's text, which can echo
// the address or the password.
//
// See .agents/notes/implemented/feature/2026-12-18-pop3-receiving-on-apple.md.
package pop3client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config is where the mailbox is and who logs in. TLSMode is "implicit" or "starttls".
type Config struct {
	Host     string
	Port     int
	TLSMode  string
	Username string
}

// Kind is the stable class of a failure.
type Kind string

const (
	// KindTemporary: the server is busy, the mailbox is locked ([IN-USE]), logins are too close ([LOGIN-DELAY]) or
	// the server says the fault is its own and passing ([SYS/TEMP]). Retry later; the password is not in question.
	KindTemporary Kind = "temporary"
	// KindAuth: the server refused the login. Asking again with the same password will not help.
	KindAuth Kind = "auth"
	// KindRefused: the server refused the command for good ([SYS/PERM], or an -ERR outside the login).
	KindRefused Kind = "refused"
	// KindUnsupported: the server lacks a command this session needs (UIDL, TOP, STLS).
	KindUnsupported Kind = "unsupported"
	// KindTooLarge: a message is larger than the caller's limit; reading stopped there.
	KindTooLarge Kind = "too_large"
	// KindMismatch: the message number no longer names the message the caller meant (its UIDL differs).
	KindMismatch Kind = "mismatch"
	// KindTLS: the TLS handshake failed, including an untrusted certificate.
	KindTLS Kind = "tls"
	// KindNetwork: the connection failed, timed out, or was cancelled.
	KindNetwork Kind = "network"
	// KindProtocol: the server's answer did not follow POP3.
	KindProtocol Kind = "protocol"
)

// Error is a POP3 failure. Error() names the stage, the kind and the response code only; the server's text is
// dropped, and the underlying cause is kept for errors.Is/As (it is never a server line).
type Error struct {
	Stage string
	Kind  Kind
	// Code is the RFC 2449 response code, such as "IN-USE", "LOGIN-DELAY", "SYS/TEMP", "SYS/PERM" or "AUTH".
	Code string
	Err  error
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("POP3 %s: %s [%s]", e.Stage, e.Kind, e.Code)
	}
	return fmt.Sprintf("POP3 %s: %s", e.Stage, e.Kind)
}

func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the kind of a failure from this package, or "" for any other error.
func KindOf(err error) Kind {
	var pop *Error
	if errors.As(err, &pop) {
		return pop.Kind
	}
	return ""
}

// Capabilities is what CAPA reported after login. Known is false when the server has no CAPA (RFC 1939 servers);
// then UIDL and TOP are tried when needed.
type Capabilities struct {
	Known bool
	UIDL  bool
	TOP   bool
	STLS  bool
	User  bool
	SASL  []string
	// LoginDelay is the shortest wait between logins, in seconds; 0 when the server states none.
	LoginDelay int
	// Expire is how long the server keeps retrieved mail: "" unknown, "NEVER", or a number of days ("0" means
	// mail may not be left on the server).
	Expire string
}

// Message is one message in the maildrop as UIDL and LIST report it.
type Message struct {
	Number int    `json:"n"`
	UIDL   string `json:"uidl"`
	Size   int64  `json:"size"`
}

// Options tune a dial. The zero value dials TCP directly with the system roots and a 30-second command timeout.
type Options struct {
	// Timeout bounds each command (and the dial, and the TLS handshake). Clamped to two minutes.
	Timeout time.Duration
	// Roots replaces the system roots, for a server with a private CA.
	Roots *x509.CertPool
	// DialContext replaces TCP establishment (the bridge's proxy and relay path, the watcher's address guard).
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
}

const (
	maxResponseLine = 4096 // RFC 2449 allows 512 octets; some servers run longer
	maxContentLine  = 1 << 20
	maxTopBytes     = 48 << 20 // the largest message this app takes
	stallWindow     = 60 * time.Second
	maxUIDLLength   = 70
	// What a list may hold: far more than any maildrop, and little enough that an endless one is only a failure.
	maxListLines       = 200_000
	maxListBytes       = 16 << 20
	maxCapabilityLines = 256
	maxLoginDelay      = 24 * 60 * 60
)

// Session is one logged-in POP3 connection. It is not safe for concurrent use; one caller drives it.
type Session struct {
	conn    net.Conn
	reader  *bufio.Reader
	timeout time.Duration
	ctx     context.Context
	stop    func() bool
	caps    Capabilities
	closed  bool
	mu      sync.Mutex
}

// Dial connects, secures the connection, reads CAPA, logs in and reads CAPA again (RFC 2449: a server may state
// LOGIN-DELAY and EXPIRE per user only after login). Cancelling ctx at any time closes the connection; ctx must
// stay live for the session's use.
func Dial(ctx context.Context, config Config, password string, options Options) (*Session, error) {
	if config.Host == "" || config.Port <= 0 || config.Port > 65535 || config.Username == "" || password == "" {
		return nil, &Error{Stage: "config", Kind: KindRefused}
	}
	// A line break in either would be another command.
	if strings.ContainsAny(config.Username+password, "\x00\r\n") {
		return nil, &Error{Stage: "config", Kind: KindRefused}
	}
	if config.TLSMode != "implicit" && config.TLSMode != "starttls" {
		return nil, &Error{Stage: "config", Kind: KindRefused}
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timeout = min(timeout, 2*time.Minute)
	dial := options.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: timeout}).DialContext
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	raw, err := dial(dialCtx, "tcp", net.JoinHostPort(config.Host, strconv.Itoa(config.Port)))
	cancel()
	if err != nil {
		return nil, &Error{Stage: "connect", Kind: KindNetwork, Err: err}
	}
	s := &Session{conn: raw, timeout: timeout, ctx: ctx}
	// Closing the socket, rather than a deadline a later command resets, reaches every phase alike.
	s.stop = context.AfterFunc(ctx, func() { _ = raw.Close() })
	tlsConfig := &tls.Config{ServerName: config.Host, MinVersion: tls.VersionTLS12, RootCAs: options.Roots}
	if config.TLSMode == "implicit" {
		if err := s.startTLS(tlsConfig); err != nil {
			s.abort()
			return nil, err
		}
	} else {
		s.reader = bufio.NewReader(raw)
	}
	if err := s.greeting(); err != nil {
		s.abort()
		return nil, err
	}
	s.readCapabilities("capa")
	if config.TLSMode == "starttls" {
		if s.caps.Known && !s.caps.STLS {
			s.abort()
			return nil, &Error{Stage: "stls", Kind: KindUnsupported}
		}
		if _, err := s.command("stls", "STLS"); err != nil {
			s.abort()
			if KindOf(err) == KindRefused {
				return nil, &Error{Stage: "stls", Kind: KindUnsupported}
			}
			return nil, err
		}
		if s.reader.Buffered() > 0 {
			// Bytes after +OK and before the handshake would be injected into the secure session (RFC 2595 §4).
			s.abort()
			return nil, &Error{Stage: "stls", Kind: KindProtocol}
		}
		if err := s.startTLS(tlsConfig); err != nil {
			s.abort()
			return nil, err
		}
		// Capabilities from before TLS are discarded (RFC 2595 §4).
		s.caps = Capabilities{}
		s.readCapabilities("capa")
	}
	if err := s.login(config.Username, password); err != nil {
		s.abort()
		return nil, err
	}
	// A failed CAPA keeps what was read before login.
	s.readCapabilities("capa")
	return s, nil
}

// Capabilities reports what the server stated after login.
func (s *Session) Capabilities() Capabilities { return s.caps }

func (s *Session) startTLS(config *tls.Config) error {
	s.setDeadline(s.timeout)
	secure := tls.Client(s.conn, config)
	if err := secure.HandshakeContext(s.ctx); err != nil {
		return &Error{Stage: "tls", Kind: KindTLS, Err: err}
	}
	s.conn = secure
	s.reader = bufio.NewReader(secure)
	return nil
}

func (s *Session) greeting() error {
	s.setDeadline(s.timeout)
	ok, code, _, err := s.readStatus("greeting")
	if err != nil {
		return err
	}
	if !ok {
		return statusError("greeting", code, false)
	}
	return nil
}

func (s *Session) readCapabilities(stage string) {
	lines, err := s.multiCommand(stage, "CAPA", maxCapabilityLines)
	if err != nil {
		return
	}
	caps := Capabilities{Known: true}
	for _, line := range lines {
		fields := strings.Fields(string(line))
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "UIDL":
			caps.UIDL = true
		case "TOP":
			caps.TOP = true
		case "STLS":
			caps.STLS = true
		case "USER":
			caps.User = true
		case "SASL":
			for _, mechanism := range fields[1:] {
				caps.SASL = append(caps.SASL, strings.ToUpper(mechanism))
			}
		case "LOGIN-DELAY":
			if len(fields) > 1 {
				if seconds, err := strconv.Atoi(fields[1]); err == nil && seconds >= 0 {
					caps.LoginDelay = min(seconds, maxLoginDelay)
				}
			}
		case "EXPIRE":
			if len(fields) > 1 {
				value := strings.ToUpper(fields[1])
				if _, err := strconv.Atoi(value); err == nil || value == "NEVER" {
					caps.Expire = value
				}
			}
		}
	}
	s.caps = caps
}

// login sends the password once. USER/PASS is what every client uses and every provider's help describes, so it goes first
// wherever the server lists USER, or lists nothing. AUTH PLAIN is for a server that offers it instead: NetEase announces it
// beside USER and has answered it with a bare "-ERR" for a mailbox that had been read until then. Either way the connection
// is encrypted. A refusal before the password went out leaves the other to be tried; one after it does not, since that could
// count twice against the account.
func (s *Session) login(username, password string) error {
	plain := false
	for _, mechanism := range s.caps.SASL {
		plain = plain || mechanism == "PLAIN"
	}
	// USER's argument ends at a space for some servers; AUTH PLAIN has no such limit.
	plainFirst := plain && (s.caps.Known && !s.caps.User || strings.ContainsAny(username, " \t"))
	if plainFirst {
		sent, err := s.authPlain(username, password)
		if err == nil || sent || KindOf(err) != KindRefused {
			return err
		}
	}
	if _, err := s.command("user", "USER "+username); err != nil {
		if plain && !plainFirst && KindOf(err) == KindRefused {
			if _, err := s.authPlain(username, password); KindOf(err) != KindRefused {
				return err
			}
		}
		return asLogin(err)
	}
	if _, err := s.command("pass", "PASS "+password); err != nil {
		return asLogin(err)
	}
	return nil
}

// authPlain reports whether the credentials were sent, so a refusal before that can fall back to USER/PASS.
func (s *Session) authPlain(username, password string) (bool, error) {
	if strings.ContainsAny(username, "\x00\r\n") || strings.ContainsAny(password, "\x00\r\n") {
		return false, &Error{Stage: "auth", Kind: KindRefused}
	}
	s.setDeadline(s.timeout)
	if err := s.writeLine("AUTH PLAIN"); err != nil {
		return false, err
	}
	line, err := s.readLine("auth", maxResponseLine)
	if err != nil {
		return false, err
	}
	if !bytes.HasPrefix(line, []byte("+")) || bytes.HasPrefix(line, []byte("+OK")) {
		if bytes.HasPrefix(line, []byte("-ERR")) {
			return false, statusError("auth", responseCode(line), false)
		}
		return false, &Error{Stage: "auth", Kind: KindProtocol}
	}
	response := base64.StdEncoding.EncodeToString([]byte("\x00" + username + "\x00" + password))
	if err := s.writeLine(response); err != nil {
		return true, err
	}
	ok, code, _, err := s.readStatus("auth")
	if err != nil {
		return true, err
	}
	if !ok {
		return true, statusError("auth", code, true)
	}
	return true, nil
}

func asLogin(err error) error {
	var pop *Error
	if errors.As(err, &pop) && pop.Kind == KindRefused {
		return statusError(pop.Stage, pop.Code, true)
	}
	return err
}

// Stat reports how many messages the maildrop holds and their total size.
func (s *Session) Stat() (int, int64, error) {
	text, err := s.command("stat", "STAT")
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return 0, 0, &Error{Stage: "stat", Kind: KindProtocol}
	}
	count, err1 := strconv.Atoi(fields[0])
	size, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || count < 0 || size < 0 {
		return 0, 0, &Error{Stage: "stat", Kind: KindProtocol}
	}
	return count, size, nil
}

// List returns every message with its UIDL and size, by message number. A server without UIDL is KindUnsupported:
// without it nothing tells new mail from old across sessions.
func (s *Session) List() ([]Message, error) {
	messages, err := s.UIDLs()
	if err != nil {
		return nil, err
	}
	sizeLines, err := s.multiCommand("list", "LIST", maxListLines)
	if err != nil {
		return nil, err
	}
	sizes := make(map[int]int64, len(sizeLines))
	for _, line := range sizeLines {
		fields := strings.Fields(string(line))
		if len(fields) < 2 {
			return nil, &Error{Stage: "list", Kind: KindProtocol}
		}
		number, err1 := strconv.Atoi(fields[0])
		size, err2 := strconv.ParseInt(fields[1], 10, 64)
		if err1 != nil || err2 != nil || number <= 0 || size < 0 {
			return nil, &Error{Stage: "list", Kind: KindProtocol}
		}
		sizes[number] = size
	}
	for i := range messages {
		messages[i].Size = sizes[messages[i].Number]
	}
	return messages, nil
}

// UIDLs lists the maildrop with UIDL alone, in message-number order, without sizes: what the official watcher
// needs to tell new mail, and nothing more.
func (s *Session) UIDLs() ([]Message, error) {
	if s.caps.Known && !s.caps.UIDL {
		return nil, &Error{Stage: "uidl", Kind: KindUnsupported}
	}
	uidLines, err := s.multiCommand("uidl", "UIDL", maxListLines)
	if err != nil {
		if KindOf(err) == KindRefused {
			return nil, &Error{Stage: "uidl", Kind: KindUnsupported}
		}
		return nil, err
	}
	messages := make([]Message, 0, len(uidLines))
	seen := make(map[int]bool, len(uidLines))
	for _, line := range uidLines {
		number, uidl, ok := parseUIDLLine(string(line))
		if !ok || seen[number] {
			return nil, &Error{Stage: "uidl", Kind: KindProtocol}
		}
		seen[number] = true
		messages = append(messages, Message{Number: number, UIDL: uidl})
	}
	return messages, nil
}

// UIDL returns the unique id of message n.
func (s *Session) UIDL(n int) (string, error) {
	if n <= 0 {
		return "", &Error{Stage: "uidl", Kind: KindRefused}
	}
	text, err := s.command("uidl", "UIDL "+strconv.Itoa(n))
	if err != nil {
		return "", err
	}
	number, uidl, ok := parseUIDLLine(text)
	if !ok || number != n {
		return "", &Error{Stage: "uidl", Kind: KindProtocol}
	}
	return uidl, nil
}

// Top returns message n's header and the first lines of its body, dot-unstuffed, as CRLF lines, and no more than the first
// limit bytes of it: some servers send the whole message whatever number of lines was asked for. The rest is read and
// dropped, so the session goes on; past maxTopBytes in all it is KindTooLarge and ends the session.
func (s *Session) Top(n, lines int, limit int64) ([]byte, error) {
	if n <= 0 || lines < 0 {
		return nil, &Error{Stage: "top", Kind: KindRefused}
	}
	if s.caps.Known && !s.caps.TOP {
		return nil, &Error{Stage: "top", Kind: KindUnsupported}
	}
	buffer := firstBytes{limit: limit}
	if _, err := s.stream("top", fmt.Sprintf("TOP %d %d", n, lines), &buffer, maxTopBytes); err != nil {
		if KindOf(err) == KindRefused && !s.caps.Known {
			return nil, &Error{Stage: "top", Kind: KindUnsupported}
		}
		return nil, err
	}
	return buffer.kept.Bytes(), nil
}

// firstBytes keeps the first limit bytes written to it, whole lines only, and drops the rest.
type firstBytes struct {
	kept  bytes.Buffer
	limit int64
	full  bool
}

func (f *firstBytes) Write(line []byte) (int, error) {
	if f.full = f.full || (f.limit > 0 && int64(f.kept.Len()+len(line)) > f.limit); !f.full {
		f.kept.Write(line)
	}
	return len(line), nil
}

// Retrieve writes message n, dot-unstuffed, to w, after checking that n still names uidl. It stops at limit bytes
// with KindTooLarge; the connection is then closed, since the rest of the message is still on the wire.
func (s *Session) Retrieve(n int, uidl string, w io.Writer, limit int64) (int64, error) {
	if err := s.check(n, uidl); err != nil {
		return 0, err
	}
	return s.stream("retr", "RETR "+strconv.Itoa(n), w, limit)
}

// Delete marks message n for deletion after checking that n still names uidl. The server deletes marked messages
// only when Quit succeeds; a session that ends any other way deletes nothing.
func (s *Session) Delete(n int, uidl string) error {
	if err := s.check(n, uidl); err != nil {
		return err
	}
	if _, err := s.command("dele", "DELE "+strconv.Itoa(n)); err != nil {
		return err
	}
	return nil
}

// Noop keeps the session alive.
func (s *Session) Noop() error {
	_, err := s.command("noop", "NOOP")
	return err
}

// Reset unmarks every message this session marked for deletion.
func (s *Session) Reset() error {
	if _, err := s.command("rset", "RSET"); err != nil {
		return err
	}
	return nil
}

// Quit ends the session. Its +OK is the commit point for Delete: an error means the marked messages may still be
// on the server, and the caller deletes them again in a later session.
func (s *Session) Quit() error {
	if s.isClosed() {
		return &Error{Stage: "quit", Kind: KindNetwork, Err: net.ErrClosed}
	}
	_, err := s.command("quit", "QUIT")
	s.abort()
	return err
}

// Close drops the connection without QUIT, so nothing marked is deleted. It is safe to call more than once and
// after Quit.
func (s *Session) Close() error {
	s.abort()
	return nil
}

func (s *Session) check(n int, uidl string) error {
	if n <= 0 || !validUIDL(uidl) {
		return &Error{Stage: "uidl", Kind: KindRefused}
	}
	current, err := s.UIDL(n)
	if err != nil {
		if KindOf(err) == KindRefused {
			// No such message any more: the number names nothing the caller meant.
			return &Error{Stage: "uidl", Kind: KindMismatch}
		}
		return err
	}
	if current != uidl {
		return &Error{Stage: "uidl", Kind: KindMismatch}
	}
	return nil
}

func (s *Session) abort() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if s.stop != nil {
		s.stop()
	}
	_ = s.conn.Close()
}

func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Session) setDeadline(window time.Duration) {
	deadline := time.Now().Add(window)
	if until, ok := s.ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	_ = s.conn.SetDeadline(deadline)
}

func (s *Session) writeLine(line string) error {
	if s.isClosed() {
		return &Error{Stage: "write", Kind: KindNetwork, Err: net.ErrClosed}
	}
	if _, err := io.WriteString(s.conn, line+"\r\n"); err != nil {
		return s.networkError("write", err)
	}
	return nil
}

func (s *Session) networkError(stage string, err error) error {
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	return &Error{Stage: stage, Kind: KindNetwork, Err: err}
}

// command sends one command and reads its single-line status. It returns the text after "+OK ".
func (s *Session) command(stage, line string) (string, error) {
	s.setDeadline(s.timeout)
	if err := s.writeLine(line); err != nil {
		return "", err
	}
	ok, code, text, err := s.readStatus(stage)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", statusError(stage, code, false)
	}
	return text, nil
}

// multiCommand sends a command whose +OK is followed by a dot-terminated list, and returns the list's lines. One longer
// than most lines ends the session: the rest of it is still on the wire.
func (s *Session) multiCommand(stage, line string, most int) ([][]byte, error) {
	s.setDeadline(s.timeout)
	if err := s.writeLine(line); err != nil {
		return nil, err
	}
	ok, code, _, err := s.readStatus(stage)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, statusError(stage, code, false)
	}
	var lines [][]byte
	size := 0
	for {
		s.setDeadline(s.timeout)
		next, err := s.readLine(stage, maxResponseLine)
		if err != nil {
			return nil, err
		}
		if string(next) == "." {
			return lines, nil
		}
		if size += len(next); len(lines) >= most || size > maxListBytes {
			s.abort()
			return nil, &Error{Stage: stage, Kind: KindTooLarge}
		}
		lines = append(lines, unstuff(next))
	}
}

// stream sends a command whose +OK is followed by message content, and copies the content to w with CRLF line ends.
func (s *Session) stream(stage, line string, w io.Writer, limit int64) (int64, error) {
	s.setDeadline(s.timeout)
	if err := s.writeLine(line); err != nil {
		return 0, err
	}
	ok, code, _, err := s.readStatus(stage)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, statusError(stage, code, false)
	}
	var written int64
	for {
		// The window moves with the transfer, so only a stall trips it, not a large message on a slow link.
		s.setDeadline(max(s.timeout, stallWindow))
		next, err := s.readLine(stage, maxContentLine)
		if err != nil {
			return written, err
		}
		if string(next) == "." {
			return written, nil
		}
		content := append(unstuff(next), '\r', '\n')
		if limit > 0 && written+int64(len(content)) > limit {
			s.abort()
			return written, &Error{Stage: stage, Kind: KindTooLarge}
		}
		n, err := w.Write(content)
		written += int64(n)
		if err != nil {
			s.abort()
			return written, &Error{Stage: stage, Kind: KindNetwork, Err: err}
		}
	}
}

func (s *Session) readStatus(stage string) (ok bool, code, text string, err error) {
	line, err := s.readLine(stage, maxResponseLine)
	if err != nil {
		return false, "", "", err
	}
	switch {
	case bytes.HasPrefix(line, []byte("+OK")):
		return true, "", strings.TrimSpace(string(line[3:])), nil
	case bytes.HasPrefix(line, []byte("-ERR")):
		return false, responseCode(line), "", nil
	default:
		return false, "", "", &Error{Stage: stage, Kind: KindProtocol}
	}
}

// readLine reads one line without its line end, accepting a bare LF, and refuses a line longer than limit.
func (s *Session) readLine(stage string, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, more, err := s.reader.ReadLine()
		if err != nil {
			if s.isClosed() && s.ctx.Err() == nil {
				err = net.ErrClosed
			}
			return nil, s.networkError(stage, err)
		}
		line = append(line, chunk...)
		if len(line) > limit {
			s.abort()
			return nil, &Error{Stage: stage, Kind: KindProtocol}
		}
		if !more {
			return line, nil
		}
	}
}

// responseCode returns the bracketed RFC 2449 code at the start of an -ERR line's text, upper-cased.
func responseCode(line []byte) string {
	text := strings.TrimSpace(string(bytes.TrimPrefix(line, []byte("-ERR"))))
	if !strings.HasPrefix(text, "[") {
		return ""
	}
	end := strings.IndexByte(text, ']')
	if end <= 1 || end > 64 {
		return ""
	}
	code := strings.ToUpper(text[1:end])
	for _, r := range code {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '/') {
			return ""
		}
	}
	return code
}

// statusError classifies an -ERR. During login a bare -ERR is a refused password; elsewhere it is a refused command.
func statusError(stage, code string, login bool) error {
	kind := KindRefused
	switch {
	case code == "IN-USE" || code == "LOGIN-DELAY" || code == "SYS/TEMP" || strings.HasPrefix(code, "SYS/TEMP/"):
		kind = KindTemporary
	case code == "SYS/PERM" || strings.HasPrefix(code, "SYS/PERM/"):
		kind = KindRefused
	case code == "AUTH" || login:
		kind = KindAuth
	}
	return &Error{Stage: stage, Kind: kind, Code: code}
}

func unstuff(line []byte) []byte {
	if bytes.HasPrefix(line, []byte("..")) {
		return line[1:]
	}
	return line
}

func parseUIDLLine(line string) (int, string, bool) {
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return 0, "", false
	}
	number, err := strconv.Atoi(fields[0])
	if err != nil || number <= 0 || !validUIDL(fields[1]) {
		return 0, "", false
	}
	return number, fields[1], true
}

// validUIDL: 1 to 70 characters in 0x21–0x7E (RFC 1939 §7).
func validUIDL(uidl string) bool {
	if len(uidl) == 0 || len(uidl) > maxUIDLLength {
		return false
	}
	for i := 0; i < len(uidl); i++ {
		if uidl[i] < 0x21 || uidl[i] > 0x7e {
			return false
		}
	}
	return true
}
