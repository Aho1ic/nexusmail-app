package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// moveServer is a server without MOVE whose moves break off: the command named in breaksAt is answered with an error, or
// with hangsUp the connection ends there.
type moveServer struct {
	backend  *imapmemserver.Server
	user     *imapmemserver.User
	declared []*goimap.ListData
	breaksAt atomic.Value
	hangsUp  bool
	current  atomic.Pointer[net.Conn]
	dial     func() *Session
}

type brokenMoveSession struct {
	roleStubSession
	server *moveServer
}

func (s *moveServer) breaks(command string) bool {
	if s.breaksAt.Load() != command {
		return false
	}
	if s.hangsUp {
		_ = (*s.current.Load()).Close()
	}
	return true
}

func (s *brokenMoveSession) Copy(set goimap.NumSet, destination string) (*goimap.CopyData, error) {
	if s.server.breaks("COPY") {
		return nil, refusal("[LIMIT] system busy, try that later")
	}
	return s.Session.Copy(set, destination)
}

func (s *brokenMoveSession) Store(w *imapserver.FetchWriter, set goimap.NumSet, flags *goimap.StoreFlags, options *goimap.StoreOptions) error {
	if s.server.breaks("STORE") {
		return refusal("try that later")
	}
	return s.Session.Store(w, set, flags, options)
}

func (s *brokenMoveSession) Expunge(w *imapserver.ExpungeWriter, uids *goimap.UIDSet) error {
	if s.server.breaks("EXPUNGE") {
		return refusal("try that later")
	}
	return s.Session.Expunge(w, uids)
}

var allMailBox = &goimap.ListData{Mailbox: "Everything", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrAll}}

func newMoveServer(t *testing.T, hangsUp bool, caps ...goimap.Cap) *moveServer {
	t.Helper()
	t.Cleanup(func() { clear(openMoves.to); clear(openMoves.unlooked) })
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	server := &moveServer{
		backend: imapmemserver.New(), user: imapmemserver.NewUser("user", "secret"), hangsUp: hangsUp,
		declared: []*goimap.ListData{{Mailbox: "INBOX", Delim: '/'}, trashBox, junkBox, allMailBox},
	}
	server.breaksAt.Store("")
	for _, box := range server.declared {
		_ = server.user.Create(box.Mailbox, nil)
	}
	server.backend.AddUser(server.user)
	declared := goimap.CapSet{goimap.CapIMAP4rev1: {}}
	for _, one := range caps {
		declared[one] = struct{}{}
	}
	server.dial = server.dialer(t, cert, declared)
	return server
}

func (s *moveServer) dialer(t *testing.T, cert tls.Certificate, caps goimap.CapSet) func() *Session {
	dial := serveScripted(t, cert, caps, func() imapserver.Session {
		return &brokenMoveSession{roleStubSession: roleStubSession{Session: s.backend.NewSession(), declared: s.declared}, server: s}
	})
	return func() *Session {
		session := dial()
		conn := net.Conn(session.guard)
		s.current.Store(&conn)
		return session
	}
}

func (s *moveServer) deliver(t *testing.T, mailbox, id, subject string, at time.Time) {
	t.Helper()
	raw := fmt.Sprintf("Subject: %s\r\nMessage-ID: <%s@example.test>\r\n\r\nbody\r\n", subject, id)
	if _, err := s.user.Append(mailbox, bytes.NewReader([]byte(raw)), &goimap.AppendOptions{Time: at}); err != nil {
		t.Fatal(err)
	}
}

func (s *moveServer) deliverThree(t *testing.T) {
	t.Helper()
	for n := 1; n <= 3; n++ {
		s.deliver(t, "INBOX", fmt.Sprint(n), fmt.Sprintf("message %d", n), time.Date(2026, 12, 1, 10, n, 0, 0, time.UTC))
	}
}

func wantSubjects(t *testing.T, session *Session, mailbox string, want ...string) {
	t.Helper()
	listed, err := session.ListMessagesJSON(mailbox, 100)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(listed), &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		got[row.Subject]++
	}
	ok := len(got) == len(want)
	for _, subject := range want {
		ok = ok && got[subject] == 1
	}
	if !ok {
		t.Errorf("%s holds %v, want each of %q once", mailbox, got, want)
	}
}

// A move without MOVE that breaks off after its COPY leaves the message in both mailboxes. Tried again, it used to be
// copied once more, and the archive had it twice.
func TestAMoveThatBrokeOffIsNotCopiedTwice(t *testing.T) {
	for _, hangsUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("hangs up %v", hangsUp), func(t *testing.T) {
			server := newMoveServer(t, hangsUp, goimap.CapUIDPlus)
			server.deliverThree(t)
			session := server.dial()
			server.breaksAt.Store("STORE")
			if err := session.DeleteMessages("INBOX", actionValidity(t, session), "[1,2]", nil); err == nil {
				t.Fatal("a move that broke off looked successful")
			}
			server.breaksAt.Store("")
			session = server.dial()
			if err := session.DeleteMessages("INBOX", actionValidity(t, session), "[1,2,3]", nil); err != nil {
				t.Fatal(err)
			}
			wantSubjects(t, session, "INBOX")
			wantSubjects(t, session, "Bin", "message 1", "message 2", "message 3")
		})
	}
}

// An arrival rule is tried again until it is done, also by the next launch of the app, which knows nothing of the copy
// the last one had made before the system ended it.
func TestAMoveCutOffByTheEndOfTheAppIsNotCopiedTwice(t *testing.T) {
	for _, caps := range [][]goimap.Cap{nil, {goimap.CapUIDPlus}} {
		server := newMoveServer(t, true, caps...)
		server.deliverThree(t)
		session := server.dial()
		server.breaksAt.Store("STORE")
		if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err == nil {
			t.Fatal("a move that broke off looked successful")
		}
		server.breaksAt.Store("")
		clear(openMoves.to)
		session = server.dial()
		wantSubjects(t, session, "Bin", "message 1")
		if err := session.DeleteMessages("INBOX", actionValidity(t, session), "[1,2]", nil); err != nil {
			t.Fatal(err)
		}
		wantSubjects(t, session, "INBOX", "message 3")
		wantSubjects(t, session, "Bin", "message 1", "message 2")
	}
}

// The look for such a copy is only a precaution. It read the newest mail of the destination too, and one message there that
// the client cannot read ended the connection each time: nothing could be deleted one by one any more.
func TestAFirstLookDoesNotKeepMailFromBeingMoved(t *testing.T) {
	unreadable := time.Date(1999, 1, 3, 10, 0, 0, 0, time.UTC)
	for _, uids := range []string{"[1]", "[1,2,3]"} {
		for _, tc := range []struct {
			name, id string
			failures int
		}{
			{"an unreadable mail in the trash", "other", 0},
			// The search names this one, and it is read: once.
			{"one with the same Message-ID", "1", 1},
		} {
			t.Run(tc.name+" "+uids, func(t *testing.T) {
				server := newMoveServer(t, true, goimap.CapUIDPlus)
				server.deliverThree(t)
				server.deliver(t, "Bin", tc.id, "from 1999", unreadable)
				for range tc.failures {
					session := server.dial()
					if err := session.DeleteMessages("INBOX", actionValidity(t, session), uids, nil); err == nil {
						t.Fatal("the unreadable mail was not read: the test shows nothing")
					}
				}
				session := server.dial()
				if err := session.DeleteMessages("INBOX", actionValidity(t, session), uids, nil); err != nil {
					t.Fatal(err)
				}
				deleted := 1 + strings.Count(uids, ",")
				if inbox, err := session.client.Select("INBOX", nil).Wait(); err != nil || inbox.NumMessages != uint32(3-deleted) {
					t.Errorf("INBOX: %v %v", inbox, err)
				}
				if trash, err := session.client.Select("Bin", nil).Wait(); err != nil || trash.NumMessages != uint32(1+deleted) {
					t.Errorf("Bin: %v %v", trash, err)
				}
			})
		}
	}
}

// A copy that is marked deleted itself goes with the next EXPUNGE: the message is copied all the same.
func TestACopyMarkedDeletedHoldsNothing(t *testing.T) {
	server := newMoveServer(t, true, goimap.CapUIDPlus)
	server.deliverThree(t)
	server.deliver(t, "Bin", "1", "message 1", time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC))
	session := server.dial()
	if _, err := session.client.Select("Bin", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := markDeleted(session.client, goimap.StoreFlagsAdd, goimap.UIDSetNum(1)); err != nil {
		t.Fatal(err)
	}
	session = server.dial()
	if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err != nil {
		t.Fatal(err)
	}
	wantSubjects(t, session, "INBOX", "message 2", "message 3")
	if _, err := session.client.Select("Bin", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := session.client.Expunge().Close(); err != nil {
		t.Fatal(err)
	}
	wantSubjects(t, session, "Bin", "message 1")
}

// Without UIDPLUS a move is refused while other mail is marked deleted. One that broke off before its EXPUNGE left such
// a mark itself: the message came back to the list, and from then on every archive, delete and move in that mailbox was
// refused, its own second try among them.
func TestAMoveThatBrokeOffDoesNotBlockTheMailbox(t *testing.T) {
	for _, tc := range []struct {
		name      string
		restarted bool
		then      func(session *Session, validity int64) error
		inbox     []string
		trash     []string
	}{
		{"tried again", false, func(s *Session, v int64) error { return s.DeleteMessage("INBOX", v, 1, nil) },
			[]string{"message 2", "message 3"}, []string{"message 1"}},
		{"tried again after a restart", true, func(s *Session, v int64) error { return s.DeleteMessage("INBOX", v, 1, nil) },
			[]string{"message 2", "message 3"}, []string{"message 1"}},
		{"another message", false, func(s *Session, v int64) error { return s.DeleteMessage("INBOX", v, 2, nil) },
			[]string{"message 3"}, []string{"message 1", "message 2"}},
		{"another message to another mailbox after a restart", true, func(s *Session, v int64) error { return s.MoveToJunk("INBOX", v, 3, nil) },
			[]string{"message 2"}, []string{"message 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newMoveServer(t, true)
			server.deliverThree(t)
			session := server.dial()
			server.breaksAt.Store("EXPUNGE")
			if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err == nil {
				t.Fatal("a move that broke off looked successful")
			}
			server.breaksAt.Store("")
			if tc.restarted {
				clear(openMoves.to)
			}
			session = server.dial()
			if !hasFlag(t, session, 1, goimap.FlagDeleted) {
				t.Fatal("the message is not marked deleted: the test shows nothing")
			}
			if err := tc.then(session, actionValidity(t, session)); err != nil {
				t.Fatal(err)
			}
			wantSubjects(t, session, "INBOX", tc.inbox...)
			wantSubjects(t, session, "Bin", tc.trash...)
		})
	}
}

// A page of mail deleted at once breaks off as a whole, and the app may be started again before the next delete.
func TestAPageThatBrokeOffDoesNotBlockTheMailbox(t *testing.T) {
	const page = 40
	for _, restarted := range []bool{false, true} {
		server := newMoveServer(t, true)
		var uids, deleted []string
		for n := 1; n <= page+2; n++ {
			subject := fmt.Sprintf("message %d", n)
			server.deliver(t, "INBOX", fmt.Sprint(n), subject, time.Date(2026, 12, 1, 10, n, 0, 0, time.UTC))
			if n <= page {
				uids, deleted = append(uids, fmt.Sprint(n)), append(deleted, subject)
			}
		}
		session := server.dial()
		server.breaksAt.Store("EXPUNGE")
		if err := session.DeleteMessages("INBOX", actionValidity(t, session), "["+strings.Join(uids, ",")+"]", nil); err == nil {
			t.Fatal("a move that broke off looked successful")
		}
		server.breaksAt.Store("")
		if restarted {
			clear(openMoves.to)
		}
		session = server.dial()
		if err := session.MoveToJunk("INBOX", actionValidity(t, session), page+1, nil); err != nil {
			t.Fatal(err)
		}
		wantSubjects(t, session, "INBOX", fmt.Sprintf("message %d", page+2))
		wantSubjects(t, session, "Bin", deleted...)
		wantSubjects(t, session, "Spam", fmt.Sprintf("message %d", page+1))
	}
}

// As long as the server answers, a move that fails takes its mark back, and the message is as it was.
func TestAMoveThatFailsLeavesNoMark(t *testing.T) {
	for _, caps := range [][]goimap.Cap{nil, {goimap.CapUIDPlus}} {
		server := newMoveServer(t, false, caps...)
		server.deliverThree(t)
		session := server.dial()
		server.breaksAt.Store("EXPUNGE")
		if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err == nil {
			t.Fatal("a move that failed looked successful")
		}
		if hasFlag(t, session, 1, goimap.FlagDeleted) {
			t.Errorf("%v: the message is still marked deleted", caps)
		}
	}
}

// A message of our own that is marked deleted and has no copy, since it was taken out of the trash again, loses the mark
// and nothing else.
func TestAMarkWithoutACopyIsTakenBack(t *testing.T) {
	server := newMoveServer(t, true)
	server.deliverThree(t)
	session := server.dial()
	server.breaksAt.Store("EXPUNGE")
	if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err == nil {
		t.Fatal("a move that broke off looked successful")
	}
	server.breaksAt.Store("")
	_ = server.user.Delete("Bin")
	_ = server.user.Create("Bin", nil)
	session = server.dial()
	if err := session.DeleteMessage("INBOX", actionValidity(t, session), 2, nil); err != nil {
		t.Fatal(err)
	}
	wantSubjects(t, session, "INBOX", "message 1", "message 3")
	wantSubjects(t, session, "Bin", "message 2")
	if hasFlag(t, session, 1, goimap.FlagDeleted) {
		t.Error("the message is still marked deleted")
	}
}

// Scanners and scheduled scripts give every mail the same Message-ID. Last week's in the trash was taken for a copy of
// the one whose COPY had not been made, and that one was erased.
func TestAnotherMailWithTheSameMessageIDIsNoCopy(t *testing.T) {
	for _, breaksAt := range []string{"COPY", "EXPUNGE"} {
		for _, caps := range [][]goimap.Cap{nil, {goimap.CapUIDPlus}} {
			t.Run(fmt.Sprint(breaksAt, caps), func(t *testing.T) {
				server := newMoveServer(t, true, caps...)
				server.deliver(t, "Bin", "scan", "last week", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
				server.deliver(t, "INBOX", "scan", "today 001", time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC))
				session := server.dial()
				server.breaksAt.Store(breaksAt)
				if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err == nil {
					t.Fatal("a move that broke off looked successful")
				}
				server.breaksAt.Store("")
				session = server.dial()
				if err := session.DeleteMessage("INBOX", actionValidity(t, session), 1, nil); err != nil {
					t.Fatal(err)
				}
				wantSubjects(t, session, "INBOX")
				wantSubjects(t, session, "Bin", "last week", "today 001")
			})
		}
	}
}

// All mail shows every message there is. One found there has not been moved anywhere.
func TestAMessageSeenInAllMailIsNoCopy(t *testing.T) {
	server := newMoveServer(t, true)
	server.deliverThree(t)
	server.deliver(t, allMailBox.Mailbox, "2", "message 2", time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC))
	session := server.dial()
	validity := actionValidity(t, session)
	if err := session.client.Store(goimap.UIDSetNum(2), &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.DeleteMessage("INBOX", validity, 1, nil); err == nil {
		t.Error("a delete that erases what another client marked looked successful")
	}
	wantSubjects(t, session, "INBOX", "message 1", "message 2", "message 3")
}
