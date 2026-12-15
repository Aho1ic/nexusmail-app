package mobilebridge

import (
	"context"
	"math"
	"strings"

	"nexusmail/internal/provider"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// SetFlagged sets or clears \Flagged (the star) on the given UIDs after checking the mailbox incarnation. As with
// SetSeen, the caller must not publish local star state until this method succeeds.
func (s *Session) SetFlagged(mailbox string, uidValidity int64, uidsJSON string, flagged bool, handle *CancelHandle) error {
	uids, err := actionUIDs(uidsJSON)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	ctx, cancel := s.operationContext(handle)
	defer cancel()
	if err := s.selectActionMailbox(ctx, mailbox, uidValidity); err != nil {
		return err
	}
	set := goimap.UIDSetNum(uids...)
	if err := s.requireActionUIDs(ctx, set, len(uids)); err != nil {
		return err
	}
	op := goimap.StoreFlagsDel
	if flagged {
		op = goimap.StoreFlagsAdd
	}
	if err := s.client.Store(set, &goimap.StoreFlags{Op: op, Silent: true, Flags: []goimap.Flag{goimap.FlagFlagged}}, nil).Close(); err != nil {
		return classify(err, ctx)
	}
	if ctx.Err() != nil {
		return classify(ctx.Err(), ctx)
	}
	return nil
}

// MoveToJunk moves only this UID to the provider's junk mailbox. The mailbox must already exist: unlike the archive, a
// junk folder the client created would not be the one the provider's filter reads.
func (s *Session) MoveToJunk(mailbox string, uidValidity int64, uid int64, handle *CancelHandle) error {
	return s.moveOneToRoleMailbox(mailbox, uidValidity, uid, handle, goimap.MailboxAttrJunk, "junk")
}

// DeleteMessage moves only this UID to the provider's trash mailbox. Nothing is ever erased here: without a trash
// mailbox, or for a message already in it, the call fails rather than expunging, because erasing is a permanent delete
// the user did not ask for.
func (s *Session) DeleteMessage(mailbox string, uidValidity int64, uid int64, handle *CancelHandle) error {
	return s.moveOneToRoleMailbox(mailbox, uidValidity, uid, handle, goimap.MailboxAttrTrash, "trash")
}

// DeleteMessages moves exactly these UIDs to the trash mailbox in one command, under the same rules as DeleteMessage.
func (s *Session) DeleteMessages(mailbox string, uidValidity int64, uidsJSON string, handle *CancelHandle) error {
	uids, err := actionUIDs(uidsJSON)
	if err != nil {
		return err
	}
	return s.moveToRoleMailbox(mailbox, uidValidity, uids, handle, goimap.MailboxAttrTrash, "trash")
}

// MoveMessages moves exactly these UIDs to a mailbox the user picked. The destination must be a selectable mailbox the
// server lists under exactly that name, and not the source: nothing is created, and a typo never becomes a new folder.
func (s *Session) MoveMessages(mailbox string, uidValidity int64, uidsJSON string, destination string, handle *CancelHandle) error {
	uids, err := actionUIDs(uidsJSON)
	if err != nil {
		return err
	}
	if destination == "" || destination == mailbox || (strings.EqualFold(destination, "INBOX") && strings.EqualFold(mailbox, "INBOX")) {
		return newError(CodeInvalidArgument, "destination must be another mailbox")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	ctx, cancel := s.operationContext(handle)
	defer cancel()
	if err := s.selectActionMailbox(ctx, mailbox, uidValidity); err != nil {
		return err
	}
	canMove := s.client.Caps().Has(goimap.CapMove)
	if !canMove && !s.client.Caps().Has(goimap.CapUIDPlus) {
		return newError(CodeProtocol, "server does not support safe UID MOVE")
	}
	listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return classify(err, ctx)
	}
	if !listsSelectable(listed, destination) {
		return newError(CodeProtocol, "destination mailbox is not available")
	}
	set := goimap.UIDSetNum(uids...)
	if err := s.requireActionUIDs(ctx, set, len(uids)); err != nil {
		return err
	}
	return s.moveActionUID(ctx, set, destination, canMove)
}

func listsSelectable(listed []*goimap.ListData, name string) bool {
	for _, box := range listed {
		if box.Mailbox != name {
			continue
		}
		for _, a := range box.Attrs {
			if strings.EqualFold(string(a), string(goimap.MailboxAttrNoSelect)) || strings.EqualFold(string(a), string(goimap.MailboxAttrNonExistent)) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *Session) moveOneToRoleMailbox(mailbox string, uidValidity, uid int64, handle *CancelHandle, attr goimap.MailboxAttr, role string) error {
	if uid <= 0 || uid > math.MaxUint32 {
		return newError(CodeInvalidArgument, "uid must be a positive 32-bit integer")
	}
	return s.moveToRoleMailbox(mailbox, uidValidity, []goimap.UID{goimap.UID(uid)}, handle, attr, role)
}

func (s *Session) moveToRoleMailbox(mailbox string, uidValidity int64, uids []goimap.UID, handle *CancelHandle, attr goimap.MailboxAttr, role string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	ctx, cancel := s.operationContext(handle)
	defer cancel()
	if err := s.selectActionMailbox(ctx, mailbox, uidValidity); err != nil {
		return err
	}
	canMove := s.client.Caps().Has(goimap.CapMove)
	if !canMove && !s.client.Caps().Has(goimap.CapUIDPlus) {
		return newError(CodeProtocol, "server does not support safe UID MOVE")
	}
	listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return classify(err, ctx)
	}
	destination := roleMailbox(listed, attr, role)
	if destination == "" {
		return newError(CodeProtocol, role+" mailbox is not available")
	}
	if strings.EqualFold(destination, mailbox) {
		return newError(CodeInvalidArgument, "message is already in the "+role+" mailbox")
	}
	set := goimap.UIDSetNum(uids...)
	if err := s.requireActionUIDs(ctx, set, len(uids)); err != nil {
		return err
	}
	return s.moveActionUID(ctx, set, destination, canMove)
}

// moveActionUID moves the UIDs with MOVE, or with COPY then STORE \Deleted then UID EXPUNGE when the server has UIDPLUS
// but no MOVE. Each step is awaited before the next: the library's own fallback pipelines them, so a failed COPY could
// still delete the source.
func (s *Session) moveActionUID(ctx context.Context, set goimap.UIDSet, destination string, canMove bool) error {
	return moveUIDs(ctx, s.client, set, destination, canMove)
}

// moveUIDs is moveActionUID on any client with the source mailbox selected.
func moveUIDs(ctx context.Context, client *imapclient.Client, set goimap.UIDSet, destination string, canMove bool) error {
	if canMove {
		if _, err := client.Move(set, destination).Wait(); err != nil {
			return classify(err, ctx)
		}
	} else {
		if _, err := client.Copy(set, destination).Wait(); err != nil {
			return classify(err, ctx)
		}
		if ctx.Err() != nil {
			return classify(ctx.Err(), ctx)
		}
		if err := client.Store(set, &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
			return classify(err, ctx)
		}
		if ctx.Err() != nil {
			return classify(ctx.Err(), ctx)
		}
		if err := client.UIDExpunge(set).Close(); err != nil {
			return classify(err, ctx)
		}
	}
	if ctx.Err() != nil {
		return classify(ctx.Err(), ctx)
	}
	return nil
}

// roleMailbox finds the selectable mailbox the server marks with the special-use attribute, else one the provider
// rules classify into the same role ("Spam", "垃圾邮件", "Deleted Messages", "已删除").
func roleMailbox(listed []*goimap.ListData, attr goimap.MailboxAttr, role string) string {
	for _, box := range listed {
		selectable, marked := true, false
		for _, a := range box.Attrs {
			if strings.EqualFold(string(a), string(goimap.MailboxAttrNoSelect)) {
				selectable = false
			}
			if strings.EqualFold(string(a), string(attr)) {
				marked = true
			}
		}
		if selectable && marked {
			return box.Mailbox
		}
	}
	for _, box := range listed {
		var attributes []string
		selectable := true
		for _, a := range box.Attrs {
			attributes = append(attributes, string(a))
			if strings.EqualFold(string(a), string(goimap.MailboxAttrNoSelect)) {
				selectable = false
			}
		}
		if classified, _ := provider.ClassifyMailbox(box.Mailbox, attributes); selectable && classified == role {
			return box.Mailbox
		}
	}
	return ""
}
