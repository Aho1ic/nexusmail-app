package mobilebridge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	goimap "github.com/emersion/go-imap/v2"
)

// maxComparedUIDs bounds one comparison; the app cuts a longer cache into several. Ten thousand UIDs are about 70 KB
// in one SEARCH answer.
const maxComparedUIDs = 10_000

// maxSearchRanges bounds how many ranges name the messages of one search. RFC 7162 has clients keep a command line under
// 8192 bytes; this many ranges stay below it, however long the numbers are.
const maxSearchRanges = 350

// cachedMessages is what the app has of one mailbox: the UIDs, and which of those it shows as unread, starred and
// answered.
type cachedMessages struct {
	UIDs     []goimap.UID `json:"uids"`
	Unread   []goimap.UID `json:"unread"`
	Starred  []goimap.UID `json:"starred"`
	Answered []goimap.UID `json:"answered"`
}

// cacheDifferences is what changed about them on the server: gone from its list, read or unread there, starred there
// or not any more, answered there.
type cacheDifferences struct {
	Missing   []goimap.UID `json:"missing"`
	Read      []goimap.UID `json:"read"`
	Unread    []goimap.UID `json:"unread"`
	Starred   []goimap.UID `json:"starred"`
	Unstarred []goimap.UID `json:"unstarred"`
	Answered  []goimap.UID `json:"answered"`
}

// CompareCacheJSON says where the messages the app has cached of one mailbox differ from the server's, without reading
// a header. cachedJSON is {"uids":[…],"unread":[…],"starred":[…],"answered":[…]}, the last three naming some of the
// first; the answer is {"missing","read","unread","starred","unstarred","answered"}, each a list of UIDs. The mailbox
// epoch must match.
//
// It asks with UID SEARCH, which every server answers with a plain list (see newestUIDs for why not FETCH). A server
// that refuses to search that way fails with CodeUnsupported, and the caller reads the headers instead.
//
// Missing is what one answer left out. Servers do answer with part of a list, so the caller has it confirmed before it
// removes anything. Marks are settled here (see compareMark).
func (s *Session) CompareCacheJSON(mailbox string, uidValidity int64, cachedJSON string) (string, error) {
	var cached cachedMessages
	if err := json.Unmarshal([]byte(cachedJSON), &cached); err != nil {
		return "", newError(CodeInvalidArgument, "the cached messages must be lists of UIDs")
	}
	// Ascending: the sets made of them grow at the end then, not in the middle.
	for _, list := range [][]goimap.UID{cached.UIDs, cached.Unread, cached.Starred, cached.Answered} {
		slices.Sort(list)
	}
	uids := slices.Compact(cached.UIDs)
	if len(uids) == 0 || len(uids) > maxComparedUIDs || uids[0] == 0 {
		return "", newError(CodeInvalidArgument, "between 1 and 10000 positive UIDs can be compared at once")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	if err := s.selectForComparison(mailbox, uidValidity); err != nil {
		return "", err
	}
	listed, err := s.searchAmong(uids, goimap.SearchCriteria{})
	if err != nil {
		return "", err
	}
	found := cacheDifferences{Missing: []goimap.UID{}, Answered: []goimap.UID{}}
	var present []goimap.UID
	for _, uid := range uids {
		if listed.Contains(uid) {
			present = append(present, uid)
		} else {
			found.Missing = append(found.Missing, uid)
		}
	}
	seen, flagged, answered := []goimap.Flag{goimap.FlagSeen}, []goimap.Flag{goimap.FlagFlagged}, []goimap.Flag{goimap.FlagAnswered}
	if found.Unread, found.Read, err = s.compareMark(
		present, cached.Unread, goimap.SearchCriteria{NotFlag: seen}, goimap.SearchCriteria{Flag: seen},
	); err != nil {
		return "", err
	}
	if found.Starred, found.Unstarred, err = s.compareMark(
		present, cached.Starred, goimap.SearchCriteria{Flag: flagged}, goimap.SearchCriteria{NotFlag: flagged},
	); err != nil {
		return "", err
	}
	// A reply sent from here marks the message in the app alone, so what the app has marked is not asked about.
	unmarked := slices.DeleteFunc(slices.Clone(present), goimap.UIDSetNum(cached.Answered...).Contains)
	if found.Answered, _, err = s.compareMark(
		unmarked, nil, goimap.SearchCriteria{Flag: answered}, goimap.SearchCriteria{NotFlag: answered},
	); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(found)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// compareMark compares one mark over present: the messages that have it on the server and not among cached, and the
// reverse. has and hasNot are the two opposite searches for it.
//
// One answer is not enough to change a mark by. A server that leaves messages out of a list says of them what it says of
// messages without the mark, and an empty list is what a folder read to the end gives as well; a server that passes over
// a key it does not know lists everything. So the messages whose mark would change are asked for once more, by the
// opposite search, and a mark changes only where exactly one of the two lists the message. Where nothing would change,
// which is nearly always, that costs nothing.
func (s *Session) compareMark(
	present, cached []goimap.UID, has, hasNot goimap.SearchCriteria,
) (gained, lost []goimap.UID, err error) {
	gained, lost = []goimap.UID{}, []goimap.UID{}
	if len(present) == 0 {
		return gained, lost, nil
	}
	listed, err := s.searchAmong(present, has)
	if err != nil {
		return nil, nil, err
	}
	known := goimap.UIDSetNum(cached...)
	var differing []goimap.UID
	for _, uid := range present {
		if listed.Contains(uid) != known.Contains(uid) {
			differing = append(differing, uid)
		}
	}
	if len(differing) == 0 {
		return gained, lost, nil
	}
	opposite, err := s.searchAmong(differing, hasNot)
	if err != nil {
		return nil, nil, err
	}
	for _, uid := range differing {
		switch marked := listed.Contains(uid); {
		case marked == opposite.Contains(uid): // both or neither: the server does not say
		case marked:
			gained = append(gained, uid)
		default:
			lost = append(lost, uid)
		}
	}
	return gained, lost, nil
}

// selectForComparison and searchAmong each run one command under a time limit of its own: together they would not fit
// into one command's on a slow path. The caller holds s.mu.
func (s *Session) selectForComparison(mailbox string, uidValidity int64) error {
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	return s.selectActionMailbox(ctx, mailbox, uidValidity)
}

// searchAmong asks the selected mailbox which of uids (ascending, not empty) meet criteria. The answer may name more:
// messages in between that were not asked about.
func (s *Session) searchAmong(uids []goimap.UID, criteria goimap.SearchCriteria) (goimap.UIDSet, error) {
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	criteria.UID = []goimap.UIDSet{searchRanges(uids, maxSearchRanges)}
	data, err := s.client.UIDSearch(&criteria, nil).Wait()
	if err != nil {
		return nil, searchError(err, ctx)
	}
	found, _ := data.All.(goimap.UIDSet)
	return found, nil
}

// searchError tells a server that will not search this way from a connection that failed or a server that is busy.
func searchError(err error, ctx context.Context) error {
	classified := classify(err, ctx)
	var refused *goimap.Error
	var bridge *BridgeError
	if errors.As(err, &refused) && errors.As(classified, &bridge) && bridge.Code == CodeProtocol {
		return newError(CodeUnsupported, "the server refused the search ("+string(refused.Type)+")")
	}
	return classified
}

// searchRanges names uids (ascending) with at most limit ranges, split at the widest gaps between them. A range also
// covers what lies in between. In mail read page after page those are mostly numbers without a message; around single
// old messages, found by a search, they are messages, and the widest gaps are there.
func searchRanges(uids []goimap.UID, limit int) goimap.UIDSet {
	var gaps []goimap.UID
	for i := 1; i < len(uids); i++ {
		if gap := uids[i] - uids[i-1]; gap > 1 {
			gaps = append(gaps, gap)
		}
	}
	joined := goimap.UID(1) // gaps up to this wide do not split
	if len(gaps) >= limit {
		slices.Sort(gaps)
		joined = gaps[len(gaps)-limit]
	}
	var ranges goimap.UIDSet
	start := 0
	for i := 1; i <= len(uids); i++ {
		if i == len(uids) || uids[i]-uids[i-1] > joined {
			ranges = append(ranges, goimap.UIDRange{Start: uids[start], Stop: uids[i-1]})
			start = i
		}
	}
	return ranges
}
