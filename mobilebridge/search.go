package mobilebridge

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"nexusmail/internal/searchwords"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// maxSearchQueryBytes bounds the words, and the address, that one search sends to the server; a mail search box never needs more, and
// the server sees the words as typed.
const maxSearchQueryBytes = 256

// searchRequest is what SearchMessagesJSON looks for: every condition that is there has to be met. Words, a person or a size must be: any
// mail, or all unread mail, is nothing to ask a server for.
type searchRequest struct {
	// Words may stand anywhere in a message, each by itself (searchwords.Split).
	Words string `json:"words,omitempty"`
	// Person is a bare address: mail from it, to it, or with a copy for it.
	Person string `json:"person,omitempty"`
	// After is the day of the first mail wanted, and Before that of the last, as "2025-11-01". A server counts days by its own clock, so
	// each is asked for one day wider, and the caller looks at the time of what comes back.
	After  string `json:"after,omitempty"`
	Before string `json:"before,omitempty"`
	Unread bool   `json:"unread,omitempty"`
	// Larger is a size in bytes. With it the largest messages over that size come back, not the newest.
	Larger int64 `json:"larger,omitempty"`
}

// SearchMessagesJSON asks the server for the messages a searchRequest, given as JSON, describes and returns the headers of the newest
// limit of them, newest last like ListMessagesJSON. It finds mail older than the local cache; the caller stores what comes back like
// any other page. The mailbox epoch must match, so results always belong to the cached folder.
func (s *Session) SearchMessagesJSON(mailbox string, uidValidity int64, requestJSON string, limit int) (string, error) {
	var request searchRequest
	if err := json.Unmarshal([]byte(requestJSON), &request); err != nil {
		return "", newError(CodeInvalidArgument, "the search request could not be read")
	}
	criteria, err := searchCriteria(request)
	if err != nil {
		return "", err
	}
	if limit <= 0 || limit > maxListLimit {
		return "", newError(CodeInvalidArgument, "limit must be between 1 and 500")
	}
	// go-imap sends a non-ASCII query as a UTF-8 literal with CHARSET UTF-8.
	var uids []goimap.UID
	if request.Larger > 0 {
		uids, err = s.largestUIDs(mailbox, uidValidity, criteria, request.Larger, limit)
	} else {
		uids, err = s.searchUIDs(mailbox, uidValidity, criteria, limit)
	}
	if err != nil {
		return "", err
	}
	if len(uids) == 0 {
		return "[]", nil
	}
	return s.fetchHeadersJSON(mailbox, uids, false)
}

// largestUIDs finds the largest messages over a size, smallest UID first. The sizes are read here as well: a server that passes over a key
// it does not know lists every message.
func (s *Session) largestUIDs(mailbox string, uidValidity int64, criteria *goimap.SearchCriteria, larger int64, limit int) ([]goimap.UID, error) {
	uids, err := s.searchUIDs(mailbox, uidValidity, criteria, maxComparedUIDs)
	if err != nil || len(uids) == 0 {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	// Another command may have opened another mailbox in between.
	if err := s.selectForComparison(mailbox, uidValidity); err != nil {
		return nil, err
	}
	type sized struct {
		uid  goimap.UID
		size int64
	}
	var found []sized
	for part := range slices.Chunk(uids, maxFetchUIDs) {
		messages, err := s.fetchSizes(part)
		if err != nil {
			return nil, err
		}
		for _, message := range messages {
			if _, asked := slices.BinarySearch(part, message.UID); asked && message.RFC822Size > larger {
				found = append(found, sized{message.UID, message.RFC822Size})
			}
		}
	}
	slices.SortFunc(found, func(a, b sized) int {
		if order := cmp.Compare(b.size, a.size); order != 0 {
			return order
		}
		return cmp.Compare(b.uid, a.uid)
	})
	largest := make([]goimap.UID, 0, min(limit, len(found)))
	for _, message := range found[:min(limit, len(found))] {
		largest = append(largest, message.uid)
	}
	slices.Sort(largest)
	return slices.Compact(largest), nil
}

// fetchSizes runs one command under a time limit of its own. The caller holds s.mu.
func (s *Session) fetchSizes(uids []goimap.UID) ([]*imapclient.FetchMessageBuffer, error) {
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	messages, err := s.client.Fetch(searchRanges(uids, maxSearchRanges), &goimap.FetchOptions{UID: true, RFC822Size: true}).Collect()
	if err != nil {
		return nil, classify(err, ctx)
	}
	return messages, nil
}

func searchCriteria(request searchRequest) (*goimap.SearchCriteria, error) {
	words, person := strings.TrimSpace(request.Words), strings.TrimSpace(request.Person)
	// Unread mail alone only from a day on: some mailboxes have years of it.
	if words == "" && person == "" && request.Larger <= 0 && (!request.Unread || request.After == "") {
		return nil, newError(CodeInvalidArgument, "a search needs words, a person, a size, or unread mail since a day")
	}
	for _, text := range []string{words, person} {
		// What is no UTF-8 did not survive the JSON.
		if len(text) > maxSearchQueryBytes || strings.ContainsFunc(text, unicode.IsControl) {
			return nil, newError(CodeInvalidArgument, "what is searched for must be at most 256 bytes of text")
		}
	}
	criteria := &goimap.SearchCriteria{Text: searchwords.Split(words), Larger: max(request.Larger, 0)}
	if person != "" {
		header := func(key string) goimap.SearchCriteria {
			return goimap.SearchCriteria{Header: []goimap.SearchCriteriaHeaderField{{Key: key, Value: person}}}
		}
		sent := goimap.SearchCriteria{Or: [][2]goimap.SearchCriteria{{header("To"), header("Cc")}}}
		criteria.Or = [][2]goimap.SearchCriteria{{header("From"), sent}}
	}
	day := func(text string, shift int) (time.Time, error) {
		if text == "" {
			return time.Time{}, nil
		}
		date, err := time.Parse(time.DateOnly, text)
		if err != nil {
			return time.Time{}, newError(CodeInvalidArgument, "a day must be written as 2025-11-01")
		}
		return date.AddDate(0, 0, shift), nil
	}
	var err error
	if criteria.Since, err = day(request.After, -1); err != nil {
		return nil, err
	}
	// BEFORE leaves its own day out.
	if criteria.Before, err = day(request.Before, 2); err != nil {
		return nil, err
	}
	if request.Unread {
		criteria.NotFlag = []goimap.Flag{goimap.FlagSeen}
	}
	return criteria, nil
}

// ListFlaggedJSON returns the headers of the newest limit messages the server
// has starred (IMAP SEARCH FLAGGED), newest last like ListMessagesJSON. Stars
// are few and spread over the whole mailbox, so they are asked for directly
// rather than found by paging back through everything else.
func (s *Session) ListFlaggedJSON(mailbox string, uidValidity int64, limit int) (string, error) {
	if limit <= 0 || limit > maxListLimit {
		return "", newError(CodeInvalidArgument, "limit must be between 1 and 500")
	}
	uids, err := s.searchUIDs(mailbox, uidValidity, &goimap.SearchCriteria{Flag: []goimap.Flag{goimap.FlagFlagged}}, limit)
	if err != nil {
		return "", err
	}
	if len(uids) == 0 {
		return "[]", nil
	}
	return s.fetchHeadersJSON(mailbox, uids, false)
}

// maxMessageIDBytes is the longest line a header may have (RFC 5322).
const maxMessageIDBytes = 998

// findMessageLimit bounds the headers FindMessageJSON reads: the server's hits, then the newest messages.
const findMessageLimit = 50

// FindMessageJSON returns the headers of the messages in one mailbox whose Message-ID is exactly messageID, with or
// without its angle brackets, as a JSON array like ListMessagesJSON's; an empty one when there is none. It finds a
// message that was just moved there however old it is. Every hit is confirmed against the message's own header, because
// SEARCH HEADER matches substrings. A server whose header search fails or finds nothing gets its newest messages read
// instead: some providers answer such searches poorly, and a moved message takes the highest UID.
func (s *Session) FindMessageJSON(mailbox string, uidValidity int64, messageID string) (string, error) {
	messageID, ok := bareMessageID(messageID)
	if !ok {
		return "", newError(CodeInvalidArgument, "message id must be 1 to 998 bytes of text")
	}
	found := []MessageInfo{}
	uids, err := s.searchUIDs(mailbox, uidValidity, &goimap.SearchCriteria{
		Header: []goimap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: messageID}},
	}, findMessageLimit)
	if err == nil {
		if found, err = s.headersWithMessageID(mailbox, uids, messageID); err != nil {
			return "", err
		}
	}
	if len(found) == 0 {
		// A dead connection or another epoch fails here again, and is reported.
		if uids, err = s.uidsBefore(mailbox, uidValidity, math.MaxUint32, findMessageLimit); err != nil {
			return "", err
		}
		if found, err = s.headersWithMessageID(mailbox, uids, messageID); err != nil {
			return "", err
		}
	}
	encoded, err := json.Marshal(found)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// bareMessageID takes the angle brackets off a Message-ID; false for one that cannot be put into a search.
func bareMessageID(messageID string) (string, bool) {
	messageID = strings.Trim(strings.TrimSpace(messageID), "<>")
	return messageID, messageID != "" && len(messageID) <= maxMessageIDBytes && utf8.ValidString(messageID) &&
		!strings.ContainsFunc(messageID, unicode.IsControl)
}

const (
	// maxFoundTogether bounds the Message-IDs of one FindMessagesJSON.
	maxFoundTogether = 100
	// maxSearchedTogether and maxSearchedBytes bound those of one of its searches, which stays well below the 8192 bytes a
	// client keeps a command line under (RFC 7162).
	maxSearchedTogether = 25
	maxSearchedBytes    = 4000
)

// FindMessagesJSON is FindMessageJSON for up to a hundred messages, messageIDsJSON a JSON array of their Message-IDs. It is for
// mail that lies in another mailbox and may well not be in this one, so what the search does not name counts as not there: the
// newest messages are not read for it. An ID that cannot be searched for is left out. What the search names and the server does
// not hand over is there with Unavailable set. A server that refuses such a search fails with CodeUnsupported.
func (s *Session) FindMessagesJSON(mailbox string, uidValidity int64, messageIDsJSON string) (string, error) {
	var asked []string
	if err := json.Unmarshal([]byte(messageIDsJSON), &asked); err != nil {
		return "", newError(CodeInvalidArgument, "the message ids must be a list of texts")
	}
	if len(asked) > maxFoundTogether {
		return "", newError(CodeInvalidArgument, "at most 100 messages can be looked for at once")
	}
	var ids []string
	for _, id := range asked {
		if id, ok := bareMessageID(id); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	uids, err := s.uidsWithMessageIDs(mailbox, uidValidity, ids)
	if err != nil {
		return "", err
	}
	// Every hit is confirmed against the message's own header, as there. One whose header the server refuses may be any of
	// those asked for: left out, it would count as not there.
	encoded, err := s.fetchHeadersJSON(mailbox, uids, true)
	if err != nil {
		return "", err
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(encoded), &rows); err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	rows = slices.DeleteFunc(rows, func(row MessageInfo) bool {
		return !row.Unavailable && !slices.ContainsFunc(ids, func(id string) bool { return sameMessageID(row.MessageID, id) })
	})
	found, err := json.Marshal(rows)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(found), nil
}

// uidsWithMessageIDs searches a mailbox for several Message-IDs with as few commands as keep each at a safe length.
func (s *Session) uidsWithMessageIDs(mailbox string, uidValidity int64, ids []string) ([]goimap.UID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	if err := s.selectForComparison(mailbox, uidValidity); err != nil {
		return nil, err
	}
	search := func(ids []string) ([]goimap.UID, error) {
		ctx, cancel := s.operationContext(nil)
		defer cancel()
		criteria := anyMessageID(ids)
		found, err := s.client.UIDSearch(&criteria, nil).Wait()
		if err != nil {
			return nil, searchError(err, ctx)
		}
		return found.AllUIDs(), nil
	}
	var uids []goimap.UID
	for len(ids) > 0 {
		count, size := 1, len(ids[0])
		for count < len(ids) && count < maxSearchedTogether && size+len(ids[count]) <= maxSearchedBytes {
			size += len(ids[count])
			count++
		}
		found, err := search(ids[:count])
		if err != nil {
			return nil, err
		}
		uids = append(uids, found...)
		ids = ids[count:]
	}
	slices.Sort(uids)
	uids = slices.Compact(uids)
	return uids[max(0, len(uids)-maxListLimit):], nil
}

// anyMessageID matches a message with any of these Message-IDs. IMAP's OR takes two keys, so they are halved: a chain would
// nest one level for each.
func anyMessageID(ids []string) goimap.SearchCriteria {
	if len(ids) == 1 {
		return goimap.SearchCriteria{Header: []goimap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: ids[0]}}}
	}
	half := len(ids) / 2
	return goimap.SearchCriteria{Or: [][2]goimap.SearchCriteria{{anyMessageID(ids[:half]), anyMessageID(ids[half:])}}}
}

func (s *Session) headersWithMessageID(mailbox string, uids []goimap.UID, messageID string) ([]MessageInfo, error) {
	encoded, err := s.fetchHeadersJSON(mailbox, uids, false)
	if err != nil {
		return nil, err
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(encoded), &rows); err != nil {
		return nil, newError(CodeInternal, err.Error())
	}
	return slices.DeleteFunc(rows, func(row MessageInfo) bool { return !sameMessageID(row.MessageID, messageID) }), nil
}

func (s *Session) searchUIDs(mailbox string, uidValidity int64, criteria *goimap.SearchCriteria, limit int) ([]goimap.UID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	if err := s.selectActionMailbox(ctx, mailbox, uidValidity); err != nil {
		return nil, err
	}
	found, err := s.client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, classify(err, ctx)
	}
	uids := found.AllUIDs()
	slices.Sort(uids)
	if len(uids) > limit {
		uids = uids[len(uids)-limit:]
	}
	return uids, nil
}
