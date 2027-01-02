//go:build sqlite_fts5

package imap

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// scriptedSession is the memory server's session with answers a test chooses. A nil
// hook leaves the command alone; an error a hook returns is sent as the refusal.
type scriptedSession struct {
	*imapmemserver.UserSession
	user   *imapmemserver.User
	script *script
	// readOnly is whether the mailbox opened last was opened to read only.
	readOnly bool
}

type script struct {
	selecting func(mailbox string) error
	status    func(mailbox string) error
	fetch     func(uids goimap.UIDSet, options *goimap.FetchOptions) error
	search    func(criteria *goimap.SearchCriteria) error
	appending func(mailbox string, readOnly bool) error
	// noCopyUID keeps back where a copied message landed.
	noCopyUID bool
}

func withScript(s *script) harnessOption {
	return func(cfg *harnessConfig) {
		cfg.session = func(user *imapmemserver.User) imapserver.Session {
			return &scriptedSession{user: user, script: s}
		}
	}
}

func (s *scriptedSession) Login(username, password string) error {
	if err := s.user.Login(username, password); err != nil {
		return err
	}
	s.UserSession = imapmemserver.NewUserSession(s.user)
	return nil
}

func (s *scriptedSession) Select(name string, options *goimap.SelectOptions) (*goimap.SelectData, error) {
	if s.script.selecting != nil {
		if err := s.script.selecting(name); err != nil {
			return nil, err
		}
	}
	s.readOnly = options != nil && options.ReadOnly
	return s.UserSession.Select(name, options)
}

func (s *scriptedSession) Append(name string, message goimap.LiteralReader, options *goimap.AppendOptions) (*goimap.AppendData, error) {
	if s.script.appending != nil {
		if err := s.script.appending(name, s.readOnly); err != nil {
			return nil, err
		}
	}
	return s.UserSession.Append(name, message, options)
}

func (s *scriptedSession) Status(name string, options *goimap.StatusOptions) (*goimap.StatusData, error) {
	if s.script.status != nil {
		if err := s.script.status(name); err != nil {
			return nil, err
		}
	}
	return s.UserSession.Status(name, options)
}

func (s *scriptedSession) Fetch(w *imapserver.FetchWriter, numSet goimap.NumSet, options *goimap.FetchOptions) error {
	if uids, ok := numSet.(goimap.UIDSet); ok && s.script.fetch != nil {
		if err := s.script.fetch(uids, options); err != nil {
			return err
		}
	}
	return s.UserSession.Fetch(w, numSet, options)
}

func (s *scriptedSession) Search(kind imapserver.NumKind, criteria *goimap.SearchCriteria, options *goimap.SearchOptions) (*goimap.SearchData, error) {
	if s.script.search != nil {
		if err := s.script.search(criteria); err != nil {
			return nil, err
		}
	}
	return s.UserSession.Search(kind, criteria, options)
}

func (s *scriptedSession) Copy(numSet goimap.NumSet, dest string) (*goimap.CopyData, error) {
	data, err := s.UserSession.Copy(numSet, dest)
	if s.script.noCopyUID && err == nil {
		return nil, nil
	}
	return data, err
}

func refusal(text string) error {
	return &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: text}
}

// filterResponses puts a line filter between the harness's server and its client, for
// answers the memory server cannot be made to give. Each connection gets its own
// filter. A filter returns the line to pass on, empty to drop it, or false to cut the
// connection there.
func filterResponses(h *harness, newFilter func() func(line string) (string, bool)) {
	dial := h.supervisor.dial
	h.supervisor.dial = func(ctx context.Context, account domain.Account) (net.Conn, error) {
		server, err := dial(ctx, account)
		if err != nil {
			return nil, err
		}
		client, relay := net.Pipe()
		go func() { _, _ = io.Copy(server, relay); _ = server.Close() }()
		go func() {
			defer func() { _ = server.Close(); _ = relay.Close() }()
			filter := newFilter()
			reader := bufio.NewReader(server)
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				out, ok := filter(line)
				if !ok {
					return
				}
				if out == "" {
					continue
				}
				if _, err := io.WriteString(relay, out); err != nil {
					return
				}
			}
		}()
		return client, nil
	}
}

// syncOnce runs one pass over a mailbox on a connection of its own, the way the loop
// does after a reconnect.
func syncOnce(t *testing.T, h *harness, name string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client := h.connect(t, ctx)
	defer func() { _ = client.Close() }()
	if _, err := h.supervisor.refreshMailboxCatalog(ctx, &runtime{account: h.account}, client); err != nil {
		t.Fatalf("refresh mailbox catalog: %v", err)
	}
	return h.supervisor.syncMailbox(ctx, client, storedMailbox(t, h, name), false)
}

func storedMailbox(t *testing.T, h *harness, name string) domain.Mailbox {
	t.Helper()
	for _, mailbox := range mailboxes(t, h) {
		if mailbox.RemoteName == name {
			return mailbox
		}
	}
	t.Fatalf("mailbox %q is not stored", name)
	return domain.Mailbox{}
}

func hasMailbox(t *testing.T, h *harness, name string) bool {
	t.Helper()
	for _, mailbox := range mailboxes(t, h) {
		if mailbox.RemoteName == name {
			return true
		}
	}
	return false
}

// listedSubjects returns the subjects a folder view shows, newest first.
func listedSubjects(t *testing.T, h *harness, name string) []string {
	t.Helper()
	id := storedMailbox(t, h, name).ID
	page, err := h.repo.ListMessages(context.Background(), ports.MessageFilter{AccountID: &h.account.ID, MailboxID: &id, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	subjects := make([]string, len(page.Items))
	for index, item := range page.Items {
		subjects[index] = item.Subject
	}
	return subjects
}

func appendDated(t *testing.T, h *harness, mailbox, subject string, at time.Time) {
	t.Helper()
	if _, err := h.user.Append(mailbox, literal{strings.NewReader(rawMessage(subject))}, &goimap.AppendOptions{Time: at}); err != nil {
		t.Fatalf("append %s: %v", subject, err)
	}
}
