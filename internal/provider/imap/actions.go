package imap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// User-initiated operations on existing mail: flags, archive, and bulk mark-read.

// onMessageConn runs fn against the command connection of whichever account owns
// messageID, holding the foreground lock for the duration.
//
// The lock is not a parameter. Every operation on the command connection has to
// choose between rt.lock() and rt.lockBackground(), and a user action waiting on a
// keypress is always the foreground one — picking the background lock here would
// queue the click behind the body-prefetch backlog, which is the minutes-long
// stall this codebase already paid for once. Baking the choice in is what stops a
// new action from getting it wrong.
//
// The two callers that do not use this need something it cannot express:
// fetchBody chooses its lock at runtime from its background flag, and
// FetchAttachment parses the part ID between resolving the runtime and taking the
// lock so a malformed ID fails without touching the connection.
func (s *Supervisor) onMessageConn(ctx context.Context, messageID int64, fn func(*runtime, *imapclient.Client, ports.MessageLocation) error) error {
	location, err := s.repo.MessageLocation(ctx, messageID)
	if err != nil {
		return err
	}
	rt, err := s.runtime(location.Account.ID)
	if err != nil {
		return err
	}
	rt.lock()
	defer rt.unlock()
	client := rt.client.Load()
	if client == nil {
		return ports.Unavailablef("account is offline")
	}
	return fn(rt, client, location)
}

func (s *Supervisor) SetFlags(ctx context.Context, messageID int64, isRead, isStarred *bool) error {
	return s.onMessageConn(ctx, messageID, func(_ *runtime, client *imapclient.Client, location ports.MessageLocation) error {
		// A stale UID here would set \Seen or \Flagged on whichever message now
		// holds that number. Marking mail the user has never opened as read is the
		// one outcome they cannot notice: nothing in the UI distinguishes it from
		// mail they read and forgot, so the message is simply missed. Failing sends
		// the click back as 503 instead.
		if err := selectForStoredUID(client, location.Mailbox, nil); err != nil {
			return err
		}
		uidSet := goimap.UIDSetNum(goimap.UID(location.UID))
		// Ordered on purpose: a map range would emit the two STOREs in a random order,
		// so a provider that only reports the last one, or a test asserting the wire
		// sequence, would see different behaviour run to run.
		for _, update := range []struct {
			flag  goimap.Flag
			value *bool
		}{
			{goimap.FlagSeen, isRead},
			{goimap.FlagFlagged, isStarred},
		} {
			flag, value := update.flag, update.value
			if value == nil {
				continue
			}
			op := goimap.StoreFlagsDel
			if *value {
				op = goimap.StoreFlagsAdd
			}
			if _, err := client.Store(uidSet, &goimap.StoreFlags{Op: op, Silent: true, Flags: []goimap.Flag{flag}}, nil).Collect(); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Supervisor) Archive(ctx context.Context, messageID int64) error {
	return s.onMessageConn(ctx, messageID, func(rt *runtime, client *imapclient.Client, location ports.MessageLocation) error {
		destination, err := s.ensureArchiveMailbox(ctx, rt, client)
		if err != nil {
			return err
		}
		return s.moveToMailbox(ctx, client, messageID, location, destination)
	})
}

// MarkJunk moves a message into the account's junk/spam folder, creating one on
// the provider when the account has none — the same contract as Archive.
func (s *Supervisor) MarkJunk(ctx context.Context, messageID int64) error {
	return s.onMessageConn(ctx, messageID, func(rt *runtime, client *imapclient.Client, location ports.MessageLocation) error {
		destination, err := s.ensureJunkMailbox(ctx, rt, client)
		if err != nil {
			return err
		}
		if destination.ID == location.Mailbox.ID {
			return nil
		}
		return s.moveToMailbox(ctx, client, messageID, location, destination)
	})
}

// MoveToTrash moves a message into the account's trash folder, creating one when
// the account has none. A message already in the trash stays where it is: the
// provider's own expiry, not this call, is what finally removes it.
func (s *Supervisor) MoveToTrash(ctx context.Context, messageID int64) error {
	return s.onMessageConn(ctx, messageID, func(rt *runtime, client *imapclient.Client, location ports.MessageLocation) error {
		destination, err := s.ensureTrashMailbox(ctx, rt, client)
		if err != nil {
			return err
		}
		return s.moveToMailbox(ctx, client, messageID, location, destination)
	})
}

// MoveToMailbox moves a message into another stored folder of the account that
// owns it. A folder of a different account is refused rather than attempted: IMAP
// has no cross-account move, and the stored remote name would be resolved on the
// wrong connection.
func (s *Supervisor) MoveToMailbox(ctx context.Context, messageID, mailboxID int64) error {
	destination, err := s.repo.GetMailbox(ctx, mailboxID)
	if err != nil {
		return err
	}
	return s.onMessageConn(ctx, messageID, func(_ *runtime, client *imapclient.Client, location ports.MessageLocation) error {
		if destination.AccountID != location.Account.ID {
			return ports.Invalidf("mailbox belongs to another account")
		}
		return s.moveToMailbox(ctx, client, messageID, location, destination)
	})
}

func (s *Supervisor) archiveOn(ctx context.Context, rt *runtime, client *imapclient.Client, messageID int64, location ports.MessageLocation) error {
	destination, err := s.ensureArchiveMailbox(ctx, rt, client)
	if err != nil {
		return err
	}
	return s.moveToMailbox(ctx, client, messageID, location, destination)
}

func (s *Supervisor) moveToMailbox(ctx context.Context, client *imapclient.Client, messageID int64, location ports.MessageLocation, destination domain.Mailbox) error {
	if destination.ID == location.Mailbox.ID {
		return nil
	}
	// After a renumber, MOVE or COPY+EXPUNGE on the stored UID would archive — and
	// with the fallback path delete — whichever message now holds that number.
	// Failing is the only honest answer: returning nil would let MoveMessageLocation
	// record the archive locally, so the user sees the message filed while it sits
	// untouched in their inbox on every other client, and some unrelated mail has
	// quietly moved. The error reaches the UI as 503.
	if err := selectForStoredUID(client, location.Mailbox, nil); err != nil {
		return err
	}
	uidSet := goimap.UIDSetNum(goimap.UID(location.UID))
	if client.Caps().Has(goimap.CapMove) {
		data, moveErr := client.Move(uidSet, destination.RemoteName).Wait()
		if moveErr != nil {
			return moveErr
		}
		return s.recordMove(ctx, client, messageID, location, destination, firstDestinationUID(data.DestUIDs))
	}
	// COPY + \Deleted + expunge is the fallback. The expunge is not optional: the
	// local row is dropped from the source mailbox either way, so a message left
	// behind on the server is one the user archived here and still sees in the
	// provider's own web client. QQ advertises neither MOVE nor UIDPLUS on some
	// connections, which is exactly the path that has to remove it.
	uidPlus := client.Caps().Has(goimap.CapUIDPlus)
	if !uidPlus {
		// Without UIDPLUS only a plain EXPUNGE removes the source, and it removes
		// every \Deleted message in the mailbox. When another client has deletes
		// pending, the move is refused before anything is written: refused after
		// the COPY, as it used to be, it left a duplicate in the destination
		// (2026-12-01 R03).
		safe, err := noPendingDeletes(client, 0)
		if err != nil {
			return err
		}
		if !safe {
			return ports.Conflictf("cannot move the message: the mailbox has other messages marked deleted and the provider lacks UIDPLUS")
		}
	}
	copyData, err := client.Copy(uidSet, destination.RemoteName).Wait()
	if err != nil {
		return err
	}
	if _, err = client.Store(uidSet, &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Collect(); err != nil {
		return err
	}
	if uidPlus {
		if _, err = client.UIDExpunge(uidSet).Collect(); err != nil {
			return err
		}
	} else {
		// Asked again just before the EXPUNGE: another client may have marked mail
		// deleted since the first check, and EXPUNGE would make that permanent as a
		// side effect of this move. Then the flag set here is taken back and the
		// move reported as not done; the copy already made stays in the
		// destination. One round trip of exposure remains, which no command short
		// of UIDPLUS or MOVE can close.
		safe, err := noPendingDeletes(client, uint32(location.UID))
		if err != nil {
			return err
		}
		if !safe {
			_, _ = client.Store(uidSet, &goimap.StoreFlags{Op: goimap.StoreFlagsDel, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Collect()
			return ports.Conflictf("move left the message in place: another client marked messages deleted meanwhile and the provider lacks UIDPLUS")
		}
		if _, err = client.Expunge().Collect(); err != nil {
			return err
		}
	}
	var destinationUID *uint32
	if copyData != nil {
		destinationUID = firstDestinationUID(copyData.DestUIDs)
	}
	return s.recordMove(ctx, client, messageID, location, destination, destinationUID)
}

// recordMove files the row where the provider just put the message. A server that did
// not say where is asked by Message-ID: left to the destination's next sync, mail older
// than the first import's 30 days was never found in a folder not synced before, and
// was then in no folder at all.
func (s *Supervisor) recordMove(ctx context.Context, client *imapclient.Client, messageID int64, location ports.MessageLocation, destination domain.Mailbox, uid *uint32) error {
	if uid == nil {
		uid = s.findMoved(ctx, client, messageID, destination)
	}
	return s.repo.MoveMessageLocation(ctx, messageID, location.Mailbox.ID, destination.ID, uid)
}

// findMoved returns the UID of a message in the folder it was just moved to, or nil when
// it cannot be told. The move has happened, so nothing here is an error to report. The
// newest match is taken: UIDs only grow, and an older one is a copy that was already
// there. A UID under another UIDVALIDITY than the stored one is no use, because the
// next sync resets the folder.
func (s *Supervisor) findMoved(ctx context.Context, client *imapclient.Client, messageID int64, destination domain.Mailbox) *uint32 {
	message, _, err := s.repo.GetMessage(ctx, messageID)
	if err != nil || message.RFCMessageID == nil {
		return nil
	}
	if err := selectForStoredUID(client, destination, &goimap.SelectOptions{ReadOnly: true}); err != nil {
		return nil
	}
	uids, err := searchMessageID(client, *message.RFCMessageID)
	if err != nil || len(uids) == 0 {
		return nil
	}
	uid := uint32(slices.Max(uids))
	return &uid
}

// noPendingDeletes reports whether the selected mailbox currently holds no
// message flagged \Deleted, which is the precondition for a plain EXPUNGE being
// equivalent to expunging one UID.
//
// It is deliberately conservative: only a search that came back and was empty
// answers true. An error, or a response whose set cannot be read as UIDs, answers
// false, because losing another client's pending deletes is worse than leaving one
// archived message on the server.
//
// own, when not zero, is a UID this caller flagged itself and is allowed in the set.
func noPendingDeletes(client *imapclient.Client, own uint32) (bool, error) {
	data, err := client.UIDSearch(&goimap.SearchCriteria{Flag: []goimap.Flag{goimap.FlagDeleted}}, nil).Wait()
	if err != nil {
		return false, err
	}
	if data.All == nil {
		return true, nil
	}
	set, ok := data.All.(goimap.UIDSet)
	if !ok {
		return false, nil
	}
	// A dynamic set ("*") is a server bug that AllUIDs would panic on; treat it as
	// unknown rather than empty.
	uids, ok := set.Nums()
	if !ok {
		return false, nil
	}
	for _, uid := range uids {
		if uint32(uid) != own || own == 0 {
			return false, nil
		}
	}
	return true, nil
}

// archiveCandidateNames are the mailbox names tried when creating an archive
// folder, in order. Each must classify as the archive role via
// provider.ClassifyMailbox, otherwise the folder would be created and then not
// found. The plain root-level name comes first because that is where a provider
// which allows it puts a real sibling of INBOX.
var archiveCandidateNames = []string{"Archive", "Archives"}

// ensureArchiveMailbox returns the account's archive mailbox, creating one on the
// provider when none exists.
//
// QQ and 163 ship no archive folder and advertise no \Archive special-use
// attribute, so the role was simply absent and every archive attempt failed with
// "archive mailbox is unavailable". Creating the folder is what makes the action
// mean something on those providers, and it is done once: the second call finds
// the role and returns immediately.
//
// The caller must hold the command lock — this issues CREATE and LIST on the
// command connection.
func (s *Supervisor) ensureArchiveMailbox(ctx context.Context, rt *runtime, client *imapclient.Client) (domain.Mailbox, error) {
	if mailbox, err := s.repo.GetMailboxByRole(ctx, rt.account.ID, "archive"); err == nil {
		return mailbox, nil
	} else if !errors.Is(err, ports.ErrNotFound) {
		return domain.Mailbox{}, err
	}
	// The catalog may predate a folder created in another client. Re-list before
	// concluding the account has no archive at all.
	items, err := s.refreshMailboxCatalog(ctx, rt, client)
	if err != nil {
		return domain.Mailbox{}, err
	}
	if mailbox, err := s.repo.GetMailboxByRole(ctx, rt.account.ID, "archive"); err == nil {
		return mailbox, nil
	} else if !errors.Is(err, ports.ErrNotFound) {
		return domain.Mailbox{}, err
	}
	var createErrs []error
	for _, name := range archiveCandidateNames {
		for _, candidate := range archivePaths(name, items) {
			if err := client.Create(candidate, archiveCreateOptions(client)).Wait(); err != nil {
				createErrs = append(createErrs, fmt.Errorf("create %q: %w", candidate, err))
				continue
			}
			slog.Info("created archive mailbox", "account_id", rt.account.ID, "mailbox", candidate)
			// Trust LIST, not the name that was requested: a provider is free to
			// place the folder somewhere else, and the stored remote name has to be
			// the one SELECT and COPY will accept.
			if _, err := s.refreshMailboxCatalog(ctx, rt, client); err != nil {
				return domain.Mailbox{}, err
			}
			if mailbox, err := s.repo.GetMailboxByRole(ctx, rt.account.ID, "archive"); err == nil {
				return mailbox, nil
			}
			return domain.Mailbox{}, fmt.Errorf("created archive mailbox %q but it did not classify as archive", candidate)
		}
	}
	if len(createErrs) > 0 {
		return domain.Mailbox{}, ports.Unavailablef("archive mailbox is unavailable: %w", errors.Join(createErrs...))
	}
	return domain.Mailbox{}, ports.Unavailablef("archive mailbox is unavailable")
}

// archiveCreateOptions asks for the \Archive special-use attribute when the
// provider supports CREATE-SPECIAL-USE, so a server that understands roles
// records this folder as the archive for every other client too. QQ and 163 do
// not advertise it and get a plain CREATE.
func archiveCreateOptions(client *imapclient.Client) *goimap.CreateOptions {
	if !client.Caps().Has(goimap.Cap("CREATE-SPECIAL-USE")) {
		return nil
	}
	return &goimap.CreateOptions{SpecialUse: []goimap.MailboxAttr{goimap.MailboxAttrArchive}}
}

var junkCandidateNames = []string{"Junk", "Spam", "垃圾邮件"}

func (s *Supervisor) ensureJunkMailbox(ctx context.Context, rt *runtime, client *imapclient.Client) (domain.Mailbox, error) {
	return s.ensureRoleMailbox(ctx, rt, client, "junk", junkCandidateNames, goimap.MailboxAttrJunk)
}

// trashCandidateNames must each classify as the trash role, for the same reason
// archiveCandidateNames must classify as archive.
var trashCandidateNames = []string{"Trash", "Deleted Messages", "已删除"}

func (s *Supervisor) ensureTrashMailbox(ctx context.Context, rt *runtime, client *imapclient.Client) (domain.Mailbox, error) {
	return s.ensureRoleMailbox(ctx, rt, client, "trash", trashCandidateNames, goimap.MailboxAttrTrash)
}

// ensureRoleMailbox returns the account's mailbox for role, creating one on the
// provider when none exists. It is the junk and trash form of
// ensureArchiveMailbox: look up the role, re-list once in case another client
// created the folder, and only then CREATE the first candidate name the provider
// accepts, asking for the special-use attribute where CREATE-SPECIAL-USE exists.
//
// The caller must hold the command lock — this issues CREATE and LIST on the
// command connection.
func (s *Supervisor) ensureRoleMailbox(ctx context.Context, rt *runtime, client *imapclient.Client, role string, names []string, attr goimap.MailboxAttr) (domain.Mailbox, error) {
	if mailbox, err := s.repo.GetMailboxByRole(ctx, rt.account.ID, role); err == nil {
		return mailbox, nil
	} else if !errors.Is(err, ports.ErrNotFound) {
		return domain.Mailbox{}, err
	}
	items, err := s.refreshMailboxCatalog(ctx, rt, client)
	if err != nil {
		return domain.Mailbox{}, err
	}
	if mailbox, err := s.repo.GetMailboxByRole(ctx, rt.account.ID, role); err == nil {
		return mailbox, nil
	} else if !errors.Is(err, ports.ErrNotFound) {
		return domain.Mailbox{}, err
	}
	var createErrs []error
	for _, name := range names {
		for _, candidate := range archivePaths(name, items) {
			if err := client.Create(candidate, specialUseCreateOptions(client, attr)).Wait(); err != nil {
				createErrs = append(createErrs, fmt.Errorf("create %q: %w", candidate, err))
				continue
			}
			slog.Info("created "+role+" mailbox", "account_id", rt.account.ID, "mailbox", candidate)
			if _, err := s.refreshMailboxCatalog(ctx, rt, client); err != nil {
				return domain.Mailbox{}, err
			}
			if mailbox, err := s.repo.GetMailboxByRole(ctx, rt.account.ID, role); err == nil {
				return mailbox, nil
			}
			return domain.Mailbox{}, fmt.Errorf("created %s mailbox %q but it did not classify as %s", role, candidate, role)
		}
	}
	if len(createErrs) > 0 {
		return domain.Mailbox{}, ports.Unavailablef("%s mailbox is unavailable: %w", role, errors.Join(createErrs...))
	}
	return domain.Mailbox{}, ports.Unavailablef("%s mailbox is unavailable", role)
}

func specialUseCreateOptions(client *imapclient.Client, attr goimap.MailboxAttr) *goimap.CreateOptions {
	if !client.Caps().Has(goimap.Cap("CREATE-SPECIAL-USE")) {
		return nil
	}
	return &goimap.CreateOptions{SpecialUse: []goimap.MailboxAttr{attr}}
}

// isNoselect reports whether the provider declared this LIST entry unselectable,
// meaning it names a container for other mailboxes and holds no mail of its own.
//
// Two callers depend on the same answer for opposite reasons: refreshMailboxCatalog
// refuses to store one as a mailbox, and archivePaths looks for one to nest a
// created archive folder under. Sharing the predicate is what keeps those two from
// disagreeing about what a container is.
func isNoselect(item *goimap.ListData) bool {
	return slices.Contains(item.Attrs, goimap.MailboxAttrNoSelect)
}

// archivePaths returns where to try creating an archive folder called name: at
// the root first, then under each \Noselect container the provider exposes.
//
// QQ accepts both, but a provider that only allows user folders beneath a
// container ("其他文件夹" on QQ, "[Gmail]" on Gmail) rejects the root-level CREATE,
// and the nested path is the one that works there. \Noselect is the server's own
// statement that a folder holds only children, which is why the attribute is used
// rather than guessing from the stored role — a top-level folder the user created
// for their own mail must never become the archive's parent.
func archivePaths(name string, items []*goimap.ListData) []string {
	paths := []string{name}
	for _, item := range items {
		// No delimiter means the server exposes no hierarchy under this name, so
		// there is no child path to build even though it is a container.
		if item.Delim == 0 || !isNoselect(item) {
			continue
		}
		paths = append(paths, item.Mailbox+string(item.Delim)+name)
	}
	return paths
}

// SetSeenBulk adds \Seen to many messages, grouped so each account's command
// connection is taken once. It returns the message IDs the provider accepted so
// the caller only writes through the rows that really changed remotely.
//
// Failures are per account: one offline mailbox must not discard the flags that
// other accounts already stored.
func (s *Supervisor) SetSeenBulk(ctx context.Context, messageIDs []int64) ([]int64, error) {
	locations, err := s.repo.MessageLocations(ctx, messageIDs)
	if err != nil {
		return nil, err
	}
	groups := make(map[int64]map[int64][]ports.MessageLocation)
	for _, location := range locations {
		byMailbox := groups[location.Account.ID]
		if byMailbox == nil {
			byMailbox = make(map[int64][]ports.MessageLocation)
			groups[location.Account.ID] = byMailbox
		}
		byMailbox[location.Mailbox.ID] = append(byMailbox[location.Mailbox.ID], location)
	}
	done := make([]int64, 0, len(locations))
	var failures []error
	for accountID, byMailbox := range groups {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		updated, err := s.setSeenAccount(ctx, accountID, byMailbox)
		done = append(done, updated...)
		if err != nil {
			failures = append(failures, fmt.Errorf("account %d: %w", accountID, err))
		}
	}
	return done, errors.Join(failures...)
}

// setSeenAccount holds one account's command lock for the duration of one
// mailbox at a time, not for the whole account. The 5s inbox probe and the
// IDLE-driven sync contend for the same lock, so a slow mailbox (large chunk,
// network latency) cannot block the new-mail path for the rest of the
// account. The lock is released and re-taken per mailbox; the IMAP connection
// itself is shared and stays put.
func (s *Supervisor) setSeenAccount(ctx context.Context, accountID int64, byMailbox map[int64][]ports.MessageLocation) ([]int64, error) {
	rt, err := s.runtime(accountID)
	if err != nil {
		return nil, err
	}
	done := make([]int64, 0)
	var failures []error
	for _, group := range byMailbox {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		rt.lock()
		client := rt.client.Load()
		if client == nil {
			rt.unlock()
			return nil, ports.Unavailablef("account is offline")
		}
		// Per mailbox, not per account: one renumbered folder must not discard the
		// flags the other folders already stored. Skipping leaves these ids out of
		// done, which is what stops the caller writing the rows read locally — a
		// mark-all-read that silently hid unopened mail would be indistinguishable
		// from one that worked.
		if err := selectForStoredUID(client, group[0].Mailbox, nil); err != nil {
			failures = append(failures, fmt.Errorf("select %q: %w", group[0].Mailbox.RemoteName, err))
			rt.unlock()
			continue
		}
		for start := 0; start < len(group); start += bulkFlagChunk {
			end := min(start+bulkFlagChunk, len(group))
			chunk := group[start:end]
			uids := make([]goimap.UID, len(chunk))
			for index, location := range chunk {
				uids[index] = goimap.UID(location.UID)
			}
			store := &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagSeen}}
			if _, err := client.Store(goimap.UIDSetNum(uids...), store, nil).Collect(); err != nil {
				failures = append(failures, err)
				continue
			}
			for _, location := range chunk {
				done = append(done, location.MessageID)
			}
		}
		rt.unlock()
	}
	return done, errors.Join(failures...)
}

func firstDestinationUID(set goimap.NumSet) *uint32 {
	uids, ok := set.(goimap.UIDSet)
	if !ok {
		return nil
	}
	values, ok := uids.Nums()
	if !ok || len(values) == 0 {
		return nil
	}
	value := uint32(values[0])
	return &value
}
