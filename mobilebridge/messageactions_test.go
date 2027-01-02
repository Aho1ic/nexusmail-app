package mobilebridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// roleStubSession declares the given mailboxes in LIST, with the special-use attributes a provider would send, on top
// of a memory backend that holds the same mailboxes.
type roleStubSession struct {
	imapserver.Session
	declared []*goimap.ListData
	// noHeaderSearch answers every SEARCH HEADER with nothing, as some providers do.
	noHeaderSearch bool
}

func (s *roleStubSession) Search(kind imapserver.NumKind, criteria *goimap.SearchCriteria, options *goimap.SearchOptions) (*goimap.SearchData, error) {
	if s.noHeaderSearch && len(criteria.Header) > 0 {
		return &goimap.SearchData{All: goimap.UIDSet{}}, nil
	}
	return s.Session.Search(kind, criteria, options)
}

func (s *roleStubSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *goimap.ListOptions) error {
	if len(s.declared) == 0 {
		return s.Session.List(w, ref, patterns, options)
	}
	for _, box := range s.declared {
		if err := w.WriteList(box); err != nil {
			return err
		}
	}
	return nil
}

func (s *roleStubSession) Move(w *imapserver.MoveWriter, set goimap.NumSet, dest string) error {
	return s.Session.(imapserver.SessionMove).Move(w, set, dest)
}

// roleSession serves INBOX with two messages plus `boxes` (created in the backend and declared in LIST).
func roleSession(t *testing.T, move, uidplus bool, boxes ...*goimap.ListData) *Session {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	declared := []*goimap.ListData{{Mailbox: "INBOX", Delim: '/'}}
	for _, box := range boxes {
		_ = user.Create(box.Mailbox, nil)
		declared = append(declared, box)
	}
	for i := 0; i < 2; i++ {
		if err := seedMessage(user); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(user)
	caps := goimap.CapSet{goimap.CapIMAP4rev1: {}}
	if move {
		caps[goimap.CapMove] = struct{}{}
	}
	if uidplus {
		caps[goimap.CapUIDPlus] = struct{}{}
	}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &roleStubSession{Session: backend.NewSession(), declared: declared}, nil, nil
		},
		Caps: caps, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	session, err := Dial(&ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit"}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func mailboxUIDs(t *testing.T, session *Session, mailbox string) []int64 {
	t.Helper()
	data, err := session.ListMessagesJSON(mailbox, 10)
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		t.Fatal(err)
	}
	var uids []int64
	for _, row := range rows {
		uids = append(uids, int64(row.UID))
	}
	return uids
}

func hasFlag(t *testing.T, session *Session, uid uint32, flag goimap.Flag) bool {
	t.Helper()
	if _, err := session.client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	rows, err := session.client.Fetch(goimap.UIDSetNum(goimap.UID(uid)), &goimap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil || len(rows) != 1 {
		t.Fatalf("fetch flags of %d: %v (%d rows)", uid, err, len(rows))
	}
	for _, f := range rows[0].Flags {
		if f == flag {
			return true
		}
	}
	return false
}

var (
	junkBox  = &goimap.ListData{Mailbox: "Spam", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrJunk}}
	trashBox = &goimap.ListData{Mailbox: "Bin", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrTrash}}
)

func TestSetFlaggedStoresAndClearsOnlyRequestedUIDs(t *testing.T) {
	session := roleSession(t, true, false)
	validity := actionValidity(t, session)
	if err := session.SetFlagged("INBOX", validity+1, "[1]", true, nil); err == nil {
		t.Fatal("stale validity was accepted")
	}
	if err := session.SetFlagged("INBOX", validity, "[1]", true, nil); err != nil {
		t.Fatal(err)
	}
	if !hasFlag(t, session, 1, goimap.FlagFlagged) || hasFlag(t, session, 2, goimap.FlagFlagged) {
		t.Fatal("\\Flagged was not set on exactly the requested UID")
	}
	if err := session.SetFlagged("INBOX", validity, "[1]", false, nil); err != nil {
		t.Fatal(err)
	}
	if hasFlag(t, session, 1, goimap.FlagFlagged) {
		t.Fatal("\\Flagged was not cleared")
	}
	if err := session.SetFlagged("INBOX", validity, "[999]", true, nil); err == nil {
		t.Fatal("absent UID looked successful")
	}
	for _, bad := range []string{"[]", "[0]", "[-1]", "[4294967296]", "null"} {
		if err := session.SetFlagged("INBOX", validity, bad, true, nil); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestJunkAndDeleteUseSpecialUseMailboxesAndMoveOnlyTheRequestedUID(t *testing.T) {
	session := roleSession(t, true, false, junkBox, trashBox)
	validity := actionValidity(t, session)
	if err := session.MoveToJunk("INBOX", validity+1, 1, nil); err == nil {
		t.Fatal("stale validity was accepted")
	}
	if err := session.MoveToJunk("INBOX", validity, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 1 || got[0] != 2 {
		t.Fatalf("source after junk: %v", got)
	}
	if got := mailboxUIDs(t, session, "Spam"); len(got) != 1 {
		t.Fatalf("junk mailbox after move: %v", got)
	}
	if err := session.DeleteMessage("INBOX", validity, 2, nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 0 {
		t.Fatalf("source after delete: %v", got)
	}
	if got := mailboxUIDs(t, session, "Bin"); len(got) != 1 {
		t.Fatalf("trash after delete: %v", got)
	}
}

func TestRoleMailboxesAreFoundByProviderNames(t *testing.T) {
	session := roleSession(t, true, false,
		&goimap.ListData{Mailbox: "垃圾邮件", Delim: '/'},
		&goimap.ListData{Mailbox: "已删除", Delim: '/'},
	)
	validity := actionValidity(t, session)
	if err := session.MoveToJunk("INBOX", validity, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := session.DeleteMessage("INBOX", validity, 2, nil); err != nil {
		t.Fatal(err)
	}
	if len(mailboxUIDs(t, session, "垃圾邮件")) != 1 || len(mailboxUIDs(t, session, "已删除")) != 1 {
		t.Fatal("named junk/trash mailboxes did not receive the messages")
	}
}

func TestWithoutTheRoleMailboxNothingIsMovedOrErased(t *testing.T) {
	session := roleSession(t, true, true)
	validity := actionValidity(t, session)
	if err := session.DeleteMessage("INBOX", validity, 1, nil); err == nil {
		t.Fatal("delete without a trash mailbox looked successful")
	}
	if err := session.MoveToJunk("INBOX", validity, 1, nil); err == nil {
		t.Fatal("junk without a junk mailbox looked successful")
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 2 {
		t.Fatalf("a refused action changed the source: %v", got)
	}
	if hasFlag(t, session, 1, goimap.FlagDeleted) {
		t.Fatal("a refused action marked the message deleted")
	}
}

func TestAMessageAlreadyInTheRoleMailboxIsNotErased(t *testing.T) {
	session := roleSession(t, true, true, trashBox)
	validity := actionValidity(t, session)
	if err := session.DeleteMessage("INBOX", validity, 1, nil); err != nil {
		t.Fatal(err)
	}
	selected, err := session.SelectFolderJSON("Bin")
	if err != nil {
		t.Fatal(err)
	}
	var value struct {
		UIDValidity int64 `json:"uidvalidity"`
	}
	_ = json.Unmarshal([]byte(selected), &value)
	uids := mailboxUIDs(t, session, "Bin")
	if len(uids) != 1 {
		t.Fatalf("trash: %v", uids)
	}
	if err := session.DeleteMessage("Bin", value.UIDValidity, uids[0], nil); err == nil {
		t.Fatal("deleting inside the trash erased the message")
	}
	if got := mailboxUIDs(t, session, "Bin"); len(got) != 1 {
		t.Fatalf("trash after refused delete: %v", got)
	}
}

func TestRoleMovesWithoutMoveUseUIDPlusAndKeepOtherDeletedMessages(t *testing.T) {
	session := roleSession(t, false, true, trashBox)
	validity := actionValidity(t, session)
	if err := session.client.Store(goimap.UIDSetNum(2), &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.DeleteMessage("INBOX", validity, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 1 || got[0] != 2 {
		t.Fatalf("an unrelated \\Deleted message was expunged: %v", got)
	}
	if got := mailboxUIDs(t, session, "Bin"); len(got) != 1 {
		t.Fatalf("trash after copy fallback: %v", got)
	}
}

// QQ leaves out both MOVE and UIDPLUS on some connections. Only a plain EXPUNGE removes the source then, and it takes
// every message marked deleted with it: the move is made when there is no other, and refused before anything is copied
// when there is one.
func TestRoleMovesWithoutMoveOrUIDPlusNeverEraseOtherMail(t *testing.T) {
	session := roleSession(t, false, false, junkBox, trashBox)
	validity := actionValidity(t, session)
	if err := session.DeleteMessage("INBOX", validity, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 1 || got[0] != 2 {
		t.Fatalf("inbox after the delete: %v", got)
	}
	if got := mailboxUIDs(t, session, "Bin"); len(got) != 1 {
		t.Fatalf("trash after the delete: %v", got)
	}

	session = roleSession(t, false, false, junkBox, trashBox)
	validity = actionValidity(t, session)
	if err := session.client.Store(goimap.UIDSetNum(2), &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.DeleteMessage("INBOX", validity, 1, nil); err == nil {
		t.Fatal("a delete that would erase another client's mail looked successful")
	}
	if err := session.MoveToJunk("INBOX", validity, 1, nil); err == nil {
		t.Fatal("a move that would erase another client's mail looked successful")
	}
	if got := mailboxUIDs(t, session, "INBOX"); len(got) != 2 {
		t.Fatalf("source changed: %v", got)
	}
	if hasFlag(t, session, 1, goimap.FlagDeleted) {
		t.Fatal("the refused move left the message marked deleted")
	}
	if got := mailboxUIDs(t, session, "Bin"); len(got) != 0 {
		t.Fatalf("the refused move left a copy: %v", got)
	}
}

func TestMessageActionsCancelWhileWaitingForServer(t *testing.T) {
	actions := map[string]func(*Session, *CancelHandle) error{
		"flag":   func(s *Session, h *CancelHandle) error { return s.SetFlagged("INBOX", 1, "[1]", true, h) },
		"junk":   func(s *Session, h *CancelHandle) error { return s.MoveToJunk("INBOX", 1, 1, h) },
		"delete": func(s *Session, h *CancelHandle) error { return s.DeleteMessage("INBOX", 1, 1, h) },
	}
	for name, action := range actions {
		clientConn, serverConn := net.Pipe()
		guard := newStallGuard(clientConn, 20*time.Second)
		session := &Session{client: imapclient.New(guard, nil), guard: guard, lifetime: context.Background()}
		go func() {
			defer serverConn.Close()
			_, _ = io.WriteString(serverConn, "* PREAUTH [CAPABILITY IMAP4rev1 MOVE] ready\r\n")
			_, _ = io.Copy(io.Discard, serverConn)
		}()
		handle := NewCancelHandle()
		done := make(chan error, 1)
		go func() { done <- action(session, handle) }()
		time.AfterFunc(50*time.Millisecond, handle.Cancel)
		select {
		case err := <-done:
			requireCode(t, err, CodeCanceled)
		case <-time.After(3 * time.Second):
			t.Fatalf("cancellation did not interrupt %s", name)
		}
		_ = session.Close()
	}
}
