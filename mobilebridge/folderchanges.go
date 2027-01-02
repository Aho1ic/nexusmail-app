package mobilebridge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	goimap "github.com/emersion/go-imap/v2"
)

// What the app tells the person about a folder that could not be made or renamed. The rest are the codes of every other call.
const (
	CodeFolderExists  = "folder_exists"
	CodeFolderName    = "folder_name"
	CodeFolderRefused = "folder_refused"
)

// maxFolderNameBytes bounds one level of a mailbox's name.
const maxFolderNameBytes = 200

// CreateMailbox makes a mailbox below parent, or at the top with "", and returns the name the server lists it under. Where a server
// takes nothing at the top, the place where it keeps the person's folders is tried next (topLevelNames).
func (s *Session) CreateMailbox(parent, name string, handle *CancelHandle) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	ctx, cancel := s.operationContext(handle)
	defer cancel()
	listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return "", classify(err, ctx)
	}
	names, err := newMailboxNames(listed, parent, name)
	if err != nil {
		return "", err
	}
	for index, candidate := range names {
		if err := s.client.Create(candidate, nil).Wait(); err != nil {
			if refused := folderRefusal(err, ctx); refused != nil && (index == len(names)-1 || !isRefusedCommand(err) || isAlreadyThere(err)) {
				return "", refused
			}
			continue
		}
		// Other programs list what is subscribed to; one that cannot subscribe has no such list.
		_ = s.client.Subscribe(candidate).Wait()
		after, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
		if err != nil {
			return "", classify(err, ctx)
		}
		if made := madeMailbox(listed, after, candidate); made != "" {
			return made, nil
		}
		return "", newError(CodeFolderRefused, "the server does not list the new mailbox")
	}
	return "", newError(CodeFolderRefused, "no name was taken")
}

// RenameMailboxJSON gives a mailbox another name, or another place, and answers what became of it and of all below it:
// [{"from","to"}…], the mailbox first. INBOX stays what it is, and nothing goes into itself.
func (s *Session) RenameMailboxJSON(mailbox, parent, name string, handle *CancelHandle) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	if mailbox == "" || strings.EqualFold(mailbox, "INBOX") {
		return "", newError(CodeInvalidArgument, "this mailbox cannot be renamed")
	}
	ctx, cancel := s.operationContext(handle)
	defer cancel()
	listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return "", classify(err, ctx)
	}
	at := slices.IndexFunc(listed, func(box *goimap.ListData) bool { return box.Mailbox == mailbox })
	if at < 0 {
		return "", newError(CodeProtocol, "the mailbox is not listed")
	}
	delim := ""
	if listed[at].Delim != 0 {
		delim = string(listed[at].Delim)
	}
	if parent == mailbox || delim != "" && strings.HasPrefix(parent, mailbox+delim) {
		return "", newError(CodeInvalidArgument, "a mailbox cannot go into itself")
	}
	// Itself is no other of that name: only its letters may change.
	others := slices.DeleteFunc(slices.Clone(listed), func(box *goimap.ListData) bool { return box.Mailbox == mailbox })
	names, err := newMailboxNames(others, parent, name)
	if err != nil {
		return "", err
	}
	target := names[0]
	if parent == "" {
		// Where it stands at the top already, it stays beside the others there.
		if place := strings.LastIndex(mailbox, delim); delim != "" && place > 0 {
			for _, candidate := range names {
				if strings.HasPrefix(candidate, mailbox[:place+len(delim)]) {
					target = candidate
				}
			}
		}
	}
	if target == mailbox {
		return "[]", nil
	}
	// Some servers do not rename the mailbox that is open.
	if strings.EqualFold(s.opened.name, mailbox) || s.opened.name == "" {
		if _, err := s.selectMailbox(ctx, "INBOX"); err != nil {
			return "", err
		}
	}
	if err := s.client.Rename(mailbox, target, nil).Wait(); err != nil {
		if refused := folderRefusal(err, ctx); refused != nil {
			return "", refused
		}
		return "", classify(err, ctx)
	}
	type renamed struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	changes := []renamed{{mailbox, target}}
	if delim != "" {
		below := make([]string, 0)
		for _, box := range listed {
			if strings.HasPrefix(box.Mailbox, mailbox+delim) {
				below = append(below, box.Mailbox)
			}
		}
		// Parents before what is in them.
		slices.SortFunc(below, func(a, b string) int { return strings.Count(a, delim) - strings.Count(b, delim) })
		after, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
		if err != nil {
			return "", classify(err, ctx)
		}
		for _, old := range below {
			moved := target + strings.TrimPrefix(old, mailbox)
			// Gmail, whose folders are labels, leaves what is below where it was.
			if lists(after, old) && !lists(after, moved) {
				if err := s.client.Rename(old, moved, nil).Wait(); err != nil {
					continue
				}
			}
			changes = append(changes, renamed{old, moved})
		}
	}
	for _, change := range changes {
		_ = s.client.Subscribe(change.To).Wait()
		_ = s.client.Unsubscribe(change.From).Wait()
	}
	encoded, err := json.Marshal(changes)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

func lists(listed []*goimap.ListData, name string) bool {
	return slices.ContainsFunc(listed, func(box *goimap.ListData) bool { return box.Mailbox == name })
}

// madeMailbox is the name the new mailbox is listed under: the one asked for, or the only one that was not there before.
func madeMailbox(before, after []*goimap.ListData, asked string) string {
	if lists(after, asked) {
		return asked
	}
	made := ""
	for _, box := range after {
		if !lists(before, box.Mailbox) {
			if made != "" {
				return ""
			}
			made = box.Mailbox
		}
	}
	return made
}

// newMailboxNames checks one level of a name and says under which full names it may be made, the likeliest first.
func newMailboxNames(listed []*goimap.ListData, parent, name string) ([]string, error) {
	if name == "" || strings.TrimSpace(name) != name || len(name) > maxFolderNameBytes || !utf8.ValidString(name) ||
		strings.ContainsAny(name, "%*") || strings.ContainsFunc(name, unicode.IsControl) || strings.EqualFold(name, "INBOX") && parent == "" {
		return nil, newError(CodeFolderName, "the name cannot be used")
	}
	names := topLevelNames(listed, name)
	if parent != "" {
		at := slices.IndexFunc(listed, func(box *goimap.ListData) bool { return box.Mailbox == parent })
		if at < 0 {
			return nil, newError(CodeProtocol, "the mailbox above is not listed")
		}
		box := listed[at]
		if box.Delim == 0 || slices.ContainsFunc(box.Attrs, func(attr goimap.MailboxAttr) bool {
			return strings.EqualFold(string(attr), string(goimap.MailboxAttrNoInferiors))
		}) {
			return nil, newError(CodeUnsupported, "this server has no mailboxes within others")
		}
		names = []string{parent + string(box.Delim) + name}
	}
	for _, box := range listed {
		if box.Delim != 0 && strings.ContainsRune(name, box.Delim) {
			return nil, newError(CodeFolderName, "the name has the server's separator in it")
		}
		// One that only differs in its letters is the same mailbox to many servers.
		if slices.ContainsFunc(names, func(candidate string) bool { return strings.EqualFold(candidate, box.Mailbox) }) {
			return nil, newError(CodeFolderExists, "there is a mailbox of this name")
		}
	}
	return names, nil
}

// topLevelNames are the places a server may take a new mailbox at the top: beside INBOX; where everything stands below it, there
// alone; and then in what only holds others, as QQ's "其他文件夹" does.
func topLevelNames(listed []*goimap.ListData, name string) []string {
	var containers []string
	below, others := "", 0
	for _, box := range listed {
		if strings.EqualFold(box.Mailbox, "INBOX") || box.Delim == 0 {
			continue
		}
		others++
		delim := string(box.Delim)
		if prefix := "INBOX" + delim; len(box.Mailbox) > len(prefix) && strings.EqualFold(box.Mailbox[:len(prefix)], prefix) {
			below = box.Mailbox[:len(prefix)]
			others--
		}
		if slices.Contains(box.Attrs, goimap.MailboxAttrNoSelect) && !strings.HasPrefix(strings.ToLower(box.Mailbox), "[g") {
			containers = append(containers, box.Mailbox+delim+name)
		}
	}
	if below != "" && others == 0 {
		return []string{below + name}
	}
	return append([]string{name}, containers...)
}

func isAlreadyThere(err error) bool {
	var status *goimap.Error
	return errors.As(err, &status) && (status.Code == goimap.ResponseCodeAlreadyExists || strings.Contains(strings.ToLower(status.Text), "exists"))
}

// folderRefusal is the server's no as the app tells it: that there is one of that name, or that it will not have it. Nil for an error
// that says nothing about the mailbox.
func folderRefusal(err error, ctx context.Context) error {
	if ctx.Err() != nil || !isRefusedCommand(err) {
		return classify(err, ctx)
	}
	if isAlreadyThere(err) {
		return newError(CodeFolderExists, "there is a mailbox of this name")
	}
	return newError(CodeFolderRefused, "the server refused"+refusalToken(err))
}
