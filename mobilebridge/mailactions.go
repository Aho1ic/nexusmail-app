package mobilebridge

import (
	"context"
	"encoding/json"
	"math"
	"nexusmail/internal/provider"
	"slices"
	"strings"

	goimap "github.com/emersion/go-imap/v2"
)

// SetSeen applies a real UID STORE, after checking the mailbox incarnation.
// The caller must not publish local read state until this method succeeds.
func (s *Session) SetSeen(mailbox string, uidValidity int64, uidsJSON string, handle *CancelHandle) error {
	return s.storeSeen(mailbox, uidValidity, uidsJSON, goimap.StoreFlagsAdd, handle)
}

// ClearSeen removes \Seen from the given UIDs (mark as unread), with the same checks as SetSeen.
func (s *Session) ClearSeen(mailbox string, uidValidity int64, uidsJSON string, handle *CancelHandle) error {
	return s.storeSeen(mailbox, uidValidity, uidsJSON, goimap.StoreFlagsDel, handle)
}

func (s *Session) storeSeen(mailbox string, uidValidity int64, uidsJSON string, op goimap.StoreFlagsOp, handle *CancelHandle) error {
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
	err = s.client.Store(set, &goimap.StoreFlags{Op: op, Silent: true, Flags: []goimap.Flag{goimap.FlagSeen}}, nil).Close()
	if err != nil {
		return classify(err, ctx)
	}
	if ctx.Err() != nil {
		return classify(ctx.Err(), ctx)
	}
	return nil
}

// SetReceiptSent sets $MDNSent (RFC 3503) on one message after a read receipt for it went out, so that no other program of
// the person asks again. A server that does not say it can keep that keyword is left alone, and answers CodeUnsupported.
func (s *Session) SetReceiptSent(mailbox string, uidValidity int64, uid int64, handle *CancelHandle) error {
	if uid <= 0 || uid > math.MaxUint32 {
		return newError(CodeInvalidArgument, "uid must be a positive 32-bit integer")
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
	open := s.client.Mailbox()
	if open == nil || !slices.ContainsFunc(open.PermanentFlags, func(flag goimap.Flag) bool {
		return flag == goimap.FlagWildcard || strings.EqualFold(string(flag), string(goimap.FlagMDNSent))
	}) {
		return newError(CodeUnsupported, "the mailbox keeps no such keyword")
	}
	set := goimap.UIDSetNum(goimap.UID(uid))
	if err := s.requireActionUIDs(ctx, set, 1); err != nil {
		return err
	}
	err := s.client.Store(set, &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagMDNSent}}, nil).Close()
	if err != nil {
		return classify(err, ctx)
	}
	if ctx.Err() != nil {
		return classify(ctx.Err(), ctx)
	}
	return nil
}

// ArchiveMessage moves only this UID to the provider's archive mailbox. moveUIDs
// says how, and why no other message is erased on a server without MOVE.
func (s *Session) ArchiveMessage(mailbox string, uidValidity int64, uid int64, handle *CancelHandle) error {
	if uid <= 0 || uid > math.MaxUint32 {
		return newError(CodeInvalidArgument, "uid must be a positive 32-bit integer")
	}
	return s.archiveUIDs(mailbox, uidValidity, []goimap.UID{goimap.UID(uid)}, handle)
}

// ArchiveMessages moves exactly these UIDs to the archive mailbox in one command. Every UID must still exist, or
// nothing is moved.
func (s *Session) ArchiveMessages(mailbox string, uidValidity int64, uidsJSON string, handle *CancelHandle) error {
	uids, err := actionUIDs(uidsJSON)
	if err != nil {
		return err
	}
	return s.archiveUIDs(mailbox, uidValidity, uids, handle)
}

func (s *Session) archiveUIDs(mailbox string, uidValidity int64, uids []goimap.UID, handle *CancelHandle) error {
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
	listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
	if err != nil {
		return classify(err, ctx)
	}
	destination := archiveDestination(listed)
	if destination == "" {
		destination, err = s.createActionArchive(ctx, listed)
		if err != nil {
			return err
		}
	}
	if destination == "" || strings.EqualFold(destination, mailbox) {
		return newError(CodeProtocol, "archive mailbox is not available")
	}
	set := goimap.UIDSetNum(uids...)
	if err := s.requireActionUIDs(ctx, set, len(uids)); err != nil {
		return err
	}
	return s.moveActionUID(ctx, set, destination, listed)
}

func actionUIDs(value string) ([]goimap.UID, error) {
	var raw []int64
	if err := json.Unmarshal([]byte(value), &raw); err != nil || len(raw) == 0 || len(raw) > maxFetchUIDs {
		return nil, newError(CodeInvalidArgument, "uids must be a bounded non-empty integer array")
	}
	seen := make(map[int64]bool)
	var uids []goimap.UID
	for _, uid := range raw {
		if uid <= 0 || uid > math.MaxUint32 {
			return nil, newError(CodeInvalidArgument, "uids must be positive 32-bit integers")
		}
		if !seen[uid] {
			uids = append(uids, goimap.UID(uid))
			seen[uid] = true
		}
	}
	return uids, nil
}

func (s *Session) selectActionMailbox(ctx context.Context, mailbox string, validity int64) error {
	if mailbox == "" || validity <= 0 || validity > math.MaxUint32 {
		return newError(CodeInvalidArgument, "mailbox and positive uidvalidity are required")
	}
	selected, err := s.selectMailbox(ctx, mailbox)
	if err != nil {
		return err
	}
	if selected.UIDValidity != uint32(validity) {
		return newError(CodeProtocol, "mailbox uidvalidity changed; sync before retrying")
	}
	if ctx.Err() != nil {
		return classify(ctx.Err(), ctx)
	}
	return nil
}

func (s *Session) requireActionUIDs(ctx context.Context, set goimap.UIDSet, count int) error {
	// UID SEARCH, not UID FETCH (UID): QQ answers a UID-only FETCH with a space
	// before the closing parenthesis ("* 5 FETCH (UID 123 )"), which go-imap
	// rejects as malformed and which drops the connection. Every server answers
	// SEARCH with a plain list of UIDs, and only requested UIDs can match.
	data, err := s.client.UIDSearch(&goimap.SearchCriteria{UID: []goimap.UIDSet{set}}, nil).Wait()
	if err != nil {
		return classify(err, ctx)
	}
	found := make(map[goimap.UID]bool, count)
	for _, uid := range data.AllUIDs() {
		if set.Contains(uid) {
			found[uid] = true
		}
	}
	if len(found) != count {
		return newError(CodeProtocol, "message no longer exists; sync before retrying")
	}
	return nil
}

func archiveDestination(listed []*goimap.ListData) string {
	// Gmail advertises its All Mail role; prefer an explicit Archive when both exist.
	for _, role := range []goimap.MailboxAttr{goimap.MailboxAttrArchive, goimap.MailboxAttrAll} {
		for _, box := range listed {
			selectable := true
			matched := false
			for _, attr := range box.Attrs {
				if strings.EqualFold(string(attr), string(goimap.MailboxAttrNoSelect)) {
					selectable = false
				}
				if strings.EqualFold(string(attr), string(role)) {
					matched = true
				}
			}
			if selectable && matched {
				return box.Mailbox
			}
		}
	}
	for _, box := range listed {
		var attributes []string
		selectable := true
		for _, attr := range box.Attrs {
			attributes = append(attributes, string(attr))
			if strings.EqualFold(string(attr), string(goimap.MailboxAttrNoSelect)) {
				selectable = false
			}
		}
		role, _ := provider.ClassifyMailbox(box.Mailbox, attributes)
		if selectable && role == "archive" {
			return box.Mailbox
		}
	}
	return ""
}

func (s *Session) createActionArchive(ctx context.Context, listed []*goimap.ListData) (string, error) {
	// QQ/NetEase have no archive role until a client creates one. Match the
	// server adapter's root-first, then declared-container candidate order.
	for _, name := range []string{"Archive", "Archives"} {
		candidates := topLevelNames(listed, name)
		for _, candidate := range candidates {
			var options *goimap.CreateOptions
			if s.client.Caps().Has(goimap.CapCreateSpecialUse) {
				options = &goimap.CreateOptions{SpecialUse: []goimap.MailboxAttr{goimap.MailboxAttrArchive}}
			}
			if err := s.client.Create(candidate, options).Wait(); err != nil {
				if ctx.Err() != nil {
					return "", classify(err, ctx)
				}
				continue
			}
			confirmed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
			if err != nil {
				return "", classify(err, ctx)
			}
			if destination := archiveDestination(confirmed); destination != "" {
				return destination, nil
			}
			return "", newError(CodeProtocol, "created archive mailbox could not be confirmed")
		}
	}
	return "", newError(CodeProtocol, "archive mailbox is not available")
}
