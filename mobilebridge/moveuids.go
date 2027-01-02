package mobilebridge

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"nexusmail/internal/mail"
	"nexusmail/internal/provider"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// moveUIDs moves set out of the selected mailbox: with MOVE, or with COPY, then STORE \Deleted, then EXPUNGE. Each step
// is awaited before the next: the library's own fallback pipelines them, so a failed COPY could still delete the source.
// left is what earlier moves that broke off have left behind. When this one fails, open says that the destination may
// have a copy of what is still in the source.
//
// Without UIDPLUS, which QQ leaves out together with MOVE on some connections, only a plain EXPUNGE is left. It removes
// every message marked deleted, so it is used only where no other client has marked one: asked before anything is
// written (sortLeftovers), and again just before the EXPUNGE. One round trip is left in which another client's mark could
// be made final. internal/provider/imap (moveToMailbox) does the same for the self-hosted server.
func moveUIDs(ctx context.Context, client *imapclient.Client, set goimap.UIDSet, left leftovers, destination string) (open bool, err error) {
	// ended is how a step ended; one the caller gave up on may only look finished.
	ended := func(err error) error {
		if err == nil {
			err = ctx.Err()
		}
		return classify(err, ctx)
	}
	if client.Caps().Has(goimap.CapMove) && len(left.copied) == 0 {
		_, err := client.Move(set, destination).Wait()
		return false, ended(err)
	}
	if missing := without(set, left.copied); len(missing) > 0 {
		_, err := client.Copy(missing, destination).Wait()
		refused := isRefusedCommand(err)
		if err := ended(err); err != nil {
			// COPY takes all or nothing: a server that says no has copied nothing.
			return !refused, err
		}
	}
	// failed ends the move after a step from the first mark on. While the server still answers, the marks are taken back:
	// one that stays is in the way of every later move out of this mailbox, and has mail erased by another client.
	failed := func(step error) (bool, error) {
		var answer *goimap.Error
		if step == nil || errors.As(step, &answer) {
			_ = markDeleted(client, goimap.StoreFlagsDel, set)
		}
		return true, ended(step)
	}
	if err := markDeleted(client, goimap.StoreFlagsAdd, set); err != nil || ctx.Err() != nil {
		return failed(err)
	}
	if client.Caps().Has(goimap.CapUIDPlus) {
		if err := client.UIDExpunge(set).Close(); err != nil || ctx.Err() != nil {
			return failed(err)
		}
		return false, nil
	}
	others, known, err := markedBeside(client, set, left.finish)
	if err != nil || ctx.Err() != nil {
		return failed(err)
	}
	if !known || len(others) > 0 {
		_, _ = failed(nil)
		return true, newError(CodeProtocol, "another client marked messages deleted meanwhile and the server lacks UIDPLUS")
	}
	if err := client.Expunge().Close(); err != nil || ctx.Err() != nil {
		return failed(err)
	}
	return false, nil
}

func markDeleted(client *imapclient.Client, op goimap.StoreFlagsOp, set goimap.UIDSet) error {
	return client.Store(set, &goimap.StoreFlags{Op: op, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close()
}

// markedBeside lists the messages of the selected mailbox that are marked deleted and in none of own. known is false for
// an answer that cannot be read as UIDs: another client's pending deletes are worse to lose than a move.
func markedBeside(client *imapclient.Client, own ...goimap.UIDSet) (uids []goimap.UID, known bool, err error) {
	data, err := client.UIDSearch(&goimap.SearchCriteria{Flag: []goimap.Flag{goimap.FlagDeleted}}, nil).Wait()
	if err != nil {
		return nil, false, err
	}
	if data.All == nil {
		return nil, true, nil
	}
	set, ok := data.All.(goimap.UIDSet)
	if !ok {
		return nil, false, nil
	}
	uids, ok = set.Nums()
	if !ok {
		return nil, false, nil
	}
	return slices.DeleteFunc(uids, func(uid goimap.UID) bool {
		return slices.ContainsFunc(own, func(set goimap.UIDSet) bool { return set.Contains(uid) })
	}), true, nil
}

func without(set, left goimap.UIDSet) goimap.UIDSet {
	if len(left) == 0 {
		return set
	}
	uids, _ := set.Nums()
	var rest goimap.UIDSet
	for _, uid := range uids {
		if !left.Contains(uid) {
			rest.AddNum(uid)
		}
	}
	return rest
}

// openMoves remembers, for the life of the process, the messages whose move by COPY broke off, with where they were
// going. The copy may be there or not, and a second COPY would leave two; the message may be marked deleted or not, and
// the mark is then ours.
var openMoves = struct {
	sync.Mutex
	to map[messageKey]string
	// unlooked are the mailboxes where a first look (maxFirstLooks) ended in an error: no move waits for one there again.
	unlooked map[messageKey]bool
}{to: map[messageKey]string{}, unlooked: map[messageKey]bool{}}

// of is another message of the same mailbox.
func (k messageKey) of(uid goimap.UID) messageKey {
	k.uid = uid
	return k
}

func brokenMove(key messageKey) (destination string, broke bool) {
	openMoves.Lock()
	defer openMoves.Unlock()
	destination, broke = openMoves.to[key]
	return destination, broke
}

// in is another mailbox of the same account, whatever its numbers stand for.
func (k messageKey) in(mailbox string) messageKey {
	return messageKey{host: k.host, username: k.username, mailbox: mailbox}
}

func looksFirst(destination messageKey) bool {
	openMoves.Lock()
	defer openMoves.Unlock()
	return !openMoves.unlooked[destination]
}

func looksNoMore(destination messageKey) {
	openMoves.Lock()
	defer openMoves.Unlock()
	openMoves.unlooked[destination] = true
}

const (
	// maxCheckedMoves is how many broken-off moves are looked up before they are made again. It is a person's second try
	// at a few messages; for more than that the lookup takes longer than they wait.
	maxCheckedMoves = 20
	// maxFirstLooks is for how many messages moved together the destination is asked although none is known to have broken
	// off: an arrival rule moves a few, and does so again after the app was ended between the COPY and the mark. Nothing here
	// remembers that, and each time the archive had one copy more. For more than a few the look is not worth its wait. Since
	// it is only a precaution, it reads nothing there but what a search for the Message-ID names, and is left out from then
	// on where it has failed once: an answer the client cannot read ends the connection, and the move with it, every time.
	maxFirstLooks = 3
	// maxCheckedMarks is maxCheckedMoves for other messages marked deleted. A page of mail deleted at once may have broken off,
	// and without the answer nothing leaves the mailbox any more: that is worth a longer wait.
	maxCheckedMarks = 100
)

// moveActionUID is moveFrom in the mailbox the session has open.
func (s *Session) moveActionUID(ctx context.Context, set goimap.UIDSet, destination string, listed []*goimap.ListData) error {
	opened := s.opened
	source := s.messageKey(opened.name, 0)
	// Other mailboxes may be opened on the way, behind the session's back.
	s.opened = openedMailbox{}
	if err := moveFrom(ctx, s.client, source, set, destination, listed); err != nil {
		return err
	}
	s.opened = opened
	return nil
}

// moveFrom moves set out of the mailbox source names, which is selected, and cleans up after moves that broke off.
func moveFrom(ctx context.Context, client *imapclient.Client, source messageKey, set goimap.UIDSet, destination string, listed []*goimap.ListData) error {
	uids, _ := set.Nums()
	var left leftovers
	if !client.Caps().Has(goimap.CapMove) || slices.ContainsFunc(uids, func(uid goimap.UID) bool {
		_, broke := brokenMove(source.of(uid))
		return broke
	}) {
		var err error
		if left, err = sortLeftovers(ctx, client, source, set, destination, listed); err != nil {
			return err
		}
	}
	open, err := moveUIDs(ctx, client, set, left, destination)
	finished, _ := left.finish.Nums()
	openMoves.Lock()
	defer openMoves.Unlock()
	if len(openMoves.to) > maxFetchTroubles {
		clear(openMoves.to)
	}
	for _, uid := range uids {
		if open {
			openMoves.to[source.of(uid)] = destination
		} else {
			delete(openMoves.to, source.of(uid))
		}
	}
	if err == nil {
		for _, uid := range finished {
			delete(openMoves.to, source.of(uid))
		}
	}
	return err
}

// leftovers is what moves that broke off have left in a mailbox.
type leftovers struct {
	// copied are those of the messages to be moved that the destination has already: they are only taken out of the
	// source.
	copied goimap.UIDSet
	// finish are other messages marked deleted that are safe where they were moved to: an EXPUNGE may take them along.
	finish goimap.UIDSet
}

// sortLeftovers looks at the messages marked deleted before a move is made without MOVE, and refuses it, with nothing
// written, where an EXPUNGE would erase what another client marked.
//
// A mark may also be our own, from a move that broke off before its EXPUNGE. Taken for another client's it stopped every
// later archive, delete and move in this mailbox, the second try at the same message included. openMoves says which are
// ours, until the app is started again. After that the copy does: a marked message that is in the destination, the
// archive, the trash or the junk mailbox as well has been moved there, by us or by a client that works the same way, and
// taking it out of the source loses nothing. One of ours without a copy gets its mark taken off again. So does one that
// is about to be copied: the copy would carry the mark along.
func sortLeftovers(ctx context.Context, client *imapclient.Client, source messageKey, set goimap.UIDSet, destination string, listed []*goimap.ListData) (leftovers, error) {
	marked, known, err := markedBeside(client)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return leftovers{}, classify(err, ctx)
	}
	refused := newError(CodeProtocol, "the mailbox has other messages marked deleted and the server lacks UIDPLUS")
	expungesAll := !client.Caps().Has(goimap.CapUIDPlus) && !client.Caps().Has(goimap.CapMove)
	if !known && expungesAll {
		return leftovers{}, refused
	}
	// places are the mailboxes in which a copy of a message would be.
	places := map[goimap.UID][]string{}
	uids, _ := set.Nums()
	mayLook := len(uids) <= maxFirstLooks && looksFirst(source.in(destination))
	var first goimap.UIDSet
	for _, uid := range uids {
		switch to, broke := brokenMove(source.of(uid)); {
		case slices.Contains(marked, uid) || broke && to == destination:
			places[uid] = []string{destination}
		case mayLook:
			places[uid] = []string{destination}
			first.AddNum(uid)
		}
	}
	if len(places) > maxCheckedMoves {
		clear(places)
	}
	var unmark goimap.UIDSet
	marked = slices.DeleteFunc(marked, func(uid goimap.UID) bool {
		if set.Contains(uid) {
			unmark.AddNum(uid)
			return true
		}
		return false
	})
	if expungesAll {
		many := len(marked) > maxCheckedMarks
		for _, uid := range marked {
			switch to, ours := brokenMove(source.of(uid)); {
			case ours && many:
				unmark.AddNum(uid)
			case ours:
				places[uid] = []string{to}
			case many:
				return leftovers{}, refused
			default:
				places[uid] = []string{destination, archiveDestination(listed),
					roleMailbox(listed, goimap.MailboxAttrTrash, "trash"), roleMailbox(listed, goimap.MailboxAttrJunk, "junk")}
			}
		}
	}
	var left leftovers
	if len(places) > 0 {
		isForeign := func(uid goimap.UID) bool {
			_, ours := brokenMove(source.of(uid))
			return !ours && !set.Contains(uid)
		}
		found, err := copiesOf(client, source, places, first, listed, isForeign)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			if len(first) > 0 && !errors.Is(ctx.Err(), context.Canceled) {
				looksNoMore(source.in(destination))
			}
			return leftovers{}, draftError(err, ctx)
		}
		for uid := range places {
			switch copied := found[uid]; {
			case copied && set.Contains(uid):
				left.copied.AddNum(uid)
			case copied:
				left.finish.AddNum(uid)
			case isForeign(uid):
				return leftovers{}, refused
			case !set.Contains(uid):
				unmark.AddNum(uid)
			}
		}
	}
	if unmark = without(unmark, left.copied); len(unmark) > 0 {
		err := markDeleted(client, goimap.StoreFlagsDel, unmark)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return leftovers{}, classify(err, ctx)
		}
	}
	return left, nil
}

// copiesOf says which of these messages one of the mailboxes named for them has a copy of. It stops at the first without
// one that decides for all. Of those in first a copy is not expected, and only what the server's search names is read. The
// source is selected before and after; its messages keep their numbers.
func copiesOf(client *imapclient.Client, source messageKey, places map[goimap.UID][]string, first goimap.UIDSet, listed []*goimap.ListData, decides func(goimap.UID) bool) (map[goimap.UID]bool, error) {
	var set goimap.UIDSet
	for uid := range places {
		set.AddNum(uid)
	}
	items, err := client.Fetch(set, copyOptions).Collect()
	if isRefusedCommand(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found := map[goimap.UID]bool{}
	open, messages := source.mailbox, uint32(0)
	for _, item := range items {
		id := mail.ParseHeader(item.FindBodySection(headerSection)).MessageID
		// What broke off together went to one mailbox: the one open since the last find is asked first.
		names := places[item.UID]
		if slices.Contains(names, open) {
			names = append([]string{open}, names...)
		}
		for i, mailbox := range names {
			if id == "" || mailbox == "" || mailbox == source.mailbox || slices.Contains(names[:i], mailbox) || showsOthers(listed, mailbox) {
				continue
			}
			if mailbox != open {
				open = ""
				selected, err := client.Select(mailbox, &goimap.SelectOptions{ReadOnly: true}).Wait()
				if isRefusedCommand(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				open, messages = mailbox, selected.NumMessages
			}
			newest := uint32(newestToLookThrough)
			if first.Contains(item.UID) {
				newest = 0
			}
			held, err := selectedHolds(client, messages, newest, id, copyOptions, func(other *imapclient.FetchMessageBuffer) bool { return isCopy(item, other) })
			if err != nil && !isRefusedCommand(err) {
				return nil, err
			}
			if held {
				found[item.UID] = true
				break
			}
		}
		if !found[item.UID] && decides(item.UID) {
			break
		}
	}
	selected, err := client.Select(source.mailbox, nil).Wait()
	if err == nil && selected.UIDValidity != source.validity {
		err = newError(CodeProtocol, "mailbox uidvalidity changed; sync before retrying")
	}
	return found, err
}

// copyOptions asks for what isCopy compares. FLAGS is there for QQ, as in fetchItems.
var copyOptions = &goimap.FetchOptions{
	UID: true, Flags: true, RFC822Size: true, InternalDate: true, BodySection: []*goimap.FetchItemBodySection{headerSection},
}

// isCopy reports whether two messages are one, copied. A Message-ID does not say so by itself: scanners, network drives
// and scheduled scripts give every mail the same one, and last week's in the trash was taken for a copy of today's, which
// was then erased without having been copied. COPY keeps the header, the size and the time of arrival. From a server
// that does not keep them, a second copy is the worst that comes of it. A copy b that is itself marked deleted is on its
// way out, and holds nothing for the message a: unless a is marked as well, for COPY takes the mark along.
func isCopy(a, b *imapclient.FetchMessageBuffer) bool {
	return (!slices.Contains(b.Flags, goimap.FlagDeleted) || slices.Contains(a.Flags, goimap.FlagDeleted)) && a.RFC822Size > 0 && a.RFC822Size == b.RFC822Size && !a.InternalDate.IsZero() && a.InternalDate.Equal(b.InternalDate) &&
		bytes.Equal(a.FindBodySection(headerSection), b.FindBodySection(headerSection))
}

// showsOthers reports a mailbox that only shows what is in the others, such as all mail or the flagged. A message found
// there is no copy, and leaves it when it leaves its own mailbox.
func showsOthers(listed []*goimap.ListData, name string) bool {
	for _, box := range listed {
		if box.Mailbox != name {
			continue
		}
		var attributes []string
		for _, attribute := range box.Attrs {
			if strings.EqualFold(string(attribute), string(goimap.MailboxAttrFlagged)) {
				return true
			}
			attributes = append(attributes, string(attribute))
		}
		role, mode := provider.ClassifyMailbox(name, attributes)
		return role == "archive" && mode == "lazy"
	}
	return false
}
