package mobilebridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"github.com/emersion/go-imap/v2/imapclient"
	"io"
	"net"

	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type actionStubSession struct {
	imapserver.Session
	declaredArchive bool
	failCopy        bool
}

func (s *actionStubSession) Copy(set goimap.NumSet, destination string) (*goimap.CopyData, error) {
	if s.failCopy {
		return nil, &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: "injected copy failure"}
	}
	return s.Session.Copy(set, destination)
}

func (s *actionStubSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *goimap.ListOptions) error {
	if !s.declaredArchive {
		return s.Session.List(w, ref, patterns, options)
	}
	if err := w.WriteList(&goimap.ListData{Mailbox: "INBOX", Delim: '/'}); err != nil {
		return err
	}
	return w.WriteList(&goimap.ListData{Mailbox: "Saved", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrArchive}})
}

func (s *actionStubSession) Move(w *imapserver.MoveWriter, set goimap.NumSet, dest string) error {
	return s.Session.(imapserver.SessionMove).Move(w, set, dest)
}

func actionSession(t *testing.T, move bool) *Session {
	return actionSessionOptions(t, move, false, true)
}
func actionSessionOptions(t *testing.T, move, uidplus, declaredArchive bool, failCopy ...bool) *Session {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	if declaredArchive {
		_ = user.Create("Saved", nil)
	}
	if err := seedMessage(user); err != nil {
		t.Fatal(err)
	}
	if err := seedMessage(user); err != nil {
		t.Fatal(err)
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
			return &actionStubSession{Session: backend.NewSession(), declaredArchive: declaredArchive, failCopy: len(failCopy) > 0 && failCopy[0]}, nil, nil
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

func TestArchiveCopyFailureNeverDeletesSource(t *testing.T) {
	session := actionSessionOptions(t, false, true, true, true)
	if err := session.ArchiveMessage("INBOX", actionValidity(t, session), 1, nil); err == nil {
		t.Fatal("copy failure was reported as success")
	}
	rows, err := session.client.Fetch(goimap.UIDSetNum(1, 2), &goimap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("copy failure removed source messages: %d", len(rows))
	}
	for _, row := range rows {
		for _, flag := range row.Flags {
			if flag == goimap.FlagDeleted {
				t.Fatal("failed copy marked source deleted")
			}
		}
	}
}

func actionValidity(t *testing.T, session *Session) int64 {
	t.Helper()
	data, err := session.SelectFolderJSON("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var value struct {
		UIDValidity int64 `json:"uidvalidity"`
	}
	if err := json.Unmarshal([]byte(data), &value); err != nil {
		t.Fatal(err)
	}
	return value.UIDValidity
}

func TestSetSeenWritesOnlyRequestedUIDAndRejectsStaleValidity(t *testing.T) {
	session := actionSession(t, true)
	validity := actionValidity(t, session)
	if err := session.SetSeen("INBOX", validity+1, "[1]", nil); err == nil {
		t.Fatal("stale validity was accepted")
	}
	if err := session.SetSeen("INBOX", validity, "[1,1]", nil); err != nil {
		t.Fatal(err)
	}
	data, err := session.FetchHeadersJSON("INBOX", "[1,2]")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := session.client.Fetch(goimap.UIDSetNum(1, 2), &goimap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || len(rows[0].Flags) != 1 || rows[0].Flags[0] != goimap.FlagSeen || len(rows[1].Flags) != 0 {
		t.Fatalf("wrong flags: %#v %s", rows, data)
	}
	if err := session.SetSeen("INBOX", validity, "[999]", nil); err == nil {
		t.Fatal("absent UID looked successful")
	}
	for _, bad := range []string{"[]", "[0]", "[-1]", "[4294967296]", "null"} {
		if err := session.SetSeen("INBOX", validity, bad, nil); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestArchiveUsesSpecialUseAndMovesOnlyRequestedUID(t *testing.T) {
	session := actionSession(t, true)
	validity := actionValidity(t, session)
	if err := session.ArchiveMessage("INBOX", validity+1, 1, nil); err == nil {
		t.Fatal("stale validity was accepted")
	}
	if err := session.ArchiveMessage("INBOX", validity, 1, nil); err != nil {
		t.Fatal(err)
	}
	data, err := session.FetchHeadersJSON("INBOX", "[1,2]")
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	_ = json.Unmarshal([]byte(data), &rows)
	if len(rows) != 1 || rows[0].UID != 2 {
		t.Fatalf("wrong source after move: %s", data)
	}
	data, err = session.ListMessagesJSON("Saved", 10)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(data), &rows)
	if len(rows) != 1 {
		t.Fatalf("archive is empty: %s", data)
	}
}

func TestArchiveWithoutMoveNeverErasesMailMarkedByAnotherClient(t *testing.T) {
	session := actionSession(t, false)
	validity := actionValidity(t, session)
	if err := session.client.Store(goimap.UIDSetNum(2), &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.ArchiveMessage("INBOX", validity, 1, nil); err == nil {
		t.Fatal("an archive that would erase another client's mail succeeded")
	}
	data, err := session.FetchHeadersJSON("INBOX", "[1,2]")
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	_ = json.Unmarshal([]byte(data), &rows)
	if len(rows) != 2 {
		t.Fatalf("archive failure changed source: %s", data)
	}
}

func TestMailActionsCancelWhileWaitingForServer(t *testing.T) {
	for _, archive := range []bool{false, true} {
		clientConn, serverConn := net.Pipe()
		guard := newStallGuard(clientConn, 20*time.Second)
		session := &Session{client: imapclient.New(guard, nil), guard: guard, lifetime: context.Background()}
		go func() {
			defer serverConn.Close()
			_, _ = io.WriteString(serverConn, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
			_, _ = io.Copy(io.Discard, serverConn)
		}()
		handle := NewCancelHandle()
		done := make(chan error, 1)
		go func() {
			if archive {
				done <- session.ArchiveMessage("INBOX", 1, 1, handle)
			} else {
				done <- session.SetSeen("INBOX", 1, "[1]", handle)
			}
		}()
		time.AfterFunc(50*time.Millisecond, handle.Cancel)
		select {
		case err := <-done:
			requireCode(t, err, CodeCanceled)
		case <-time.After(3 * time.Second):
			t.Fatal("cancellation did not interrupt action")
		}
		_ = session.Close()
	}
}

func TestArchiveCreatesQQStyleFolderAndUIDPlusPreservesOtherDeletedMessages(t *testing.T) {
	for _, useMove := range []bool{true, false} {
		session := actionSessionOptions(t, useMove, !useMove, false)
		validity := actionValidity(t, session)
		if err := session.client.Store(goimap.UIDSetNum(2), &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
			t.Fatal(err)
		}
		if err := session.ArchiveMessage("INBOX", validity, 1, nil); err != nil {
			t.Fatal(err)
		}
		data, err := session.FetchHeadersJSON("INBOX", "[1,2]")
		if err != nil {
			t.Fatal(err)
		}
		var rows []MessageInfo
		_ = json.Unmarshal([]byte(data), &rows)
		if len(rows) != 1 || rows[0].UID != 2 {
			t.Fatalf("unrelated deleted message was expunged: %s", data)
		}
		data, err = session.ListMessagesJSON("Archive", 10)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(data), &rows)
		if len(rows) != 1 {
			t.Fatalf("created archive missing moved message: %s", data)
		}
	}
}
