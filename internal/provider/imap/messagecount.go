package imap

import (
	"fmt"
	"slices"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// How many messages a mailbox holds is the second sign that it moved, beside UIDNEXT. UIDNEXT alone is enough on a
// server that keeps it up to date; QQ has been seen answering with an old one while the mailbox went on filling, and
// mail then waited for the next rebuild of the connection (commandRefreshInterval). The counts live in memory only: a
// new process begins with a full sync, which is what they are measured against.

// mailboxCount is what the last look at a mailbox counted.
type mailboxCount struct {
	// selected is what SELECT said at the last completed sync.
	selected uint32
	// status is what STATUS said when it differed and a sync has followed since, so that a server whose two answers
	// never agree is not synced again on every probe.
	status    uint32
	hasStatus bool
}

func (s *Supervisor) countOf(mailboxID int64) (mailboxCount, bool) {
	value, ok := s.counts.Load(mailboxID)
	count, valid := value.(mailboxCount)
	return count, ok && valid
}

// countMoved reports whether STATUS counts other messages than the last look did. A server that leaves the count out,
// and a mailbox this process has not synced yet, have nothing to compare.
func (s *Supervisor) countMoved(mailboxID int64, messages *uint32) bool {
	count, known := s.countOf(mailboxID)
	if !known || messages == nil || *messages == count.selected {
		return false
	}
	return !count.hasStatus || *messages != count.status
}

// noteSelected records what a completed sync found.
func (s *Supervisor) noteSelected(mailboxID int64, messages uint32) {
	count, _ := s.countOf(mailboxID)
	count.selected = messages
	s.counts.Store(mailboxID, count)
}

// noteStatus records a STATUS count that a sync has answered.
func (s *Supervisor) noteStatus(mailboxID int64, messages *uint32) {
	if count, known := s.countOf(mailboxID); known && messages != nil {
		count.status, count.hasStatus = *messages, true
		s.counts.Store(mailboxID, count)
	}
}

// searchPastUIDNext looks for mail above the cursor that the server's UIDNEXT does not account for: found is what
// the search up to UIDNEXT came back with, and the mailbox grew by more than that. It asks up to "*", which a server
// with nothing newer answers with its last message, so what is not above the cursor is left out.
func (s *Supervisor) searchPastUIDNext(client *imapclient.Client, mailboxID int64, lastUID uint32, messages uint32, found []goimap.UID) ([]goimap.UID, error) {
	count, known := s.countOf(mailboxID)
	if !known || uint64(messages) <= uint64(count.selected)+uint64(len(found)) {
		return found, nil
	}
	set, _ := incrementalUIDRange(lastUID, 0)
	result, err := client.UIDSearch(&goimap.SearchCriteria{UID: []goimap.UIDSet{set}}, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("uid search past uidnext: %w", err)
	}
	uids := slices.DeleteFunc(result.AllUIDs(), func(uid goimap.UID) bool { return uint32(uid) <= lastUID })
	return uids, nil
}
