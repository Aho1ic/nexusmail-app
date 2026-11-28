package lmtp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"

	gosmtp "github.com/emersion/go-smtp"
)

// Server implements an LMTP receiver using go-smtp.
type Server struct {
	addr       string
	pipe       *tempmail.InboundPipe
	smtpServer *gosmtp.Server
	listener   net.Listener
	mu         sync.Mutex
	closed     bool
}

// New builds a receiver that answers for recipients and stores messages through
// pipe, so RCPT and DATA apply the pipeline's own rules — catch-all included —
// rather than a second copy of them.
//
// go-smtp's MaxMessageBytes is deliberately left unset. In LMTP mode its limited
// reader refuses to hand over the rest of an oversize body, and the server's own
// drain after LMTPData then stops at the limit too, so the remainder of the message
// is parsed as commands and the session desynchronises. LMTPData enforces the
// pipeline's bound itself and leaves the drain unlimited.
func New(addr string, pipe *tempmail.InboundPipe) *Server {
	s := &Server{
		addr: addr,
		pipe: pipe,
	}
	backend := &backend{server: s}
	smtpSrv := gosmtp.NewServer(backend)
	smtpSrv.LMTP = true
	smtpSrv.Domain = "nexusmail-lmtp"
	smtpSrv.ReadTimeout = 30 * time.Second
	smtpSrv.WriteTimeout = 30 * time.Second
	s.smtpServer = smtpSrv
	return s
}

func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.addr == "" {
		return nil
	}

	network := "tcp"
	addr := s.addr
	if strings.HasPrefix(s.addr, "unix:") {
		network = "unix"
		addr = strings.TrimPrefix(s.addr, "unix:")
		_ = os.Remove(addr)
	} else if !strings.HasPrefix(addr, "127.") && !strings.HasPrefix(addr, "::1") && !strings.HasPrefix(addr, "localhost") {
		slog.Warn("LMTP server listening on non-loopback address without authentication", "addr", addr)
	}

	ln, err := net.Listen(network, addr)
	if err != nil {
		return fmt.Errorf("lmtp listen: %w", err)
	}
	s.listener = ln

	go func() {
		if err := s.smtpServer.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Error("lmtp serve error", "err", err)
		}
	}()
	return nil
}

func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.smtpServer != nil {
		return s.smtpServer.Close()
	}
	return nil
}

type backend struct {
	server *Server
}

func (b *backend) NewSession(c *gosmtp.Conn) (gosmtp.Session, error) {
	return &session{server: b.server}, nil
}

type session struct {
	server *Server
	from   string
	to     []string
}

func (sess *session) Mail(from string, opts *gosmtp.MailOptions) error {
	sess.from = from
	sess.to = nil
	return nil
}

var (
	errRecipientUnknown = &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 1, 1}, Message: "Recipient unknown"}
	errMessageTooLarge  = &gosmtp.SMTPError{Code: 552, EnhancedCode: gosmtp.EnhancedCode{5, 3, 4}, Message: "Message exceeds the size limit"}
	errRateLimited      = &gosmtp.SMTPError{Code: 451, EnhancedCode: gosmtp.EnhancedCode{4, 7, 1}, Message: "Too much mail for this domain, try again later"}
	errTemporary        = &gosmtp.SMTPError{Code: 451, EnhancedCode: gosmtp.EnhancedCode{4, 3, 0}, Message: "Temporary failure, try again later"}
)

func (sess *session) Rcpt(to string, opts *gosmtp.RcptOptions) error {
	cleaned := strings.TrimSpace(strings.ToLower(to))
	cleaned = strings.Trim(cleaned, "<>")

	// Refused here only if the pipeline would refuse it: a live mailbox or an
	// enabled catch-all domain is a recipient it takes.
	deliverable, err := sess.server.pipe.Deliverable(context.Background(), cleaned, time.Now().UnixMilli())
	if err != nil {
		return &gosmtp.SMTPError{Code: 451, EnhancedCode: gosmtp.EnhancedCode{4, 3, 0}, Message: "Temporary lookup failure"}
	}
	if !deliverable {
		return errRecipientUnknown
	}

	sess.to = append(sess.to, cleaned)
	return nil
}

func (sess *session) Data(r io.Reader) error {
	// Not used in LMTP mode when LMTPData is implemented
	return nil
}

// LMTPData stores the message and answers for each recipient. An error it returns
// becomes the answer for every recipient that has not been given one.
func (sess *session) LMTPData(r io.Reader, status gosmtp.StatusCollector) error {
	// Read one byte past the pipeline's bound so an oversize message is known to be
	// one without buffering it; go-smtp drains whatever is left once this returns.
	limit := sess.server.pipe.MaxInboundBytes()
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return errTemporary
	}
	if int64(len(body)) > limit {
		return errMessageTooLarge
	}

	env := tempmail.InboundEnvelope{
		From:    sess.from,
		To:      sess.to,
		Ingress: "lmtp",
	}

	results, err := sess.server.pipe.Accept(context.Background(), env, bytes.NewReader(body))
	if err != nil {
		return acceptError(err)
	}

	resMap := make(map[string]ports.TempIngestResult)
	for _, res := range results {
		resMap[res.Recipient] = res
	}

	for _, rcpt := range sess.to {
		res, ok := resMap[rcpt]
		switch {
		case !ok:
			// Accepted at RCPT, gone by the end of DATA: the mailbox expired or was
			// deleted in between and the pipeline stored nothing for it. Answering
			// 250 here told the sender mail was delivered that exists nowhere.
			status.SetStatus(rcpt, errRecipientUnknown)
		case res.Status == "delivered" || res.Status == "duplicate":
			status.SetStatus(rcpt, nil) // 250 OK
		case res.Status == "expired":
			status.SetStatus(rcpt, &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 1, 1}, Message: "Mailbox expired"})
		default:
			status.SetStatus(rcpt, &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 1, 1}, Message: "Recipient rejected"})
		}
	}
	return nil
}

// acceptError maps a pipeline refusal to the reply a sending MTA acts on correctly:
// permanent for what retrying cannot change, temporary for what it can. The error
// text is not echoed; it is internal, and the peer only needs the class.
func acceptError(err error) error {
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return errRecipientUnknown
	case errors.Is(err, ports.ErrTooLarge):
		return errMessageTooLarge
	case errors.Is(err, ports.ErrExhausted):
		return errRateLimited
	case errors.Is(err, ports.ErrInvalidInput):
		return &gosmtp.SMTPError{Code: 554, EnhancedCode: gosmtp.EnhancedCode{5, 6, 0}, Message: "Message refused"}
	default:
		slog.Warn("lmtp delivery failed", "err", err)
		return errTemporary
	}
}

func (sess *session) Reset() {
	sess.from = ""
	sess.to = nil
}

func (sess *session) Logout() error {
	return nil
}

func (sess *session) AuthPlain(username, password string) error {
	return nil
}
