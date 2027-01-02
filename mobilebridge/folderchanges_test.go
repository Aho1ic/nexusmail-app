package mobilebridge

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
)

// folderStub is a server with rules of its own for new and renamed mailboxes.
type folderStub struct {
	imapserver.Session
	// refuse is asked before a mailbox is made.
	refuse func(name string) error
	// labels leaves what is below a renamed mailbox where it was, as Gmail does with labels.
	labels  bool
	noList  map[string][]goimap.MailboxAttr
	renamed []string
}

func (s *folderStub) Create(mailbox string, options *goimap.CreateOptions) error {
	if s.refuse != nil {
		if err := s.refuse(mailbox); err != nil {
			return err
		}
	}
	return s.Session.Create(mailbox, options)
}

func (s *folderStub) Rename(mailbox, newName string, options *goimap.RenameOptions) error {
	s.renamed = append(s.renamed, mailbox+">"+newName)
	return s.Session.Rename(mailbox, newName, options)
}

func (s *folderStub) List(w *imapserver.ListWriter, ref string, patterns []string, options *goimap.ListOptions) error {
	for name, attrs := range s.noList {
		if err := w.WriteList(&goimap.ListData{Mailbox: name, Delim: '/', Attrs: attrs}); err != nil {
			return err
		}
	}
	return s.Session.List(w, ref, patterns, options)
}

func folderChangeSession(t *testing.T, mailboxes []string, stub *folderStub) *Session {
	t.Helper()
	return folderSession(t, mailboxes, goimap.CapSet{goimap.CapIMAP4rev1: {}}, func(session imapserver.Session) imapserver.Session {
		stub.Session = session
		return stub
	})
}

func listedNames(t *testing.T, session *Session) []string {
	t.Helper()
	raw, err := session.ListFoldersJSON()
	if err != nil {
		t.Fatal(err)
	}
	var folders []folderInfo
	if err := json.Unmarshal([]byte(raw), &folders); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, folder := range folders {
		names = append(names, folder.Name)
	}
	slices.Sort(names)
	return names
}

func codeOf(err error) string {
	var bridge *BridgeError
	if errors.As(err, &bridge) {
		return bridge.Code
	}
	return ""
}

func TestCreateMailbox(t *testing.T) {
	session := folderChangeSession(t, []string{"INBOX", "Work"}, &folderStub{})
	for _, test := range []struct{ parent, name, made, code string }{
		{"", "Fairs", "Fairs", ""},
		{"Work", "展会", "Work/展会", ""},
		{"", "work", "", CodeFolderExists},
		{"", "a/b", "", CodeFolderName},
		{"", "a%", "", CodeFolderName},
		{"", " a", "", CodeFolderName},
		{"", "", "", CodeFolderName},
		{"", "inbox", "", CodeFolderName},
		{"", strings.Repeat("a", maxFolderNameBytes+1), "", CodeFolderName},
		{"Nowhere", "x", "", CodeProtocol},
	} {
		made, err := session.CreateMailbox(test.parent, test.name, nil)
		if made != test.made || codeOf(err) != test.code {
			t.Errorf("CreateMailbox(%q, %q) = %q, %v", test.parent, test.name, made, err)
		}
	}
	if names := listedNames(t, session); !slices.Contains(names, "Work/展会") || !slices.Contains(names, "Fairs") {
		t.Errorf("the server lists %v", names)
	}
}

// Where every mailbox stands below INBOX a new one does too, and where the top takes nothing it goes where the others are.
func TestCreateMailboxFindsTheServersPlace(t *testing.T) {
	below := folderChangeSession(t, []string{"INBOX", "INBOX/Sent", "INBOX/Trash"}, &folderStub{})
	if made, err := below.CreateMailbox("", "Fairs", nil); made != "INBOX/Fairs" || err != nil {
		t.Errorf("below INBOX: %q, %v", made, err)
	}
	no := &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: "CREATE Permission denied"}
	stub := &folderStub{
		refuse: func(name string) error {
			if strings.HasPrefix(name, "其他文件夹/") {
				return nil
			}
			return no
		},
		noList: map[string][]goimap.MailboxAttr{"其他文件夹": {goimap.MailboxAttrNoSelect}},
	}
	qq := folderChangeSession(t, []string{"INBOX", "其他文件夹/项目"}, stub)
	if made, err := qq.CreateMailbox("", "展会", nil); made != "其他文件夹/展会" || err != nil {
		t.Errorf("as QQ has it: %q, %v", made, err)
	}
	stub.refuse = func(string) error { return no }
	if _, err := qq.CreateMailbox("", "别的", nil); codeOf(err) != CodeFolderRefused {
		t.Errorf("refused everywhere: %v", err)
	}
	stub.refuse = func(string) error {
		return &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeAlreadyExists, Text: "there"}
	}
	if _, err := qq.CreateMailbox("", "藏着的", nil); codeOf(err) != CodeFolderExists {
		t.Errorf("one the list does not show: %v", err)
	}
}

func TestRenameMailbox(t *testing.T) {
	stub := &folderStub{}
	session := folderChangeSession(t, []string{"INBOX", "Work", "Work/Fairs", "Work/Fairs/2025", "Archive"}, stub)
	rename := func(mailbox, parent, name string) (string, string) {
		raw, err := session.RenameMailboxJSON(mailbox, parent, name, nil)
		return raw, codeOf(err)
	}
	if raw, code := rename("INBOX", "", "x"); raw != "" || code != CodeInvalidArgument {
		t.Errorf("INBOX: %q %q", raw, code)
	}
	if raw, code := rename("Work", "Work/Fairs", "Work"); raw != "" || code != CodeInvalidArgument {
		t.Errorf("into itself: %q %q", raw, code)
	}
	if raw, code := rename("Work", "", "archive"); raw != "" || code != CodeFolderExists {
		t.Errorf("another's name: %q %q", raw, code)
	}
	if raw, code := rename("Work", "", "Work"); raw != "[]" || code != "" {
		t.Errorf("the same name: %q %q", raw, code)
	}
	// The mailbox that is open can be renamed.
	if _, err := session.SelectFolderJSON("Work"); err != nil {
		t.Fatal(err)
	}
	raw, code := rename("Work", "", "工作")
	var changes []struct{ From, To string }
	if code != "" || json.Unmarshal([]byte(raw), &changes) != nil {
		t.Fatalf("rename: %q %q", raw, code)
	}
	if len(changes) != 3 || changes[0].From != "Work" || changes[0].To != "工作" || changes[2].To != "工作/Fairs/2025" {
		t.Errorf("what became of them: %+v", changes)
	}
	names := listedNames(t, session)
	if !slices.Contains(names, "工作/Fairs/2025") || slices.Contains(names, "Work") || slices.Contains(names, "Work/Fairs") {
		t.Errorf("the server lists %v", names)
	}
	// To another place.
	if raw, code := rename("工作/Fairs", "", "Fairs"); code != "" || !strings.Contains(raw, `"to":"Fairs/2025"`) {
		t.Errorf("to the top: %q %q", raw, code)
	}
	if raw, code := rename("Fairs", "Archive", "Fairs"); code != "" || !strings.Contains(raw, `"to":"Archive/Fairs"`) {
		t.Errorf("below another: %q %q", raw, code)
	}
}
