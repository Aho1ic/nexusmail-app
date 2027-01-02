package mobilebridge

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"nexusmail/internal/mailcore/pop3client"
)

// POP3 receiving for the Apple app: a POP3 mailbox is read as one INBOX, and what the device keeps is its own copy
// (see .agents/notes/implemented/feature/2026-12-18-pop3-receiving-on-apple.md). The bridge holds the connection and the
// password; Swift sees message numbers, UIDLs, headers as MessageInfo, and raw messages written to files it names.

// CodeTemporary is a POP3 refusal that says nothing about the password: the mailbox is locked by another client
// ([IN-USE]), logins came too close together ([LOGIN-DELAY]), or the server reports a passing fault ([SYS/TEMP]).
// The caller backs off and tries again; it never asks the user to sign in again for it.
const CodeTemporary = "temporary"

// CodeUnsupported is a POP3 server that lacks a command the app needs (UIDL, TOP, STLS).
const CodeUnsupported = "unsupported"

// CodeRefused is a message the server will not give (RETR), for good as far as it says. Nothing is wrong with the
// connection or with the other messages.
const CodeRefused = "refused"

// CodeMismatch is a message number that no longer names the message the caller meant: the maildrop changed since
// the list the number came from. Nothing was read or deleted.
const CodeMismatch = "mismatch"

// pop3MaxMessage is the largest message RetrieveToFile keeps, the same bound as a Graph message.
const pop3MaxMessage = 48 << 20

// pop3MaxHeader bounds what is kept of one TOP n 0 answer.
const pop3MaxHeader = 1 << 20

// pop3CommandTimeout bounds each POP3 command, the TLS handshake included, so a path that stalls before the server
// speaks fails in time to be tried again over IPv4. A message transfer is bounded by stalls, not by this.
const pop3CommandTimeout = 20 * time.Second

// pop3DialTimeout bounds connecting, securing and logging in together.
const pop3DialTimeout = 45 * time.Second

// pop3Capabilities is what the server stated after login, as CapabilitiesJSON and ProbePOP3 return it.
type pop3Capabilities struct {
	Known      bool     `json:"known"`
	UIDL       bool     `json:"uidl"`
	TOP        bool     `json:"top"`
	STLS       bool     `json:"stls"`
	SASL       []string `json:"sasl,omitempty"`
	LoginDelay int      `json:"loginDelay"`
	Expire     string   `json:"expire,omitempty"`
	// Messages and Octets are STAT's answer; only ProbePOP3 fills them.
	Messages int   `json:"messages,omitempty"`
	Octets   int64 `json:"octets,omitempty"`
}

// POP3Session is one logged-in POP3 connection. It is not safe for concurrent use; the native layer serializes calls
// on one actor. Close may be called from any thread and interrupts a command in flight.
//
// A POP3 server locks the maildrop for the whole session, so the app keeps a session only for one check: list, read,
// delete, then Quit.
type POP3Session struct {
	mu       sync.Mutex
	session  *pop3client.Session
	shutdown context.CancelFunc
	closed   atomic.Bool
	caps     pop3Capabilities
}

// pop3Item names one message: its number in this session and the UIDL it must still have.
type pop3Item struct {
	Number int    `json:"n"`
	UIDL   string `json:"uidl"`
	// UID is the app's own id for the message, echoed into the MessageInfo that HeadersJSON returns.
	UID int64 `json:"uid,omitempty"`
	// Size is LIST's size for the message, echoed into MessageInfo.SizeBytes.
	Size int64 `json:"size,omitempty"`
}

// pop3Deleted is DeleteJSON's answer.
type pop3Deleted struct {
	// Marked are the UIDLs marked for deletion; they are deleted only when Quit succeeds.
	Marked []string `json:"marked"`
	// Missing are the UIDLs no longer at the number given: gone, or moved since the list. One the server refuses to delete
	// is in neither: it is still there.
	Missing []string `json:"missing"`
}

// ProbePOP3 logs in, reads CAPA and STAT, and logs out with QUIT, reading no mail. Adding an account uses it to tell
// whether the mailbox can be read over POP3 with the password typed for IMAP. The capabilities come back as JSON.
func ProbePOP3(cfg *ConnectConfig, password string, handle *CancelHandle) (string, error) {
	session, err := DialPOP3(cfg, password, handle)
	if err != nil {
		return "", err
	}
	defer session.Close()
	session.mu.Lock()
	release := session.watch(handle)
	count, octets, err := session.session.Stat()
	release()
	session.mu.Unlock()
	if err != nil {
		return "", pop3Classify(err, handle, false)
	}
	caps := session.caps
	caps.Messages, caps.Octets = count, octets
	if err := session.Quit(handle); err != nil {
		return "", err
	}
	return encodePOP3JSON(caps)
}

// DialPOP3 connects, secures the connection (implicit TLS or STLS, never plain text), logs in and reads the server's
// capabilities. It goes through the app's mail path: the proxy, the Mac relay, and IPv4 once an IPv6 path stalled.
func DialPOP3(cfg *ConnectConfig, password string, handle *CancelHandle) (*POP3Session, error) {
	if cfg == nil {
		return nil, newError(CodeInvalidArgument, "config is required")
	}
	if cfg.Host == "" || cfg.Port <= 0 || cfg.Port > 65535 || cfg.Username == "" {
		return nil, newError(CodeInvalidArgument, "host, port and username are required")
	}
	if cfg.TLSMode != "implicit" && cfg.TLSMode != "starttls" {
		return nil, newError(CodeInvalidArgument, "tls mode must be implicit or starttls")
	}
	if cfg.usesOAuth() {
		return nil, newError(CodeInvalidArgument, "POP3 logs in with a password")
	}
	if password == "" {
		return nil, newError(CodeInvalidArgument, "password is required")
	}
	roots := tlsConfigFor(cfg.Host).RootCAs
	if cfg.RootCAPEM != "" {
		pool, err := appendRootCA(roots, cfg.RootCAPEM)
		if err != nil {
			return nil, err
		}
		roots = pool
	}
	session, conn, timedOut, err := dialPOP3Once(*cfg, password, roots, handle)
	if err != nil && !timedOut && beforeCredentials(err) && fallsBackToIPv4(context.Background(), conn) &&
		(handle == nil || handle.ctx.Err() == nil) {
		// The IPv6 path took the connection and stalled before the server spoke, as dialIMAPReporting handles for
		// IMAP: the same server over IPv4 usually answers at once. No credential went out, so the second attempt
		// cannot count as another failed login.
		preferIPv4.Store(true)
		session, _, timedOut, err = dialPOP3Once(*cfg, password, roots, handle)
	}
	if err != nil {
		if timedOut {
			return nil, newError(CodeTimeout, "POP3 connect timed out")
		}
		return nil, pop3Classify(err, handle, true)
	}
	return session, nil
}

// dialPOP3Once is one attempt, returning pop3client's own error. It returns the TCP connection it used, even on
// failure, so the caller can tell which address family stalled, and whether the whole dial ran out of time.
func dialPOP3Once(cfg ConnectConfig, password string, roots *x509.CertPool, handle *CancelHandle) (*POP3Session, net.Conn, bool, error) {
	lifetime, shutdown := context.WithCancel(context.Background())
	var timedOut atomic.Bool
	timer := time.AfterFunc(pop3DialTimeout, func() { timedOut.Store(true); shutdown() })
	stopHandle := func() bool { return false }
	if handle != nil {
		stopHandle = context.AfterFunc(handle.ctx, shutdown)
	}
	var mu sync.Mutex
	var used net.Conn
	var trace *dialTrace
	if handle != nil {
		trace = traceOf(handle.ctx)
	}
	trace.begin(cfg.Host, cfg.Port)
	options := pop3client.Options{
		Timeout: pop3CommandTimeout,
		Roots:   roots,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			conn, err := trace.dial(ctx, address, tcpConnectTimeout)
			mu.Lock()
			used = conn
			mu.Unlock()
			return conn, err
		},
	}
	client, err := pop3client.Dial(lifetime, pop3client.Config{
		Host: cfg.Host, Port: cfg.Port, TLSMode: cfg.TLSMode, Username: cfg.Username,
	}, password, options)
	timer.Stop()
	stopHandle()
	mu.Lock()
	conn := used
	mu.Unlock()
	if err != nil {
		shutdown()
		notePOP3Failure(trace, err)
		return nil, conn, timedOut.Load(), err
	}
	caps := client.Capabilities()
	return &POP3Session{
		session: client, shutdown: shutdown,
		caps: pop3Capabilities{
			Known: caps.Known, UIDL: caps.UIDL, TOP: caps.TOP, STLS: caps.STLS, SASL: caps.SASL,
			LoginDelay: caps.LoginDelay, Expire: caps.Expire,
		},
	}, conn, false, nil
}

// notePOP3Failure adds the step a POP3 dial stopped at; how long the ones before it took is not known here. One that never connected has
// noted that itself.
func notePOP3Failure(trace *dialTrace, err error) {
	var pop *pop3client.Error
	if !errors.As(err, &pop) || pop.Stage == "connect" {
		return
	}
	switch pop.Stage {
	case "tls", "stls", "greeting":
		trace.note("secure", -1, err)
	default:
		trace.note("secure", -1, nil)
		trace.note("login", -1, pop3Classify(err, nil, true))
	}
}

// beforeCredentials is whether a failed dial stopped before any credential was sent: at the TCP connection, the
// TLS handshake or the greeting.
func beforeCredentials(err error) bool {
	var pop *pop3client.Error
	if !errors.As(err, &pop) {
		return false
	}
	return pop.Stage == "tls" || (pop.Stage == "greeting" && pop.Kind == pop3client.KindNetwork)
}

// CapabilitiesJSON returns what the server stated after login: {"known","uidl","top","stls","sasl","loginDelay",
// "expire"}.
func (s *POP3Session) CapabilitiesJSON() string {
	encoded, _ := encodePOP3JSON(s.caps)
	return encoded
}

// ListJSON returns every message in the maildrop by number: [{"n":1,"uidl":"…","size":1234}…]. A server without
// UIDL fails with CodeUnsupported: without it nothing tells new mail from old.
func (s *POP3Session) ListJSON(handle *CancelHandle) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	release := s.watch(handle)
	messages, err := s.session.List()
	release()
	if err != nil {
		return "", pop3Classify(err, handle, false)
	}
	if messages == nil {
		messages = []pop3client.Message{}
	}
	return encodePOP3JSON(messages)
}

// HeadersJSON reads the header of each named message (TOP n 0) and returns it as MessageInfo, with the UID the
// caller gave. itemsJSON is [{"n":1,"uidl":"…","uid":42}…]. A message whose number no longer holds that UIDL is left
// out of the answer rather than shown under the wrong UID. Each item's "size" (from ListJSON) is echoed as sizeBytes.
// One whose header the server refuses to give comes back with its UID and size alone: the others are read all the same.
func (s *POP3Session) HeadersJSON(itemsJSON string, handle *CancelHandle) (string, error) {
	items, err := decodePOP3Items(itemsJSON)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	release := s.watch(handle)
	defer release()
	messages := make([]MessageInfo, 0, len(items))
	read := 0
	for _, item := range items {
		current, err := s.session.UIDL(item.Number)
		if err != nil {
			if pop3client.KindOf(err) == pop3client.KindRefused {
				continue // no such message any more
			}
			return "", pop3Classify(err, handle, false)
		}
		if current != item.UIDL {
			continue
		}
		raw, err := s.session.Top(item.Number, 0, pop3MaxHeader)
		if kind := pop3client.KindOf(err); kind == pop3client.KindRefused || (kind == pop3client.KindUnsupported && read > 0) {
			// A server without CAPA that has just answered TOP has the command: it refuses this message.
			messages = append(messages, MessageInfo{UID: item.UID, SizeBytes: item.Size})
			continue
		}
		if err != nil {
			return "", pop3Classify(err, handle, false)
		}
		read++
		// TOP n 0 is the header and the blank line after it, the same block IMAP's header section returns.
		info := MessageInfo{UID: item.UID, SizeBytes: item.Size, HasAttachments: attachmentHint(raw)}
		fillFromHeader(&info, raw)
		messages = append(messages, info)
	}
	return encodePOP3JSON(messages)
}

// RetrieveToFile downloads message n, after checking that it still holds uidl, and writes it atomically to destPath
// (mode 0600). It returns the size written. A message over 48 MiB is CodeTooLarge; the session is then closed, since
// the rest of the message is still on the wire. One the server refuses to give is CodeRefused, and the session goes on.
func (s *POP3Session) RetrieveToFile(n int64, uidl string, destPath string, handle *CancelHandle) (int64, error) {
	if destPath == "" || !filepath.IsAbs(destPath) {
		return 0, newError(CodeInvalidArgument, "destination must be an absolute path")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return 0, err
	}
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, newError(CodeInternal, "create destination folder")
	}
	file, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return 0, newError(CodeInternal, "create destination file")
	}
	temp := file.Name()
	defer os.Remove(temp) // a no-op once renamed
	release := s.watch(handle)
	written, err := s.session.Retrieve(int(n), uidl, file, pop3MaxMessage)
	release()
	if err != nil {
		_ = file.Close()
		if pop3client.KindOf(err) == pop3client.KindRefused {
			return 0, newError(CodeRefused, "POP3 retr: refused")
		}
		return 0, pop3Classify(err, handle, false)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return 0, newError(CodeInternal, "write destination file")
	}
	if err := file.Close(); err != nil {
		return 0, newError(CodeInternal, "write destination file")
	}
	if err := os.Rename(temp, destPath); err != nil {
		return 0, newError(CodeInternal, "write destination file")
	}
	return written, nil
}

// DeleteJSON marks the named messages for deletion, each after checking that its number still holds its UIDL.
// itemsJSON is [{"n":3,"uidl":"…"}…]; the answer is {"marked":[uidl…],"missing":[uidl…]}, with one the server refuses to
// delete in neither: it does not stand in the way of the others, nor of the mail to be read. The server deletes the
// marked messages only when Quit succeeds; a session that ends any other way deletes none of them.
func (s *POP3Session) DeleteJSON(itemsJSON string, handle *CancelHandle) (string, error) {
	items, err := decodePOP3Items(itemsJSON)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	release := s.watch(handle)
	defer release()
	result := pop3Deleted{Marked: []string{}, Missing: []string{}}
	for _, item := range items {
		err := s.session.Delete(item.Number, item.UIDL)
		switch {
		case err == nil:
			result.Marked = append(result.Marked, item.UIDL)
		case pop3client.KindOf(err) == pop3client.KindMismatch:
			result.Missing = append(result.Missing, item.UIDL)
		case pop3client.KindOf(err) == pop3client.KindRefused, pop3client.KindOf(err) == pop3client.KindTemporary:
			continue
		default:
			return "", pop3Classify(err, handle, false)
		}
	}
	return encodePOP3JSON(result)
}

// Quit ends the session with QUIT. Its success is the commit point for DeleteJSON: after an error the marked messages
// may still be on the server, and the app deletes them again next time.
func (s *POP3Session) Quit(handle *CancelHandle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	release := s.watch(handle)
	err := s.session.Quit()
	release()
	s.finish()
	if err != nil {
		return pop3Classify(err, handle, false)
	}
	return nil
}

// Close drops the connection without QUIT, so nothing marked for deletion is deleted. It may be called from any
// thread, more than once, and after Quit.
func (s *POP3Session) Close() error {
	s.finish()
	return nil
}

func (s *POP3Session) finish() {
	if s.closed.Swap(true) {
		return
	}
	s.shutdown()
	_ = s.session.Close()
}

func (s *POP3Session) usable() error {
	if s.closed.Load() {
		return newError(CodeNetwork, "POP3 session is closed")
	}
	return nil
}

// watch lets the handle interrupt the command about to run. POP3 has no way to abandon one command and keep the
// session, so cancelling closes the session; the next check logs in again.
func (s *POP3Session) watch(handle *CancelHandle) func() {
	if handle == nil {
		return func() {}
	}
	stop := context.AfterFunc(handle.ctx, func() { s.finish() })
	return func() { stop() }
}

func decodePOP3Items(itemsJSON string) ([]pop3Item, error) {
	var items []pop3Item
	if err := json.Unmarshal([]byte(itemsJSON), &items); err != nil {
		return nil, newError(CodeInvalidArgument, "items must be a JSON array of {n, uidl}")
	}
	for _, item := range items {
		if item.Number <= 0 || item.UIDL == "" || len(item.UIDL) > 70 {
			return nil, newError(CodeInvalidArgument, "each item needs a message number and a UIDL")
		}
	}
	return items, nil
}

func encodePOP3JSON(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", newError(CodeInternal, "encode POP3 result")
	}
	return string(encoded), nil
}

// pop3Classify maps a pop3client failure onto a bridge code. The message names only the stage and the kind (the
// client never keeps the server's text), so it is safe for diagnostics.
func pop3Classify(err error, handle *CancelHandle, dialing bool) error {
	if handle != nil && handle.ctx.Err() != nil {
		return newError(CodeCanceled, "operation cancelled")
	}
	var pop *pop3client.Error
	if !errors.As(err, &pop) {
		return classify(err, nil)
	}
	message := "POP3 " + pop.Stage + ": " + string(pop.Kind)
	if pop.Code != "" {
		message += " [" + pop.Code + "]"
	}
	code := CodeProtocol
	switch pop.Kind {
	case pop3client.KindTemporary:
		code = CodeTemporary
	case pop3client.KindAuth:
		code = CodeAuthFailed
	case pop3client.KindRefused:
		code = CodeProtocol
		if dialing {
			code = CodeAuthFailed
			if pop.Stage == "greeting" || pop.Stage == "config" {
				code = CodeProtocol
			}
		}
	case pop3client.KindUnsupported:
		code = CodeUnsupported
	case pop3client.KindTooLarge:
		code = CodeTooLarge
	case pop3client.KindMismatch:
		code = CodeMismatch
	case pop3client.KindTLS, pop3client.KindNetwork:
		code = CodeNetwork
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			code = CodeTimeout
		}
	}
	return newError(code, message)
}

// HeaderFromMIMEJSON reads the list fields of one stored message from its MIME document, as the header list over
// POP3 (HeadersJSON) gives them: for a message the device filed itself, such as the copy of one it sent. The uid is
// left 0 for the caller to fill in.
func HeaderFromMIMEJSON(raw []byte) (string, error) {
	if len(raw) == 0 || len(raw) > pop3MaxMessage {
		return "", newError(CodeInvalidArgument, "invalid message")
	}
	header := raw
	if end := bytes.Index(raw, []byte("\r\n\r\n")); end >= 0 {
		header = raw[:end+4]
	} else if end := bytes.Index(raw, []byte("\n\n")); end >= 0 {
		header = raw[:end+2]
	}
	info := MessageInfo{SizeBytes: int64(len(raw)), HasAttachments: attachmentHint(header)}
	fillFromHeader(&info, header)
	encoded, err := json.Marshal(info)
	if err != nil {
		return "", newError(CodeInternal, "encode header")
	}
	return string(encoded), nil
}
