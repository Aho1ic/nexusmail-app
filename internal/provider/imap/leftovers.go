package imap

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"nexusmail/internal/domain"
	mailparser "nexusmail/internal/mail"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// What a move by COPY, STORE \Deleted and EXPUNGE leaves behind when it breaks off
// before its EXPUNGE, and how the next one deals with it.

// maxLeftovers is how many messages marked deleted are looked up before a move is
// made. A broken-off move leaves one; more than this is another client's doing, and
// the lookup would take longer than the user waits.
const maxLeftovers = 20

type leftovers struct {
	// copied says that the destination has the message already: it is only taken out
	// of the source.
	copied bool
	// finish are other messages marked deleted that are safe where they were moved
	// to: an EXPUNGE may take them along.
	finish []goimap.UID
}

// sortLeftovers looks at the messages marked deleted before a move is made without
// MOVE, and refuses it, with nothing written, where an EXPUNGE would erase what
// another client marked.
//
// A mark may also be this server's own, from a move that broke off. Taken for another
// client's it stopped every later archive, delete and move in the mailbox, the second
// try at the same message included. The copy tells them apart: a marked message that is
// in the destination, the archive, the trash or the junk folder as well has been moved
// there, by us or by a client that works the same way, and taking it out of the source
// loses nothing. The message to be moved loses a mark it has before it is copied: the
// copy would carry it along.
//
// The app's engine (mobilebridge/moveuids.go) does the same.
func (s *Supervisor) sortLeftovers(ctx context.Context, client *imapclient.Client, location ports.MessageLocation, destination domain.Mailbox) (leftovers, error) {
	marked, known, err := pendingDeletes(client)
	if err != nil {
		return leftovers{}, err
	}
	own := goimap.UID(location.UID)
	marks := slices.Contains(marked, own)
	others := slices.DeleteFunc(marked, func(uid goimap.UID) bool { return uid == own })
	refused := ports.Conflictf("cannot move the message: the mailbox has other messages marked deleted and the provider lacks UIDPLUS")
	if client.Caps().Has(goimap.CapUIDPlus) {
		others = nil
	} else if !known || len(others) > maxLeftovers {
		return leftovers{}, refused
	}
	var left leftovers
	if !marks && len(others) == 0 {
		return left, nil
	}
	places := []domain.Mailbox{destination}
	if len(others) > 0 {
		for _, role := range []string{"archive", "trash", "junk"} {
			mailbox, err := s.repo.GetMailboxByRole(ctx, location.Account.ID, role)
			if errors.Is(err, ports.ErrNotFound) {
				continue
			}
			if err != nil {
				return leftovers{}, err
			}
			places = append(places, mailbox)
		}
	}
	found, err := copiesOf(client, location.Mailbox, others, places)
	if err != nil {
		return leftovers{}, err
	}
	if len(found) < len(others) {
		return leftovers{}, refused
	}
	left.finish = others
	if marks {
		found, err := copiesOf(client, location.Mailbox, []goimap.UID{own}, places[:1])
		if err != nil {
			return leftovers{}, err
		}
		if left.copied = len(found) > 0; !left.copied {
			return left, markDeleted(client, goimap.StoreFlagsDel, goimap.UIDSetNum(own))
		}
	}
	return left, nil
}

// copiesOf lists those of these messages of source that a folder among places has a copy
// of, and stops at the first that none has. source is selected before and after.
func copiesOf(client *imapclient.Client, source domain.Mailbox, uids []goimap.UID, places []domain.Mailbox) ([]goimap.UID, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	header := &goimap.FetchItemBodySection{Specifier: goimap.PartSpecifierHeader, Peek: true}
	options := &goimap.FetchOptions{UID: true, Flags: true, RFC822Size: true, InternalDate: true, BodySection: []*goimap.FetchItemBodySection{header}}
	items, err := client.Fetch(goimap.UIDSetNum(uids...), options).Collect()
	if isCommandRefused(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// holds reports whether place has the message. A Message-ID does not make a copy by
	// itself: scanners and scheduled scripts give every mail the same one. COPY keeps the
	// header, the size and the time of arrival.
	holds := func(item *imapclient.FetchMessageBuffer, place domain.Mailbox) (bool, error) {
		// All mail only shows what is in the other folders: a message found there is no
		// copy, and leaves it when it leaves its own folder.
		if place.RemoteName == source.RemoteName || place.Role == "archive" && place.SyncMode == "lazy" {
			return false, nil
		}
		raw := item.FindBodySection(header)
		if _, err := client.Select(place.RemoteName, &goimap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
			return false, err
		}
		ids, err := searchMessageID(client, mailparser.ParseHeader(raw).MessageID)
		if err != nil || len(ids) == 0 {
			return false, err
		}
		slices.Sort(ids)
		candidates, err := client.Fetch(goimap.UIDSetNum(ids[max(0, len(ids)-maxLeftovers):]...), options).Collect()
		return slices.ContainsFunc(candidates, func(other *imapclient.FetchMessageBuffer) bool {
			return item.RFC822Size > 0 && item.RFC822Size == other.RFC822Size && !item.InternalDate.IsZero() &&
				item.InternalDate.Equal(other.InternalDate) && bytes.Equal(raw, other.FindBodySection(header))
		}), err
	}
	var found []goimap.UID
	for _, item := range items {
		held := false
		for _, place := range places {
			if held, err = holds(item, place); err != nil && !isCommandRefused(err) {
				return nil, err
			}
			if held {
				break
			}
		}
		if !held {
			break
		}
		found = append(found, item.UID)
	}
	return found, selectForStoredUID(client, source, nil)
}

func markDeleted(client *imapclient.Client, op goimap.StoreFlagsOp, set goimap.UIDSet) error {
	_, err := client.Store(set, &goimap.StoreFlags{Op: op, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Collect()
	return err
}

// pendingDeletes lists the messages of the selected mailbox marked \Deleted, except for
// own. None but own is the precondition for a plain EXPUNGE being equivalent to
// expunging those UIDs.
//
// It is deliberately conservative: known is true only for a search that came back and
// could be read. Losing another client's pending deletes is worse than leaving one
// archived message on the server.
func pendingDeletes(client *imapclient.Client, own ...goimap.UID) (uids []goimap.UID, known bool, err error) {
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
	// A dynamic set ("*") is a server bug that AllUIDs would panic on; treat it as
	// unknown rather than empty.
	uids, ok = set.Nums()
	if !ok {
		return nil, false, nil
	}
	return slices.DeleteFunc(uids, func(uid goimap.UID) bool { return slices.Contains(own, uid) }), true, nil
}
