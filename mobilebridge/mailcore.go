// Package mobilebridge is the narrow Go façade compiled into the Apple app by
// gomobile. It exists so the SwiftUI client can reuse this repository's IMAP,
// MIME and OTP handling without embedding the HTTP server, Gin, GORM, SQLite or
// any storage layer.
//
// Boundaries this package must keep:
//   - No Gin, GORM, database/sql, go-sqlite3, HTTP server or background daemon.
//     The dependency test in mailcore_test.go enforces it.
//   - Every exported signature must survive gobind. gomobile silently DROPS
//     anything it cannot translate, so an unsupported signature does not fail
//     the build — it produces a framework missing that function. The exported
//     surface is therefore restricted to what gobind supports:
//     scalars, string, []byte, error, *Struct returns/parameters with
//     scalar-only fields, and methods on opaque structs.
//     Collections cross the bridge as JSON strings, because neither slices nor
//     slice-typed struct fields are supported.
//     TestExportedSurfaceSurvivesGobind fails if a future change reintroduces
//     an unsupported signature.
//   - Blocking operations take a CancelHandle rather than a context.Context,
//     because gomobile skips functions with a context parameter. Cancelling a
//     handle must unblock the call and release the connection.
//
// The package is the prototype surface for ADR-002: deliberately small so the
// ABI, cancellation and memory behaviour can be measured before the real
// MailEngine protocol is committed to.
package mobilebridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	netmail "net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nexusmail/internal/mail"
	"nexusmail/internal/provider"
	"nexusmail/internal/provider/auth"
	"nexusmail/internal/version"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Error codes surfaced to Swift. They are stable strings so the client can map
// them to localized copy without parsing messages.
const (
	CodeInvalidArgument = "invalid_argument"
	CodeCanceled        = "canceled"
	CodeTimeout         = "timeout"
	CodeAuthFailed      = "auth_failed"
	CodeNetwork         = "network"
	CodeProtocol        = "protocol"
	CodeTooLarge        = "too_large"
	CodeInternal        = "internal"
	// CodeMalformed is a message that was read but cannot be parsed. Nothing is wrong with the connection.
	CodeMalformed = "malformed"
)

// BridgeError is the only error shape crossing the bridge.
type BridgeError struct {
	Code    string
	Message string
}

func (e *BridgeError) Error() string { return e.Code + ": " + e.Message }

func newError(code, message string) error { return &BridgeError{Code: code, Message: message} }

// ConnectConfig is the account endpoint. Credentials are passed separately so a
// token never has to be stored in a struct that outlives the call.
//
// Every field is a scalar: gobind drops slice-typed fields without failing the
// build.
type ConnectConfig struct {
	Host     string
	Port     int
	Username string
	// TLSMode is "implicit" (IMAPS) or "starttls".
	TLSMode string
	// StallSeconds bounds tolerated silence on the connection. Zero uses the
	// package default. It is a seconds value rather than a duration because
	// gomobile does not export time.Duration.
	StallSeconds int
	// RootCAPEM is an extra trust anchor in PEM form, for a self-hosted node
	// whose server certificate is issued by a private CA. It is additive: the
	// system roots still apply, the chain must still verify and the hostname
	// must still match. There is deliberately no "skip verification" switch —
	// such a knob would let an intercepted connection look like a success.
	RootCAPEM string
	// AuthType is "oauth2" when the secret passed beside the config is an OAuth access token, sent with SASL
	// XOAUTH2; empty or "password" logs in with a password. A token is never tried as a password or the reverse.
	AuthType string
	// Interactive gives a manual Outlook sign-in priority over queued sync and IDLE logins.
	Interactive bool
	// TwoStepXOAUTH2 makes an SMTP XOAUTH2 login wait for the server's 334 before sending the response
	// (smtpclient.Config.XOAUTH2TwoStep). The Apple client sets it for Outlook; IMAP ignores it.
	TwoStepXOAUTH2 bool
}

// usesOAuth reports whether the secret beside cfg is an OAuth access token.
func (cfg ConnectConfig) usesOAuth() bool { return cfg.AuthType == "oauth2" }

func validAuthType(authType string) bool {
	return authType == "" || authType == "password" || authType == "oauth2"
}

// CancelHandle cancels one in-flight operation. Cancelling an already finished
// or already cancelled handle is a no-op, so Swift can cancel defensively from
// a deinit.
//
// The fields are unexported: an exported context.Context field would make
// gobind drop every function that mentions the type.
type CancelHandle struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   atomic.Bool
}

// NewCancelHandle creates a cancellation token for one operation.
func NewCancelHandle() *CancelHandle {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), dialTraceKey{}, &dialTrace{}))
	return &CancelHandle{ctx: ctx, cancel: cancel}
}

// Cancel stops the operation. Safe to call more than once and from any thread.
func (h *CancelHandle) Cancel() {
	if h == nil || h.done.Swap(true) {
		return
	}
	h.cancel()
}

// Session is one IMAP connection. It is not safe for concurrent use: the native
// layer serializes calls on a single actor, which is also what keeps the
// gomobile callbacks off multiple threads.
//
// Close is the exception: it may be called from any thread while a command is
// in flight, and it interrupts that command rather than waiting behind it.
type Session struct {
	loginSummary string
	mu           sync.Mutex
	client       *imapclient.Client
	// guard is the stall/cancel wrapper around the socket. imapclient has no
	// context support, so cancellation reaches an in-flight command through
	// here; nil when the connection was built without one.
	guard  *stallGuard
	closed bool
	// lifetime is the parent of every command's context. Close cancels it
	// before taking mu, which is what interrupts a command that holds mu while
	// it waits on a quiet server. Set once at Dial and never reassigned.
	lifetime context.Context
	shutdown context.CancelFunc
	// timeout is commandTimeout as it was when the session was dialled.
	timeout time.Duration
	// config and password are retained so the IDLE connection can be dialled on
	// demand. They never cross the bridge; the credential lives only here and in
	// the caller's own storage.
	config   ConnectConfig
	password string
	// idle is the second connection while IDLE is running, and nil otherwise.
	// It is created by StartIdle and torn down by StopIdle, Close, or the IDLE
	// loop itself when the connection dies.
	idle *idleConnection
	// idleStarting gives up the watch that StartIdle is opening now; nil when
	// there is none.
	idleStarting context.CancelFunc
	// idleExit is why the last watch ended on its own, kept until the next
	// StartIdle or StopIdle so a WaitIdle that arrives after the loop has
	// unregistered still learns the reason instead of "not running".
	idleExit error
	// opened is what the last SELECT on the command connection said; zero when
	// none succeeded.
	opened openedMailbox
	// takesCopies are the mailboxes AppendMessage has seen in the server's list: asked for once, not with every mail.
	takesCopies map[string]bool
}

// openedMailbox is the mailbox the command connection has open. Each bridge call
// used to SELECT it again, one round trip every time: behind a proxy on another
// continent a quarter of a second, four times over for one new mail.
type openedMailbox struct {
	name     string
	validity uint32
	next     goimap.UID
	// counted is how many messages it held, for the one listing of the newest
	// that follows SelectFolderJSON; nil once that is done or anything else was.
	counted *uint32
	at      time.Time
}

// openedFresh is how long that count is good for. A caller that asks where the
// mailbox stands and then for its newest page does both at once; one that comes
// back later must hear of the mail that arrived meanwhile. A variable only so
// tests do not depend on how fast they run.
var openedFresh = 5 * time.Second

// selectMailbox opens mailbox on the command connection. The caller holds s.mu.
func (s *Session) selectMailbox(ctx context.Context, mailbox string) (*goimap.SelectData, error) {
	s.opened = openedMailbox{}
	selected, err := s.client.Select(mailbox, nil).Wait()
	if err != nil {
		return nil, classify(err, ctx)
	}
	s.opened = openedMailbox{name: mailbox, validity: selected.UIDValidity, next: selected.UIDNext, at: time.Now()}
	return selected, nil
}

// hasOpen reports whether every one of uids can be asked for by number without
// opening mailbox again: it is open, and its last SELECT already counted them.
// UIDVALIDITY cannot change under an open mailbox, and a message gone since is
// left out of the answer as it is after a SELECT.
func (s *Session) hasOpen(mailbox string, uids []goimap.UID) bool {
	if s.opened.name == "" || s.opened.name != mailbox {
		return false
	}
	for _, uid := range uids {
		if uid >= s.opened.next {
			return false
		}
	}
	return true
}

// stillHolds reports whether the server has said nothing since the last SELECT that
// changes how many messages there are. With a fetch in between it may: one that
// another device moved away meanwhile leaves the newest page a message short, which
// a sync takes for the whole mailbox, and it then asks after everything it has cached.
func (s *Session) stillHolds(messages uint32) bool {
	open := s.client.Mailbox()
	return open != nil && open.NumMessages == messages
}

// idleConnection is the dedicated monitoring connection. It carries no
// commands: the command connection stays free for SEARCH/FETCH/STORE while this
// one only reports that something changed.
type idleConnection struct {
	client *imapclient.Client
	guard  *stallGuard
	// ctx lives as long as the watch: the caller's handle and the session's
	// lifetime both cancel it.
	ctx    context.Context
	cancel context.CancelFunc
	// done is closed by the IDLE loop when the connection is fully released.
	done chan struct{}
	// exit is why the loop ended: nil when the owner stopped it, a network
	// error when the connection died. Written before done is closed and read
	// only after, so the channel close orders the two.
	exit error
	// stop asks the loop to finish the current IDLE cycle and exit.
	stop chan struct{}
	// events carries "the mailbox changed" signals. It is buffered to one: a
	// change already waiting covers every further change until the caller looks.
	events chan struct{}
	// restart is idleRestart as it was when the watch started.
	restart time.Duration
}

// ProbeResult is the connection report. CapabilitiesJSON is a JSON array of
// strings rather than a []string field, which gobind would silently drop.
type ProbeResult struct {
	CapabilitiesJSON string
	Mailboxes        int
	ElapsedMs        int64
}

// MessageInfo is the metadata subset the native list needs. Collections are
// returned from ListMessagesJSON as a JSON array of these objects.
type MessageInfo struct {
	UID       int64  `json:"uid"`
	MessageID string `json:"messageId"`
	Subject   string `json:"subject"`
	From      string `json:"from"`
	DateMs    int64  `json:"dateMs"`
	// ArrivedMs is when the message came, where DateMs says when it was written (fillFromHeader). Absent over IMAP: there
	// DateMs is the server's own time of arrival.
	ArrivedMs int64 `json:"arrivedMs,omitempty"`
	SizeBytes int64 `json:"sizeBytes"`
	IsRead    bool  `json:"isRead"`
	IsStarred bool  `json:"isStarred"`
	// HasAttachments is a guess from the top-level Content-Type (multipart/mixed). The parsed body is the exact
	// answer; the client replaces this guess with it once the body is fetched.
	HasAttachments bool `json:"hasAttachments"`
	// IsAnswered is the \Answered flag: replied to, here or in another client.
	IsAnswered bool `json:"isAnswered"`
	// IsBulk marks list or machine mail (mail.Header.Bulk).
	IsBulk bool `json:"isBulk"`
	// IsAutoReply marks an automatic answer such as an out-of-office note (mail.Header.AutoReply). Always written, so
	// the app can tell "no" from a MailCore that does not say.
	IsAutoReply bool `json:"isAutoReply"`
	// Category is the inbox category from the header: "" (primary), "subscription" or "notification"
	// (mail.Header.Category). Always written, even when empty, so the app can tell primary from a MailCore that
	// predates categories.
	Category string `json:"category"`
	// AsksReceipt is whom the message asks to tell once it was read (mail.Header.AsksReceipt); null when its header was not
	// read.
	AsksReceipt []string `json:"asksReceipt"`
	// Report is "receipt" or "delivery" when the header says that the message is a read receipt or a bounce, and "" for a
	// letter (mail.Header.Report). Always written, as Category.
	Report string `json:"report"`
	// IsReceiptSent is the $MDNSent keyword (RFC 3503): somebody has answered the request already, in whatever program.
	IsReceiptSent bool `json:"isReceiptSent,omitempty"`
	// IsCopied says that the person put the mail here from another mailbox of theirs (mail.Header.Copied).
	IsCopied bool `json:"isCopied,omitempty"`
	// InReplyTo is the first In-Reply-To message ID, angle brackets included, as MessageID.
	InReplyTo string `json:"inReplyTo,omitempty"`
	// ReplyTo is where an answer goes: the addresses of Reply-To, lower case, without names. Absent when there is no such line, and when
	// it only says the sender's own address again.
	ReplyTo []string `json:"replyTo,omitempty"`
	// To and Cc are the recipients' addresses, lower case, without names: enough to tell mail addressed to the
	// reader from mail they were copied on.
	To []string `json:"to,omitempty"`
	Cc []string `json:"cc,omitempty"`
	// Unavailable marks a message the mailbox has and the server does not hand over (fetchHeaderRows): the UID is then
	// all there is. Listed all the same, since a UID that is missing says the message is gone.
	Unavailable bool `json:"unavailable,omitempty"`
}

// ParsedMessage is the MIME parse result for one message. Address headers are
// rendered strings because the client only displays them; the raw address
// objects stay on the Go side. Bcc is empty but in the person's own copy of mail
// they sent (Submit).
type ParsedMessage struct {
	// UID is the mailbox UID the body was fetched from. It is not part of the
	// MIME document, so ParseMIMEJSON leaves it zero; the native detail view
	// uses it to correlate the body with the header it came from.
	UID            int64
	Subject        string
	From           string
	ReplyTo        string
	To             string
	Cc             string
	Bcc            string
	MessageID      string
	InReplyTo      string
	ReferencesJSON string
	Text           string
	HTML           string
	Snippet        string
	OTPCode        string
	HasOTP         bool
	// SignatureCheck names the check of the message's DKIM signature, which SignedBy waits for. Made only for a message
	// with a code whose sender VerifiedDomain does not already vouch for, and only by a fetch from the server; zero when
	// there is none.
	SignatureCheck int64
	AttachmentNo   int
	// AttachmentsJSON is the JSON array of AttachmentInfo for the same
	// attachments AttachmentNo counts; SaveAttachment takes their Index.
	AttachmentsJSON  string
	RemoteImagesHTML string
	InlineImagesJSON string
	// UnsubscribeHTTPS, UnsubscribeMailto and UnsubscribeOneClick are what List-Unsubscribe and
	// List-Unsubscribe-Post offer (mail.Unsubscribe): an https address, a mailto address, and whether a POST to the
	// https address unsubscribes on its own (RFC 8058). Empty and false when the message offers neither.
	UnsubscribeHTTPS    string
	UnsubscribeMailto   string
	UnsubscribeOneClick bool
	// UnsubscribeListID is List-Id's identifier (mail.ParseListID), lower case; empty when there is none. The app
	// remembers an unsubscribe by it.
	UnsubscribeListID string
	// SignInLink is the message's one https sign-in or verification link (mail.DetectSignInLink), empty when it
	// has none or more than one.
	SignInLink string
	// PasswordLink is the message's one https link that sets a new password (mail.DetectPasswordLink), empty when it has none or more
	// than one. It is among MaskLinksJSON all the same.
	PasswordLink string
	// MaskCodesJSON is the JSON array of the codes the message holds beside OTPCode, in the history it quotes
	// (mail.CodesToHide), and MaskLinksJSON that of the links that confirm ending something or sign in, which SignInLink
	// leaves out (mail.LinksToHide). They are for keeping both out of text that leaves the device, and nothing may offer them. Empty
	// when there are none.
	MaskCodesJSON string
	MaskLinksJSON string
	// PhishingJSON is the JSON array of mail.PhishingSignal for the first From address and the HTML body
	// (mail.DetectPhishing), empty when there is none. A fetch from the server adds the receiving provider's failed
	// DMARC check (applySenderAuth).
	PhishingJSON string
	// VerifiedDomain is the From domain when the receiving provider's own Authentication-Results say the message
	// really came from it (mail.ReceiverSenderAuth). Set only by a fetch from a provider trusted to write them.
	VerifiedDomain string
	// CalendarICS is the message's first iCalendar object (mail.Parsed.Calendar), for the reader's invitation card;
	// empty when it has none.
	CalendarICS string
	// SecurityJSON is the mail.MessageSecurity of the message: its S/MIME signature and whether it is encrypted.
	// Always present, "{}" for an ordinary message, so the app can tell one from a body cached before this was read.
	SecurityJSON string
	// ReceiptRequestJSON is the mail.ReceiptRequest of the message: whom it asks to tell once it was read. Always present, with
	// nobody in it when it does not, so the app can tell that from a body cached before this was read.
	ReceiptRequestJSON string
	// ReportJSON is the mail.Report of the message: what a read receipt or a bounce says. Always present, "{}" for a letter.
	ReportJSON string
	// Important is whether the sender marked the message as one that should not wait (mail.IsImportant).
	Important bool
	// WaysJSON is the JSON array of mail.Way: the journeys, stays and parcels the message speaks of. Always present, "[]" for a letter, so
	// the app can tell one from a body cached before this was read.
	WaysJSON string
}

// AttachmentInfo mirrors mail.AttachmentHeader. ListAttachmentsJSON returns a
// JSON array of these.
type AttachmentInfo struct {
	Index       int
	Filename    string
	ContentType string
	SizeBytes   int64
	ContentID   string
}

// dialTimeout bounds connect + TLS + greeting + login. On a phone a server
// that has not finished all of that in 25 seconds is not reachable on this
// path (typically a blocked route or a proxy that is not forwarding); waiting
// longer only holds the sync and the person refreshing. An Outlook login's
// wait for its turn is not part of it. A variable only so tests can shorten it.
var dialTimeout = 25 * time.Second

const (
	// handshakeStall bounds each read during a dial.
	handshakeStall = 15 * time.Second
	// tcpConnectTimeout bounds the TCP connect alone.
	tcpConnectTimeout = 10 * time.Second
	defaultStall      = 90 * time.Second
	maxFetchBytes     = 48 << 20
	// maxListLimit bounds the convenience "newest N" listing. It is a page size,
	// not a mailbox size: incremental sync uses FetchHeadersJSON, which is not
	// capped this way.
	maxListLimit = 500
	// maxFetchUIDs bounds one explicit UID request. A mailbox-wide fetch of
	// every UID is a sync job, not one bridge call; the caller pages.
	maxFetchUIDs = 2000
	// idleCommandStall bounds IDLE and DONE themselves, so a dead path is found
	// at the next restart instead of waiting out the quiet window.
	idleCommandStall = 20 * time.Second
)

// idleRestart bounds one IDLE command. RFC 2177 servers may drop an IDLE
// connection after 30 minutes of silence, but the path to them gives up much
// sooner: a proxy commonly closes a connection that carried nothing for 300
// seconds, so that every watch died five minutes in and cost two new logins. A socket that died
// without an RST is only noticed when DONE goes unanswered. Re-issuing IDLE
// inside that time keeps the path open and bounds the blind spot.
//
// A variable only so tests can shorten it; a watch reads it once, when it starts.
var idleRestart = 4 * time.Minute

// commandTimeout bounds one command on the command connection, from the moment
// it is issued. A variable rather than a constant only so tests can shorten it;
// each session reads it once, when it is dialled.
var commandTimeout = 60 * time.Second

// Dial connects and authenticates. On failure it returns a non-nil error and a
// nil session; no partial connection is left behind.
//
// cfg is a pointer because gobind skips functions taking a struct by value.
func Dial(cfg *ConnectConfig, password string, handle *CancelHandle) (*Session, error) {
	if cfg == nil {
		return nil, newError(CodeInvalidArgument, "config is required")
	}
	if cfg.Host == "" {
		return nil, newError(CodeInvalidArgument, "host is required")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, newError(CodeInvalidArgument, "port is out of range")
	}
	if cfg.Username == "" {
		return nil, newError(CodeInvalidArgument, "username is required")
	}
	switch cfg.TLSMode {
	case "implicit", "starttls":
	default:
		return nil, newError(CodeInvalidArgument, "tls mode must be implicit or starttls")
	}
	if !validAuthType(cfg.AuthType) {
		return nil, newError(CodeInvalidArgument, "auth type must be password or oauth2")
	}
	ctx := context.Background()
	if handle != nil {
		ctx = handle.ctx
	}

	var login outlookLogin
	client, guard, err := dialIMAPReporting(ctx, *cfg, password, nil, &login)
	if err != nil {
		return nil, dialError(err, ctx)
	}
	// The account details are kept for the IDLE connection. go-imap cannot send
	// a command on a client that is idling, so IDLE is a second, dedicated
	// connection (§5.2's dual-connection model); opening it later needs the same
	// endpoint and credential, and holding them here is what keeps them out of
	// Swift.
	lifetime, shutdown := context.WithCancel(context.Background())
	return &Session{
		loginSummary: login.summary,
		client:       client, guard: guard, lifetime: lifetime, shutdown: shutdown, timeout: commandTimeout,
		config: *cfg, password: password,
	}, nil
}

// dialError classifies a failed dial. One that failed once the server had greeted and the login was under way says so,
// ahead of the cause: the app's diagnostics then tell a refused AUTHENTICATE from a connection that never got that far
// (stage=login).
func dialError(err error, ctx context.Context) error {
	classified := classify(err, ctx)
	var during *loginFailure
	var bridge *BridgeError
	if errors.As(err, &during) && errors.As(classified, &bridge) {
		return newError(bridge.Code, "login: "+bridge.Message)
	}
	return classified
}

func dialIMAP(
	ctx context.Context,
	cfg ConnectConfig,
	password string,
	handler *imapclient.UnilateralDataHandler,
) (*imapclient.Client, *stallGuard, error) {
	return dialIMAPReporting(ctx, cfg, password, handler, &outlookLogin{})
}

// dialIMAPReporting connects and logs in within dialTimeout, which starts once an Outlook login has its turn. ctx is
// the caller's own; running out of dialTimeout is reported as context.DeadlineExceeded beside the cause.
func dialIMAPReporting(ctx context.Context, cfg ConnectConfig, password string, handler *imapclient.UnilateralDataHandler, login *outlookLogin) (*imapclient.Client, *stallGuard, error) {
	if cfg.outlookIMAP() {
		login.interactive = cfg.Interactive && handler == nil
		endTurn, err := waitForOutlookLogin(ctx, login.interactive)
		if err != nil {
			return nil, nil, err
		}
		defer endTurn()
	}
	limited, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	client, guard, err := dialAttempts(limited, cfg, password, handler, login)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		err = errors.Join(limited.Err(), err)
	}
	return client, guard, err
}

// dialAttempts is one dial: an attempt, and the one that may follow it (over IPv4 after an IPv6 path stalled, or in
// the other form of Outlook's login).
func dialAttempts(ctx context.Context, cfg ConnectConfig, password string, handler *imapclient.UnilateralDataHandler, login *outlookLogin) (*imapclient.Client, *stallGuard, error) {
	stall := defaultStall
	if cfg.StallSeconds > 0 {
		stall = time.Duration(cfg.StallSeconds) * time.Second
	}
	options := &imapclient.Options{
		TLSConfig:             tlsConfigFor(cfg.Host),
		Dialer:                &net.Dialer{Timeout: tcpConnectTimeout},
		UnilateralDataHandler: handler,
	}
	if cfg.RootCAPEM != "" {
		pool, err := appendRootCA(options.TLSConfig.RootCAs, cfg.RootCAPEM)
		if err != nil {
			return nil, nil, err
		}
		options.TLSConfig.RootCAs = pool
	}
	address := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	client, guard, conn, err := connectIMAP(ctx, cfg, password, options, address, stall, login)
	if err != nil && fallsBackToIPv4(ctx, conn) {
		// The IPv6 path took the connection and then stalled before the server spoke TLS (a broken PMTU or filtered
		// ICMPv6 path: the OS's Happy Eyeballs only races the TCP connect, which succeeded). The same server over
		// IPv4 usually answers at once, and later connections, SMTP's included, go there first.
		preferIPv4.Store(true)
		retried, retryGuard, _, retryErr := connectIMAP(ctx, cfg, password, options, address, stall, login)
		if retryErr == nil || cfg.outlookIMAP() {
			client, guard, err = retried, retryGuard, retryErr
		}
	}
	if login.fallback != "" && ctx.Err() == nil {
		// The first socket was closed on the rejected AUTHENTICATE.
		client, guard, _, err = connectIMAP(ctx, cfg, password, options, address, stall, login)
	}
	return client, guard, err
}

// connectIMAP is one connection attempt: connect, TLS (implicit or STARTTLS), login. It returns the connection it
// used even when the attempt failed, so the caller can tell which address family stalled.
func connectIMAP(
	ctx context.Context, cfg ConnectConfig, password string, options *imapclient.Options, address string, stall time.Duration, report *outlookLogin,
) (*imapclient.Client, *stallGuard, net.Conn, error) {
	trace := traceOf(ctx)
	trace.begin(cfg.Host, cfg.Port)
	if cfg.TLSMode == "starttls" {
		conn, err := trace.dial(ctx, address, tcpConnectTimeout)
		if err != nil {
			return nil, nil, nil, err
		}
		guard := newStallGuard(conn, min(stall, handshakeStall))
		// The greeting, STARTTLS and authentication all happen inside go-imap,
		// which takes no context; the guard is what lets the dial's deadline and
		// the caller's handle reach them.
		guard.watch(ctx)
		started := time.Now()
		client, err := imapclient.NewStartTLS(guard, options)
		trace.note("secure", time.Since(started), err)
		if err != nil {
			_ = conn.Close()
			return nil, nil, conn, err
		}
		started = time.Now()
		err = authenticate(client, cfg, password, report)
		trace.note("login", time.Since(started), err)
		if err != nil {
			_ = client.Close()
			return nil, nil, nil, err
		}
		guard.releaseWatch()
		if err := ctx.Err(); err != nil {
			_ = client.Close()
			return nil, nil, nil, err
		}
		guard.setWindow(stall)
		return client, guard, conn, nil
	}
	conn, err := trace.dial(ctx, address, tcpConnectTimeout)
	if err != nil {
		return nil, nil, nil, err
	}
	guard := newStallGuard(conn, min(stall, handshakeStall))
	secure := tlsClient(guard, options.TLSConfig)
	started := time.Now()
	err = secure.HandshakeContext(ctx)
	trace.note("secure", time.Since(started), err)
	if err != nil {
		_ = conn.Close()
		return nil, nil, conn, err
	}
	guard.watch(ctx)
	client := imapclient.New(secure, options)
	started = time.Now()
	err = authenticate(client, cfg, password, report)
	trace.note("login", time.Since(started), err)
	if err != nil {
		_ = client.Close()
		return nil, nil, nil, err
	}
	guard.releaseWatch()
	// A cancellation that landed between the last read and releaseWatch has
	// already poisoned the guard; such a connection is not handed out.
	if err := ctx.Err(); err != nil {
		_ = client.Close()
		return nil, nil, nil, err
	}
	guard.setWindow(stall)
	return client, guard, conn, nil
}

// loginFailure marks an error from the login step (LOGIN or AUTHENTICATE), so Dial can say the connection got that
// far. It wraps the cause unchanged for classify.
type loginFailure struct{ err error }

func (f *loginFailure) Error() string { return f.err.Error() }
func (f *loginFailure) Unwrap() error { return f.err }

func authenticate(client *imapclient.Client, cfg ConnectConfig, password string, report *outlookLogin) error {
	var err error
	if cfg.outlookIMAP() {
		err = report.run(client, cfg.Username, password)
	} else {
		err = login(client, cfg, password)
	}
	if err != nil {
		return &loginFailure{err: err}
	}
	identify(client)
	return nil
}

func login(client *imapclient.Client, cfg ConnectConfig, password string) error {
	username := cfg.Username
	if cfg.usesOAuth() {
		return client.Authenticate(&auth.XOAUTH2{Username: username, AccessToken: password})
	}
	if client.Caps().Has(goimap.AuthCap("PLAIN")) {
		return client.Authenticate(plainAuth(username, password))
	}
	return client.Login(username, password).Wait()
}

// identify sends the RFC 2971 ID after login, as the server and the watcher do (internal/provider/imap/conn.go):
// NetEase 163 and 126 refuse SELECT with "Unsafe Login" from a client that has not identified itself, and the
// Chinese providers throttle anonymous clients harder. Only to a server that advertises ID, and a refusal is not
// fatal: a provider that does not care loses one round trip, and SELECT reports any real failure.
func identify(client *imapclient.Client) {
	if !client.Caps().Has(goimap.CapID) {
		return
	}
	data := &goimap.IDData{Name: "NexusMail", Vendor: "NexusMail"}
	if version.Value != "dev" {
		data.Version = version.Value
	}
	_, _ = client.ID(data).Wait()
}

// Close releases the connection. It is idempotent and safe to call from any
// thread while a command is in flight.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	// Interrupt first, then lock. A command holds mu for its whole round trip,
	// so taking the lock first would wait out a quiet server's stall window
	// before Close could do anything.
	if s.shutdown != nil {
		s.shutdown()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.idle != nil {
		s.stopIdleLocked()
	}
	if s.guard != nil {
		s.guard.releaseWatch()
	}
	if s.client == nil {
		return nil
	}
	// An interrupted connection is closed without its TLS close_notify, because
	// the guard now fails every write; that is the intended outcome of the
	// interruption, not a failure to report.
	interrupted := s.guard != nil && s.guard.cancelled.Load()
	err := s.client.Close()
	s.client = nil
	if err != nil && !interrupted {
		return newError(CodeNetwork, err.Error())
	}
	return nil
}

// Probe lists mailboxes and reports capabilities, so the client can validate a
// connection before persisting an account.
func (s *Session) Probe(handle *CancelHandle) (*ProbeResult, error) {
	started := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	ctx, cancel := s.operationContext(handle)
	defer cancel()

	mailboxes, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return nil, classify(err, ctx)
	}
	capabilities := make([]string, 0, 16)
	for capability := range s.client.Caps() {
		capabilities = append(capabilities, string(capability))
	}
	encoded, err := json.Marshal(capabilities)
	if err != nil {
		return nil, newError(CodeInternal, err.Error())
	}
	return &ProbeResult{
		CapabilitiesJSON: string(encoded),
		Mailboxes:        len(mailboxes),
		ElapsedMs:        time.Since(started).Milliseconds(),
	}, nil
}

// folderInfo is the JSON shape of one mailbox. It is unexported on purpose:
// Attributes is a slice, and gobind silently drops any exported type that
// carries one, so only JSON strings cross the bridge.
type folderInfo struct {
	Name       string   `json:"name"`
	Delimiter  string   `json:"delimiter"`
	Attributes []string `json:"attributes"`
}

// ListFoldersJSON returns every mailbox as a JSON array of folderInfo.
func (s *Session) ListFoldersJSON() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	// Armed on the socket: the deadline, the session's Close and nothing else
	// can interrupt a command that imapclient is waiting on.
	ctx, cancel := s.operationContext(nil)
	defer cancel()

	listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return "", classify(err, ctx)
	}
	folders := make([]folderInfo, 0, len(listed))
	for _, mailbox := range listed {
		attributes := make([]string, 0, len(mailbox.Attrs))
		for _, attribute := range mailbox.Attrs {
			attributes = append(attributes, string(attribute))
		}
		folders = append(folders, folderInfo{
			Name:       mailbox.Mailbox,
			Delimiter:  string(mailbox.Delim),
			Attributes: attributes,
		})
	}
	encoded, err := json.Marshal(folders)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// SelectFolderJSON selects one mailbox and returns {"uidvalidity","uidnext","messages"}.
// The client compares UIDVALIDITY across launches to detect a rebuilt mailbox,
// so the value must come from the server, never a constant. "messages" is the
// EXISTS count: when it grows by less than UIDNEXT does, mail left the mailbox
// (deleted or moved by another client), which UIDNEXT alone never shows.
func (s *Session) SelectFolderJSON(mailbox string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	if mailbox == "" {
		return "", newError(CodeInvalidArgument, "mailbox is required")
	}
	// Armed on the socket: the deadline, the session's Close and nothing else
	// can interrupt a command that imapclient is waiting on.
	ctx, cancel := s.operationContext(nil)
	defer cancel()

	selected, err := s.selectMailbox(ctx, mailbox)
	if err != nil {
		return "", err
	}
	s.opened.counted = &selected.NumMessages
	encoded, err := json.Marshal(struct {
		UIDValidity uint32 `json:"uidvalidity"`
		UIDNext     uint32 `json:"uidnext"`
		Messages    uint32 `json:"messages"`
	}{
		UIDValidity: selected.UIDValidity,
		UIDNext:     uint32(selected.UIDNext),
		Messages:    selected.NumMessages,
	})
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// ListMessagesJSON returns the newest limit headers from one mailbox as a JSON
// array of MessageInfo, newest first. A JSON string is used because gobind does
// not export slices.
//
// It is a convenience for a first screen only. Anything that must return a
// specific message — incremental sync by UID, or reopening one the user tapped —
// uses FetchHeadersJSON, because "the newest N" cannot answer for a UID that is
// older than the newest N, and silently returning fewer rows than requested
// would look like an empty mailbox rather than a bug.
func (s *Session) ListMessagesJSON(mailbox string, limit int) (string, error) {
	if limit <= 0 || limit > maxListLimit {
		return "", newError(CodeInvalidArgument, "limit must be between 1 and 500")
	}
	uids, err := s.newestUIDs(mailbox, uint32(limit))
	if err != nil {
		return "", err
	}
	return s.fetchHeadersJSON(mailbox, uids, false)
}

// ListMessagesBeforeJSON returns up to limit headers whose UIDs are below beforeUID: the next page back from the
// oldest message a client holds. The mailbox epoch must match, so a page from a rebuilt mailbox is never mixed with
// the old one. An empty array means there is nothing older.
func (s *Session) ListMessagesBeforeJSON(mailbox string, uidValidity int64, beforeUID int64, limit int) (string, error) {
	if limit <= 0 || limit > maxListLimit {
		return "", newError(CodeInvalidArgument, "limit must be between 1 and 500")
	}
	if beforeUID <= 0 || beforeUID > math.MaxUint32 {
		return "", newError(CodeInvalidArgument, "beforeUID must be a positive 32-bit integer")
	}
	uids, err := s.uidsBefore(mailbox, uidValidity, goimap.UID(beforeUID), limit)
	if err != nil {
		return "", err
	}
	return s.fetchHeadersJSON(mailbox, uids, false)
}

func (s *Session) uidsBefore(mailbox string, uidValidity int64, before goimap.UID, limit int) ([]goimap.UID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	if err := s.selectActionMailbox(ctx, mailbox, uidValidity); err != nil {
		return nil, err
	}
	if before <= 1 {
		return nil, nil
	}
	set := goimap.UIDSet{}
	set.AddRange(1, before-1)
	found, err := s.client.UIDSearch(&goimap.SearchCriteria{UID: []goimap.UIDSet{set}}, nil).Wait()
	if err != nil {
		return nil, classify(err, ctx)
	}
	var uids []goimap.UID
	for _, uid := range found.AllUIDs() {
		if uid < before {
			uids = append(uids, uid)
		}
	}
	slices.Sort(uids)
	if len(uids) > limit {
		uids = uids[len(uids)-limit:]
	}
	return uids, nil
}

// FetchHeadersJSON returns exactly the headers for the given UIDs, in the order
// the server reports them. A UID that is not in the mailbox — expunged between
// the search and the fetch, or never present — is absent from the result rather
// than invented, so a caller can tell "gone" from "empty header"; one the server
// has and refuses to hand over is there with Unavailable set.
func (s *Session) FetchHeadersJSON(mailbox string, uidsJSON string) (string, error) {
	uids, err := decodeUIDs(uidsJSON)
	if err != nil {
		return "", err
	}
	if len(uids) == 0 {
		return "[]", nil
	}
	return s.fetchHeadersJSON(mailbox, uids, true)
}

func decodeUIDs(uidsJSON string) ([]goimap.UID, error) {
	if strings.TrimSpace(uidsJSON) == "" {
		return nil, nil
	}
	var raw []int64
	if err := json.Unmarshal([]byte(uidsJSON), &raw); err != nil {
		return nil, newError(CodeInvalidArgument, "uids must be a JSON array of integers")
	}
	if len(raw) > maxFetchUIDs {
		return nil, newError(CodeInvalidArgument, "too many uids in one request")
	}
	uids := make([]goimap.UID, 0, len(raw))
	for _, uid := range raw {
		if uid <= 0 {
			return nil, newError(CodeInvalidArgument, "uids must be positive")
		}
		uids = append(uids, goimap.UID(uid))
	}
	return uids, nil
}

// newestUIDs finds the highest UIDs in a mailbox without downloading any header.
// The previous implementation fetched the newest N sequence numbers and then
// filtered them in Swift, which could not answer for an old UID at all.
func (s *Session) newestUIDs(mailbox string, limit uint32) ([]goimap.UID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	if mailbox == "" {
		return nil, newError(CodeInvalidArgument, "mailbox is required")
	}
	// Armed on the socket: the deadline, the session's Close and nothing else
	// can interrupt a command that imapclient is waiting on.
	ctx, cancel := s.operationContext(nil)
	defer cancel()

	messages := uint32(0)
	if counted := s.opened.counted; counted != nil && s.hasOpen(mailbox, nil) && time.Since(s.opened.at) < openedFresh && s.stillHolds(*counted) {
		messages = *counted
		s.opened.counted = nil
	} else {
		selected, err := s.selectMailbox(ctx, mailbox)
		if err != nil {
			return nil, err
		}
		messages = selected.NumMessages
	}
	if messages == 0 {
		return nil, nil
	}
	from := uint32(1)
	if messages > limit {
		from = messages - limit + 1
	}
	// UID SEARCH over the sequence range, not FETCH (UID): QQ answers a
	// UID-only FETCH as "* 5 FETCH (UID 123 )", which go-imap rejects as
	// malformed and drops the connection, so every QQ sync would fail here.
	sequence := goimap.SeqSet{}
	sequence.AddRange(from, messages)
	found, err := s.client.UIDSearch(&goimap.SearchCriteria{SeqNum: []goimap.SeqSet{sequence}}, nil).Wait()
	if err != nil {
		return nil, classify(err, ctx)
	}
	uids := found.AllUIDs()
	slices.Sort(uids)
	return uids, nil
}

// fetchHeadersJSON runs the one and only header fetch. Both public entry points
// funnel through it so the envelope-to-JSON mapping, including the Message-ID
// the DTO used to leave empty, exists once. byNumber is fetchHeaderRows's.
func (s *Session) fetchHeadersJSON(mailbox string, uids []goimap.UID, byNumber bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	if mailbox == "" {
		return "", newError(CodeInvalidArgument, "mailbox is required")
	}
	if len(uids) == 0 {
		return "[]", nil
	}
	if !s.hasOpen(mailbox, uids) {
		if err := s.openForHeaders(mailbox); err != nil {
			return "", err
		}
	}
	messages, err := s.fetchHeaderRows(mailbox, uids, byNumber)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(messages)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

func (s *Session) openForHeaders(mailbox string) error {
	// Armed on the socket: the deadline, the session's Close and nothing else
	// can interrupt a command that imapclient is waiting on.
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	_, err := s.selectMailbox(ctx, mailbox)
	return err
}

// fillFromHeader sets the list fields a raw header block carries: subject, Message-ID, In-Reply-To, recipients, the
// bulk and automatic-reply marks, the request for a receipt and whether it is one, the sender, the date and the time of arrival. The last two are the Date header and the
// last server's Received line, each in place of the other where that is missing. IMAP's header section and POP3's TOP n 0
// both feed it.
func fillFromHeader(info *MessageInfo, raw []byte) {
	if raw == nil {
		return
	}
	header := mail.ParseHeader(raw)
	info.Subject = header.Subject
	// The header carries the bare Message-ID; the angle brackets are
	// part of the wire syntax and every other Message-ID in this
	// repository (mail.Parsed.MessageID) keeps them, so the header list
	// and the detail view agree on the same string.
	if header.MessageID != "" {
		info.MessageID = "<" + header.MessageID + ">"
	}
	if len(header.InReplyTo) > 0 && header.InReplyTo[0] != "" {
		info.InReplyTo = "<" + header.InReplyTo[0] + ">"
	}
	info.ReplyTo = lowerAddresses(header.ReplyTo)
	if len(info.ReplyTo) == 1 && len(header.From) > 0 && strings.EqualFold(info.ReplyTo[0], header.From[0].Address) {
		info.ReplyTo = nil
	}
	info.To = lowerAddresses(header.To)
	info.Cc = lowerAddresses(header.CC)
	info.IsBulk = header.Bulk
	info.IsAutoReply = header.AutoReply
	info.Category = header.Category
	info.AsksReceipt = header.AsksReceipt
	info.Report = header.Report
	info.IsCopied = header.Copied
	if len(header.From) > 0 {
		// Rendered here rather than with net/mail's String, which would
		// RFC 2047-encode a non-ASCII name; the JSON shape matches the
		// parsed-message shape.
		from := header.From[0]
		if from.Name != "" {
			info.From = fmt.Sprintf("%s <%s>", from.Name, from.Address)
		} else {
			info.From = from.Address
		}
	}
	written, arrived := header.Date, header.Received
	if written.IsZero() {
		written = arrived
	}
	if arrived.IsZero() {
		arrived = written
	}
	if !written.IsZero() {
		info.DateMs, info.ArrivedMs = written.UnixMilli(), arrived.UnixMilli()
	}
}

func lowerAddresses(list []*netmail.Address) []string {
	out := make([]string, 0, len(list))
	for _, address := range list {
		if address != nil && address.Address != "" {
			out = append(out, strings.ToLower(address.Address))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// attachmentHint reads a header block holding the Content-Type field: multipart/mixed is how mail with attachments is
// sent. It is a guess, and only ever a hint in the list.
func attachmentHint(header []byte) bool {
	if len(header) == 0 {
		return false
	}
	fields, _ := textproto.NewReader(bufio.NewReader(bytes.NewReader(header))).ReadMIMEHeader()
	media, _, err := mime.ParseMediaType(fields.Get("Content-Type"))
	return err == nil && media == "multipart/mixed"
}

// FetchParseJSON retrieves one message by UID and parses it, including OTP
// detection. The raw body never crosses the bridge.
func (s *Session) FetchParseJSON(mailbox string, uid int64) (string, error) {
	return s.fetchReaderJSON(mailbox, uid, 0, 0)
}

// FetchReaderJSON binds a reader fetch to the cached mailbox epoch. A reset
// cannot silently return another message with the same UID.
func (s *Session) FetchReaderJSON(mailbox string, uid int64, uidvalidity int64) (string, error) {
	if uid <= 0 || uid > 1<<32-1 {
		return "", newError(CodeInvalidArgument, "invalid message UID")
	}
	if uidvalidity <= 0 || uidvalidity > 1<<32-1 {
		return "", newError(CodeInvalidArgument, "invalid mailbox epoch")
	}
	return s.fetchReaderJSON(mailbox, uid, uidvalidity, 0)
}

// FetchSmallReaderJSON is FetchReaderJSON for a message shorter than atMost bytes; any other fails with CodeTooLarge
// once that much of it came. For a connection that has other work: a message with a large attachment must not hold it.
func (s *Session) FetchSmallReaderJSON(mailbox string, uid int64, uidvalidity int64, atMost int64) (string, error) {
	if uid <= 0 || uid > 1<<32-1 || uidvalidity <= 0 || uidvalidity > 1<<32-1 {
		return "", newError(CodeInvalidArgument, "invalid message identity")
	}
	if atMost <= 0 || atMost > maxFetchBytes {
		return "", newError(CodeInvalidArgument, "invalid size limit")
	}
	return s.fetchReaderJSON(mailbox, uid, uidvalidity, atMost)
}

func (s *Session) fetchReaderJSON(mailbox string, uid int64, uidvalidity int64, atMost int64) (string, error) {
	// The lock covers the IMAP exchange only: parsing works on the bytes already fetched.
	s.mu.Lock()
	raw, fetchedUID, err := s.fetchRawLocked(mailbox, uid, uidvalidity, atMost, 0)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	encoded, err := parseToJSON(raw)
	if err != nil {
		return "", err
	}
	// The UID is not part of the MIME document, so it is attached after parsing
	// rather than threaded through parseToJSON: ParseMIMEJSON (raw bytes with no
	// mailbox) legitimately has none to report.
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	parsed.UID = int64(fetchedUID)
	applySenderAuth(&parsed, mail.ReceiverSenderAuth(raw, provider.ReceiverAuthservIDs(s.config.Host)))
	// The receiving provider's word for the same thing is as good (NexusOTP's MailOTPSource.authority), and is here now.
	if parsed.HasOTP && parsed.VerifiedDomain == "" {
		parsed.SignatureCheck = beginSignatureCheck(raw)
	}
	spliced, err := json.Marshal(parsed)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(spliced), nil
}

// SaveAttachment fetches one message and writes its index-th attachment (the
// Index of ParsedMessage.AttachmentsJSON) to destPath, an absolute path the app
// chose inside its own container. The bytes go to a file rather than across the
// bridge: an attachment can be tens of megabytes, and a JSON string would hold
// it twice in memory. The file is written to a temporary name and renamed, so a
// reader never sees half of it; it is readable only by the app (0600).
func (s *Session) SaveAttachment(mailbox string, uid int64, uidvalidity int64, index int64, destPath string) (string, error) {
	if uid <= 0 || uid > 1<<32-1 || uidvalidity <= 0 || uidvalidity > 1<<32-1 {
		return "", newError(CodeInvalidArgument, "invalid message identity")
	}
	if index < 0 || index > 1<<20 {
		return "", newError(CodeInvalidArgument, "invalid attachment index")
	}
	if destPath == "" || !filepath.IsAbs(destPath) || filepath.Clean(destPath) != destPath {
		return "", newError(CodeInvalidArgument, "destination must be a clean absolute path")
	}
	s.mu.Lock()
	raw, _, err := s.fetchRawLocked(mailbox, uid, uidvalidity, 0, largestTransfer)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	content, _ := mail.OpenSecured(raw)
	header, data, err := mail.OpenAttachment(bytes.NewReader(content), int(index))
	if err != nil {
		return "", newError(CodeProtocol, "attachment not found")
	}
	if err := writeFileAtomically(destPath, data); err != nil {
		return "", newError(CodeInternal, "could not write the attachment")
	}
	encoded, err := json.Marshal(attachmentInfos([]mail.AttachmentHeader{header})[0])
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// SaveRawMessage writes one message's original, as the server keeps it, to destPath and returns its size: the .eml
// an export saves. It is read with BODY.PEEK[], so the message stays unread, and within the same size limit as the
// reader. Nothing of it is logged.
func (s *Session) SaveRawMessage(mailbox string, uid int64, uidvalidity int64, destPath string) (int64, error) {
	if uid <= 0 || uid > 1<<32-1 || uidvalidity <= 0 || uidvalidity > 1<<32-1 {
		return 0, newError(CodeInvalidArgument, "invalid message identity")
	}
	if destPath == "" || !filepath.IsAbs(destPath) || filepath.Clean(destPath) != destPath {
		return 0, newError(CodeInvalidArgument, "destination must be a clean absolute path")
	}
	s.mu.Lock()
	raw, _, err := s.fetchRawLocked(mailbox, uid, uidvalidity, 0, largestTransfer)
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if err := writeFileAtomically(destPath, raw); err != nil {
		return 0, newError(CodeInternal, "could not write the message")
	}
	return int64(len(raw)), nil
}

func writeFileAtomically(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp) // a no-op once renamed
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func attachmentInfos(headers []mail.AttachmentHeader) []AttachmentInfo {
	result := make([]AttachmentInfo, 0, len(headers))
	for _, header := range headers {
		result = append(result, AttachmentInfo{
			Index:       header.Index,
			Filename:    header.Filename,
			ContentType: header.ContentType,
			SizeBytes:   header.SizeBytes,
			ContentID:   header.ContentID,
		})
	}
	return result
}

// fetchRawLocked returns one message's raw MIME bytes and its UID. With atMost
// above zero no more than that is read, and a message that is not shorter fails
// with CodeTooLarge. The caller holds s.mu.
func (s *Session) fetchRawLocked(mailbox string, uid int64, uidvalidity int64, atMost int64, longer time.Duration) ([]byte, goimap.UID, error) {
	if err := s.usable(); err != nil {
		return nil, 0, err
	}
	if mailbox == "" {
		return nil, 0, newError(CodeInvalidArgument, "mailbox is required")
	}
	if uid <= 0 {
		return nil, 0, newError(CodeInvalidArgument, "uid must be positive")
	}
	// Armed on the socket: the deadline, the session's Close and nothing else
	// can interrupt a command that imapclient is waiting on.
	ctx, cancel := s.operationContextFor(nil, longer)
	defer cancel()

	if !s.hasOpen(mailbox, []goimap.UID{goimap.UID(uid)}) {
		if _, err := s.selectMailbox(ctx, mailbox); err != nil {
			return nil, 0, err
		}
	}
	if uidvalidity != 0 && int64(s.opened.validity) != uidvalidity {
		return nil, 0, newError(CodeProtocol, "mailbox epoch changed; refresh the inbox")
	}
	section := &goimap.FetchItemBodySection{Peek: true}
	if atMost > 0 {
		section.Partial = &goimap.SectionPartial{Offset: 0, Size: atMost}
	}
	// UIDSetNum, not SeqSet.AddNum: AddNum would emit a plain sequence number,
	// so after any expunge the bridge would return a different message than the
	// one the user opened — including a different OTP. The rest of the
	// repository fetches bodies the same way (internal/provider/imap/body.go:143).
	fetch := s.client.Fetch(goimap.UIDSetNum(goimap.UID(uid)), &goimap.FetchOptions{
		UID:          true,
		BodySection:  []*goimap.FetchItemBodySection{section},
		RFC822Size:   true,
		InternalDate: true,
	})
	raw, fetchedUID, found, tooLarge, readErr := readFetchedBody(fetch)
	if err := fetch.Close(); err != nil {
		return nil, 0, classify(err, ctx)
	}
	if readErr != nil {
		return nil, 0, classify(readErr, ctx)
	}
	if tooLarge {
		return nil, 0, newError(CodeTooLarge, "message exceeds the parse limit")
	}
	if !found {
		return nil, 0, newError(CodeProtocol, "message not found")
	}
	// Told by what came and not by RFC822.SIZE, which some servers estimate: as much as was asked for may not be all.
	if atMost > 0 && int64(len(raw)) >= atMost {
		return nil, 0, newError(CodeTooLarge, "message is larger than asked for")
	}
	return raw, fetchedUID, nil
}

// fetchLimit is maxFetchBytes, a variable only so a test can make a small message oversized.
var fetchLimit int64 = maxFetchBytes

// readFetchedBody reads the one message a UID FETCH of BODY.PEEK[] returns, keeping at most fetchLimit bytes. The
// literal states its length before its first byte, so an oversized message is refused there: what is left of it is
// drained by imapclient into nothing rather than collected, so a large attachment no longer passes through memory
// before the limit applies (2026-12-01 R49). A server that understates the length is still cut off at the limit.
func readFetchedBody(fetch *imapclient.FetchCommand) (raw []byte, uid goimap.UID, found, tooLarge bool, err error) {
	for message := fetch.Next(); message != nil; message = fetch.Next() {
		for item := message.Next(); item != nil; item = message.Next() {
			switch data := item.(type) {
			case imapclient.FetchItemDataUID:
				uid = data.UID
			case imapclient.FetchItemDataBodySection:
				if found || tooLarge || data.Literal == nil {
					continue
				}
				if data.Literal.Size() > fetchLimit {
					tooLarge = true
					continue
				}
				body, readErr := io.ReadAll(io.LimitReader(data.Literal, fetchLimit+1))
				if readErr != nil {
					return nil, 0, false, false, readErr
				}
				if int64(len(body)) > fetchLimit {
					tooLarge = true
					continue
				}
				raw, found = body, true
			}
		}
	}
	return raw, uid, found, tooLarge, nil
}

// StartIdle begins watching a mailbox over a second, dedicated connection and
// returns as soon as IDLE is established, so the caller learns immediately
// whether the server supports it. A server without the capability fails with
// CodeProtocol and the caller falls back to polling — RFC 2177 makes IDLE an
// extension rather than a base command, so that fallback is part of the
// contract rather than a degraded mode. The command connection already knows
// what the server offers, so asking one without IDLE costs no login.
//
// Changes are delivered through WaitIdle rather than a callback: gobind cannot
// export a function parameter, so a callback signature would be silently
// dropped from the framework instead of failing the build.
//
// The handle bounds the watch itself: cancelling it, or closing the session,
// stops the monitoring connection, so a caller that abandons the session is not
// left with a goroutine holding a socket. Calling StartIdle while a watch is
// running or starting is rejected rather than opening a second connection; a
// watch whose connection has died is replaced.
func (s *Session) StartIdle(mailbox string, handle *CancelHandle) error {
	ctx, cancel, err := s.reserveIdle(mailbox, handle)
	if err != nil {
		return err
	}
	// Without the lock: the login takes a while, an Outlook one also waits for
	// its turn, and the session's own commands go on meanwhile.
	connection, err := s.openIdle(ctx, mailbox)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idleStarting = nil
	if err == nil && ctx.Err() != nil {
		// Given up just as the server answered.
		_ = connection.client.Close()
		err = newError(CodeCanceled, "idle cancelled")
	}
	if err != nil {
		cancel()
		return err
	}
	connection.ctx, connection.cancel = ctx, cancel
	s.idle = connection
	go s.runIdle(connection)
	return nil
}

// reserveIdle checks that a watch can start and notes that one is starting. The
// context it returns lives as long as the watch: the caller's handle, StopIdle
// and the session's lifetime all end it.
func (s *Session) reserveIdle(mailbox string, handle *CancelHandle) (context.Context, context.CancelFunc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, nil, err
	}
	if mailbox == "" {
		return nil, nil, newError(CodeInvalidArgument, "mailbox is required")
	}
	if s.idleStarting != nil {
		return nil, nil, newError(CodeInvalidArgument, "idle is already running")
	}
	if s.idle != nil {
		select {
		case <-s.idle.done:
			// The loop has already released that connection; its unregistering
			// is only waiting for this lock.
			s.idle = nil
		default:
			return nil, nil, newError(CodeInvalidArgument, "idle is already running")
		}
	}
	s.idleExit = nil
	if !s.offersIdle() {
		return nil, nil, newError(CodeProtocol, "server does not advertise IDLE")
	}

	base := s.lifetime
	if base == nil {
		base = context.Background()
	}
	ctx, cancelWatch := context.WithCancel(base)
	stopHandle := func() bool { return false }
	if handle != nil {
		stopHandle = context.AfterFunc(handle.ctx, cancelWatch)
	}
	cancel := func() {
		stopHandle()
		cancelWatch()
	}
	s.idleStarting = cancel
	return ctx, cancel, nil
}

// offersIdle is what the command connection was told. A server that has not
// said is tried. The watch's handle stays out of it: an interrupted command
// takes its connection with it, and this one is not the watch's.
func (s *Session) offersIdle() bool {
	_, release := s.operationContext(nil)
	defer release()
	caps := s.client.Caps()
	return caps == nil || caps.Has(goimap.CapIdle)
}

// openIdle logs in a second time and selects the mailbox there. Its errors carry
// the server's own reason: they are classified while ctx is still live, since a
// cancelled one is all classify would see.
func (s *Session) openIdle(ctx context.Context, mailbox string) (*idleConnection, error) {
	// Unilateral data is delivered on the client's own read loop, which blocks
	// while the handler runs, so the handler only records "something changed";
	// the caller re-syncs over the command connection.
	events := make(chan struct{}, 1)
	signal := func() {
		select {
		case events <- struct{}{}:
		default: // a pending signal already covers this change
		}
	}
	handler := &imapclient.UnilateralDataHandler{
		Mailbox: func(*imapclient.UnilateralDataMailbox) { signal() },
		Expunge: func(uint32) { signal() },
		Fetch:   func(*imapclient.FetchMessageData) { signal() },
	}
	client, guard, err := dialIMAP(ctx, s.config, s.password, handler)
	if err != nil {
		return nil, dialError(err, ctx)
	}
	// Establishing the watch is bounded like a dial; the watch itself lives as
	// long as ctx.
	setup, setupCancel := context.WithTimeout(ctx, dialTimeout)
	defer setupCancel()
	guard.watch(setup)
	caps := client.Caps()
	_, err = client.Select(mailbox, nil).Wait()
	guard.releaseWatch()
	if err == nil {
		err = setup.Err()
	}
	if err != nil {
		err = classify(err, setup)
		_ = client.Close()
		return nil, err
	}
	if caps != nil && !caps.Has(goimap.CapIdle) {
		// One name may stand for servers that differ.
		_ = client.Close()
		return nil, newError(CodeProtocol, "server does not advertise IDLE")
	}
	return &idleConnection{
		client:  client,
		guard:   guard,
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
		events:  events,
		restart: idleRestart,
	}, nil
}

// WaitIdle blocks until the watched mailbox changes or timeoutSeconds elapses,
// and reports whether a change was seen. A zero or negative timeout waits
// indefinitely, which is what a caller that has nothing else to do should use.
//
// A change is a signal to re-sync, not the message itself: the caller fetches
// headers over the command connection, which is free because the monitoring
// connection never carries one.
//
// When the monitoring connection dies, the waiter is woken with CodeNetwork
// (or CodeCanceled when its handle or the session ended it) rather than left
// waiting for a change that can no longer be reported; the caller restarts
// IDLE or falls back to polling.
func (s *Session) WaitIdle(timeoutSeconds int, handle *CancelHandle) (bool, error) {
	s.mu.Lock()
	connection := s.idle
	exit := s.idleExit
	s.mu.Unlock()
	if connection == nil {
		if exit != nil {
			return false, exit
		}
		return false, newError(CodeInvalidArgument, "idle is not running")
	}
	// A change signalled before the connection ended is still a change: the
	// caller re-syncs, and the re-sync is what then finds the watch gone.
	select {
	case <-connection.events:
		return true, nil
	default:
	}

	var timeout <-chan time.Time
	if timeoutSeconds > 0 {
		timer := time.NewTimer(time.Duration(timeoutSeconds) * time.Second)
		defer timer.Stop()
		timeout = timer.C
	}
	ctx := context.Background()
	if handle != nil {
		ctx = handle.ctx
	}
	select {
	case <-connection.events:
		return true, nil
	case <-timeout:
		return false, nil
	case <-connection.stop:
		return false, newError(CodeCanceled, "idle stopped")
	case <-connection.done:
		if connection.exit != nil {
			return false, connection.exit
		}
		return false, newError(CodeCanceled, "idle stopped")
	case <-ctx.Done():
		return false, newError(CodeCanceled, "operation cancelled")
	}
}

// StopIdle ends the watch and releases the connection. It is idempotent and
// blocks until the connection is gone, so a caller that returns from StopIdle
// knows no further change will be reported.
func (s *Session) StopIdle() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idleExit = nil
	if s.idleStarting != nil {
		s.idleStarting()
	}
	if s.idle == nil {
		return nil
	}
	s.stopIdleLocked()
	return nil
}

// stopIdleLocked tears the watch down. The caller holds s.mu.
func (s *Session) stopIdleLocked() {
	connection := s.idle
	s.idle = nil
	close(connection.stop)
	// Cancelling before closing is what unblocks a read that is already waiting
	// on the socket: the guard fails it immediately, whereas client.Close alone
	// can leave the IDLE goroutine parked until the stall window expires.
	connection.cancel()
	if connection.guard != nil {
		connection.guard.releaseWatch()
	}
	_ = connection.client.Close()
	<-connection.done
}

// runIdle keeps one IDLE command running at a time, re-issuing it before the
// server or the path to it closes the silent connection (idleRestart).
//
// When the loop ends on its own — the connection dropped, or its handle or the
// session was cancelled — it releases the connection, records why, wakes every
// waiter and unregisters itself, so the next StartIdle can build a new watch.
func (s *Session) runIdle(connection *idleConnection) {
	exit := idleLoop(connection)
	if exit != nil {
		// No StopIdle is coming to release this connection, so it is released here.
		connection.cancel()
		_ = connection.client.Close()
	}
	connection.exit = exit
	// done is closed before mu is taken: stopIdleLocked holds mu while it waits
	// for done, and the opposite order would deadlock the two.
	close(connection.done)
	if exit == nil {
		return
	}
	s.mu.Lock()
	if s.idle == connection {
		s.idle = nil
		s.idleExit = exit
	}
	s.mu.Unlock()
}

// idleLoop runs the IDLE cycles and reports why they ended: nil when the owner
// stopped the watch, an error otherwise.
func idleLoop(connection *idleConnection) error {
	ended := func() error {
		select {
		case <-connection.stop:
			return nil // the owner is tearing the watch down; nothing failed
		default:
		}
		if connection.ctx.Err() != nil {
			return newError(CodeCanceled, "idle cancelled")
		}
		return newError(CodeNetwork, "idle connection lost")
	}
	for {
		connection.guard.setWindow(idleCommandStall)
		watch, err := connection.client.Idle()
		if err != nil {
			return ended()
		}
		// Silence is the normal state while IDLE waits; under the command window
		// a quiet mailbox tore the watch down every few minutes (measured on a
		// device: every ~6 minutes at 90s).
		connection.guard.setWindow(connection.restart + time.Minute)
		timer := time.NewTimer(connection.restart - idleJitter(connection.restart))
		select {
		case <-connection.stop:
			timer.Stop()
			_ = watch.Close()
			return nil
		case <-connection.ctx.Done():
			timer.Stop()
			_ = watch.Close()
			return ended()
		case <-connection.client.Closed():
			// The read loop has ended: the server or the network dropped the
			// connection. Waiting for the restart timer would leave the drop
			// unnoticed for minutes.
			timer.Stop()
			_ = watch.Close()
			return ended()
		case <-timer.C:
		}
		// Close sends DONE and ends this IDLE cycle; the loop re-issues it. That
		// alone is no change, and saying so cost a whole sync each time. Mail that
		// lands in between is announced by the server under the next IDLE, and
		// whoever waits here must ask where the mailbox stands every so often in
		// any case, since some servers announce late or not at all: the app's
		// foreground monitor, the one caller there is, does so every few seconds.
		// A read mark set elsewhere does not move that position; where the server
		// does not announce it either, the next sync finds it.
		connection.guard.setWindow(idleCommandStall)
		if err := watch.Close(); err != nil {
			return ended()
		}
	}
}

// idleJitter takes up to a quarter off the restart interval. A fixed one would
// have every device re-issuing IDLE at the same instant after a provider
// restarted.
func idleJitter(restart time.Duration) time.Duration {
	return time.Duration(time.Now().UnixNano() % int64(restart/4+1))
}

// ParseMIMEJSON parses raw RFC 822 bytes supplied by the caller. It is used by
// the prototype to prove the parser works from Swift without a live server.
func ParseMIMEJSON(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", newError(CodeInvalidArgument, "raw message is empty")
	}
	if len(raw) > maxFetchBytes {
		return "", newError(CodeTooLarge, "message exceeds the parse limit")
	}
	return parseToJSON(raw)
}

func parseToJSON(raw []byte) (string, error) {
	content, security := mail.OpenSecured(raw)
	parsed, err := mail.Parse(bytes.NewReader(content))
	if err != nil {
		// The parser's error can quote the line it stopped at: a subject, or the code in it. Only the kind leaves.
		return "", newError(CodeMalformed, "the message could not be parsed")
	}
	references := parsed.References
	if references == nil {
		references = []string{}
	}
	referencesJSON, _ := json.Marshal(references)
	result := ParsedMessage{
		Subject:        parsed.Subject,
		From:           addressList(parsed.From),
		ReplyTo:        addressList(parsed.ReplyTo),
		To:             addressList(parsed.To),
		Cc:             addressList(parsed.CC),
		Bcc:            addressList(parsed.BCC),
		MessageID:      parsed.MessageID,
		InReplyTo:      parsed.InReplyTo,
		ReferencesJSON: string(referencesJSON),
		Text:           parsed.Text,
		Snippet:        parsed.Snippet,
		CalendarICS:    parsed.Calendar,
	}
	if code, ok := mail.DetectOTP(parsed.Subject, parsed.Text, parsed.HTML); ok {
		result.OTPCode = code
		result.HasOTP = true
	}
	// An error names a part that could not be read past; the ones listed can be saved all the same.
	attachments, _ := mail.ListAttachments(bytes.NewReader(content))
	result.AttachmentNo = len(attachments)
	if data, encodeErr := json.Marshal(attachmentInfos(attachments)); encodeErr == nil {
		result.AttachmentsJSON = string(data)
	}
	if security.Encrypted == "" && mail.EncryptedWithPGP(parsed.Text, attachments) {
		security.Encrypted = mail.EncryptedPGP
	}
	if data, encodeErr := json.Marshal(security); encodeErr == nil {
		result.SecurityJSON = string(data)
	}
	// The page the reader shows. All that is looked for in a message, its codes, links and warnings, is looked for in the one the cleaner
	// made; a tracker's address is dropped from this one for good.
	page := mail.FoldEarlier(mail.DropTrackers(parsed.HTML), parsed.Subject)
	result.HTML, result.RemoteImagesHTML = page, mail.ReaderHTML(page, true)
	result.SignInLink = mail.DetectSignInLink(parsed.Subject, parsed.Text, parsed.HTML)
	result.PasswordLink = mail.DetectPasswordLink(parsed.Subject, parsed.Text, parsed.HTML)
	if codes := mail.CodesToHide(parsed.Subject, parsed.Text, parsed.HTML, result.OTPCode); len(codes) > 0 {
		if data, encodeErr := json.Marshal(codes); encodeErr == nil {
			result.MaskCodesJSON = string(data)
		}
	}
	if links := mail.LinksToHide(parsed.Subject, parsed.Text, parsed.HTML); len(links) > 0 {
		if data, encodeErr := json.Marshal(links); encodeErr == nil {
			result.MaskLinksJSON = string(data)
		}
	}
	if len(parsed.From) > 0 && parsed.From[0] != nil {
		if signals := mail.DetectPhishing(parsed.From[0].Name, parsed.From[0].Address, parsed.HTML); len(signals) > 0 {
			if data, encodeErr := json.Marshal(signals); encodeErr == nil {
				result.PhishingJSON = string(data)
			}
		}
	}
	unsubscribe := mail.UnsubscribeFromMessage(raw)
	result.UnsubscribeHTTPS, result.UnsubscribeMailto, result.UnsubscribeOneClick, result.UnsubscribeListID =
		unsubscribe.HTTPS, unsubscribe.Mailto, unsubscribe.OneClick, unsubscribe.ListID
	if data, encodeErr := json.Marshal(mail.ReceiptRequestFromMessage(raw)); encodeErr == nil {
		result.ReceiptRequestJSON = string(data)
	}
	result.Important = mail.IsImportant(raw)
	result.WaysJSON = waysJSON(parsed.Subject, parsed.From, parsed.Text, parsed.HTML, messageDate(raw), parsed.Marked)
	if data, encodeErr := json.Marshal(mail.ReportFromMessage(content, parsed.Text)); encodeErr == nil {
		result.ReportJSON = string(data)
	}
	if images, imageErr := mail.ReaderInlineImages(bytes.NewReader(content)); imageErr == nil {
		if data, encodeErr := json.Marshal(images); encodeErr == nil {
			result.InlineImagesJSON = string(data)
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// ListAttachmentsJSON reports attachment metadata for raw bytes as a JSON array
// of AttachmentInfo.
func ListAttachmentsJSON(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", newError(CodeInvalidArgument, "raw message is empty")
	}
	content, _ := mail.OpenSecured(raw)
	headers, err := mail.ListAttachments(bytes.NewReader(content))
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return "", newError(CodeProtocol, "truncated message")
		}
		// Not the parser's own words, which can quote a header line.
		return "", newError(CodeProtocol, "malformed message")
	}
	encoded, err := json.Marshal(attachmentInfos(headers))
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// DetectOTPIn finds a verification code without parsing headers, for the OTP
// extension's own content checks. An empty string means no code was found.
func DetectOTPIn(subject, text, html string) string {
	if code, ok := mail.DetectOTP(subject, text, html); ok {
		return code
	}
	return ""
}

// SignInLinkIn finds the link that confirms an address or signs in, in a message the parser did not read: the temporary mailboxes' comes
// from the gateway in pieces. from is the sender as the header has it. An empty string means there is none, or that the message pretends to
// be somebody else's: its link is not to be offered.
func SignInLinkIn(from, subject, text, html string) string {
	if pretends(from, html) {
		return ""
	}
	return mail.DetectSignInLink(subject, text, html)
}

// PasswordLinkIn is SignInLinkIn for the link that sets a new password (mail.DetectPasswordLink).
func PasswordLinkIn(from, subject, text, html string) string {
	if pretends(from, html) {
		return ""
	}
	return mail.DetectPasswordLink(subject, text, html)
}

// SenderPhishingJSON is what the sender alone gives away (mail.DetectPhishing without a body), as ParsedMessage.PhishingJSON: the list has
// it before the message has been fetched. from is the sender as the list shows it. Empty when there is nothing.
func SenderPhishingJSON(from string) string {
	name, address := senderParts(from)
	signals := mail.DetectPhishing(name, address, "")
	if len(signals) == 0 {
		return ""
	}
	encoded, err := json.Marshal(signals)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func pretends(from, html string) bool {
	name, address := senderParts(from)
	return slices.ContainsFunc(mail.DetectPhishing(name, address, html), func(signal mail.PhishingSignal) bool {
		return signal.Level == mail.PhishingLevelDanger
	})
}

// senderParts takes a sender apart into the name and the address.
func senderParts(from string) (string, string) {
	name, address := "", strings.TrimSpace(from)
	if sender, err := netmail.ParseAddress(from); err == nil {
		name, address = sender.Name, sender.Address
	} else if at := strings.LastIndexByte(from, '<'); at >= 0 {
		// An address in the name without quotes is no valid header, and the usual way to pretend.
		name, address = strings.Trim(strings.TrimSpace(from[:at]), `"`), strings.TrimSuffix(strings.TrimSpace(from[at+1:]), ">")
	}
	return name, address
}

// DetectWaysIn reads a message that was cached before its journeys and parcels were looked for, as a JSON array of mail.Way. from is the
// sender as the header has it, and receivedMs when the message came: its Date header is not kept.
func DetectWaysIn(subject, from, text, html string, receivedMs int64) string {
	sender, _ := netmail.ParseAddressList(from)
	return waysJSON(subject, sender, text, html, time.UnixMilli(receivedMs).In(deviceZone()), nil)
}

// deviceOffset is how far the device's clock is from UTC. Go does not know it on iOS, where its local zone is UTC.
var deviceOffset atomic.Int64

// SetDeviceOffset tells the device's own distance from UTC, in seconds: "arriving tomorrow" is read from the reader's day where the mail
// does not say in which zone it was written.
func SetDeviceOffset(seconds int) {
	if seconds >= -18*3600 && seconds <= 18*3600 {
		deviceOffset.Store(int64(seconds))
	}
}

func deviceZone() *time.Location { return time.FixedZone("", int(deviceOffset.Load())) }

func waysJSON(subject string, from []*netmail.Address, text, html string, sent time.Time, marked []map[string]any) string {
	address := ""
	if len(from) > 0 && from[0] != nil {
		address = from[0].Address
	}
	ways := mail.DetectWays(subject, address, text, html, sent, marked)
	if len(ways) == 0 {
		return "[]"
	}
	encoded, err := json.Marshal(ways)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// messageDate is the Date header, in the zone it was written in, or in the device's where that is UTC, which most senders' machines write
// wherever they stand; zero without one.
func messageDate(raw []byte) time.Time {
	message, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return time.Time{}
	}
	date, err := message.Header.Date()
	if err != nil {
		return time.Time{}
	}
	if _, offset := date.Zone(); offset == 0 {
		return date.In(deviceZone())
	}
	return date
}

// OTPScanText is the text the Apple OTP pipeline extracts from: its extractor
// reads plain text only, and an HTML-only message's raw markup or glued
// fallback text yields no code or the wrong one.
func OTPScanText(subject, text, html string) string {
	return mail.OTPScanText(subject, text, html)
}

// DecodeHeaderText decodes the RFC 2047 encoded words in header text, for
// senders a client cached before quoted ones were decoded.
func DecodeHeaderText(text string) string { return mail.DecodeHeaderText(text) }

func (s *Session) usable() error {
	if s.closed || s.client == nil {
		return newError(CodeCanceled, "session is closed")
	}
	// An interrupted command leaves the IMAP conversation at an unknown point,
	// and the guard fails every later read on purpose. Saying so is better than
	// letting each further command fail with a misleading timeout.
	if s.guard != nil && s.guard.cancelled.Load() {
		return newError(CodeNetwork, "the connection was interrupted; reconnect")
	}
	return nil
}

// operationContext derives the per-call context and arms the socket watcher
// with it, so an interruption actually stops the in-flight command instead of
// merely relabelling its error afterwards. The returned function must be
// deferred: it disarms the watcher.
//
// Every command derives from the session's lifetime, so Close interrupts it;
// from the command timeout, so a server that never answers cannot hold it
// longer; and from the handle when the method takes one.
func (s *Session) operationContext(handle *CancelHandle) (context.Context, context.CancelFunc) {
	return s.operationContextFor(handle, 0)
}

// operationContextFor is operationContext for a command that may take so much longer than others.
func (s *Session) operationContextFor(handle *CancelHandle, longer time.Duration) (context.Context, context.CancelFunc) {
	base := s.lifetime
	if base == nil {
		base = context.Background()
	}
	timeout := s.timeout
	if timeout <= 0 {
		timeout = commandTimeout
	}
	ctx, cancel := context.WithTimeout(base, timeout+longer)
	stopHandle := func() bool { return false }
	if handle != nil {
		stopHandle = context.AfterFunc(handle.ctx, cancel)
	}
	if s.guard != nil {
		s.guard.watch(ctx)
	}
	return ctx, func() {
		// Disarm before cancelling: cancel() can start the AfterFunc callback in
		// its own goroutine, and a stop() that loses that race leaves the forced
		// deadline armed. The next write (Close's closeNotify) would then fail
		// with an i/o timeout instead of closing the connection cleanly.
		if s.guard != nil {
			s.guard.releaseWatch()
		}
		stopHandle()
		cancel()
	}
}

// addressList renders the address headers the way the native list shows them.
// mail.Address.String quotes a display name unconditionally, which would put
// visible quotes around every sender in the app; the name is only quoted here
// when it actually contains a character that requires it.
func addressList(addresses []*mailAddress) string {
	parts := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if address == nil {
			continue
		}
		switch {
		case address.Name == "":
			parts = append(parts, address.Address)
		case strings.ContainsAny(address.Name, `!"(),:;<>@[\]`):
			parts = append(parts, fmt.Sprintf("%q <%s>", address.Name, address.Address))
		default:
			parts = append(parts, fmt.Sprintf("%s <%s>", address.Name, address.Address))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ")
}

// applySenderAuth records the receiving provider's verdict on the sender: the verified domain for the reader's
// badge, or a failed DMARC check as one more phishing signal.
func applySenderAuth(parsed *ParsedMessage, auth mail.SenderAuth) {
	parsed.VerifiedDomain = auth.VerifiedDomain
	if !auth.DMARCFailed {
		return
	}
	var signals []mail.PhishingSignal
	if parsed.PhishingJSON != "" {
		if err := json.Unmarshal([]byte(parsed.PhishingJSON), &signals); err != nil {
			return
		}
	}
	signals = append(signals, mail.PhishingSignal{Kind: mail.PhishingSenderUnverified, Level: mail.PhishingLevelCaution,
		Actual: auth.FromDomain})
	if data, err := json.Marshal(signals); err == nil {
		parsed.PhishingJSON = string(data)
	}
}
