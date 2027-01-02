package mobilebridge

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// The list fetch, and what it does about a message the server cannot hand over: refused with NO, or answered in a form
// the client cannot read. A page is asked for in one command, so one such message used to fail its whole page, and the
// same page again on every sync: no new mail came until the message had left it. internal/provider/imap/fetchnew.go
// does the same for the self-hosted server. The app writes down what was left out and asks for it again by its number
// (RefusedMail), so that a message refused for a moment is not lost once the listings have gone past it.

// messageKey names a message for as long as its mailbox keeps its numbers.
type messageKey struct {
	host, username, mailbox string
	validity                uint32
	uid                     goimap.UID
}

// fetchTroubles remembers, for the life of the process, the messages that did not come with the rest. One the server
// refused is among them, so that the next listing does not look for it again by halves. So is every message of an answer
// the client could not read: that ends the connection and does not say which message it was about.
var fetchTroubles = struct {
	sync.Mutex
	known map[messageKey]fetchTrouble
}{known: map[messageKey]fetchTrouble{}}

type fetchTrouble struct {
	// unreadable is how often it was the message's own answer that could not be read.
	unreadable int
	// refused is how often the server said no to the message, and again when a listing asks for it the next time.
	refused int
	again   time.Time
}

// refusalWaits is how long a refused message is left alone after each refusal. A server that cannot read one message for
// a moment, an hour or a night hands it over in the end; one that never will has cost a few commands, and none after
// that. RefusedMail.waits in the app is the same for mail no listing names any more.
var refusalWaits = []time.Duration{2 * time.Second, time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

const (
	// maxUnreadableAnswers is how many connections one message may cost when it is asked for alone. The first is lost to
	// the page it stood in, so the mailbox moves on after three.
	maxUnreadableAnswers = 2
	// maxFetchTroubles bounds what is remembered. A page holds at most maxFetchUIDs.
	maxFetchTroubles = 10_000
)

// isDue reports whether a listing asks for a refused message now.
func (t fetchTrouble) isDue() bool {
	return t.refused <= len(refusalWaits) && !time.Now().Before(t.again)
}

func (s *Session) messageKey(mailbox string, uid goimap.UID) messageKey {
	return messageKey{host: s.config.Host, username: s.config.Username, mailbox: mailbox, validity: s.opened.validity, uid: uid}
}

func (s *Session) trouble(mailbox string, uid goimap.UID) (trouble fetchTrouble, known bool) {
	fetchTroubles.Lock()
	defer fetchTroubles.Unlock()
	trouble, known = fetchTroubles.known[s.messageKey(mailbox, uid)]
	return trouble, known
}

// changeTrouble changes what is remembered of these messages, which is nothing before the first time.
func (s *Session) changeTrouble(mailbox string, uids []goimap.UID, change func(*fetchTrouble)) {
	fetchTroubles.Lock()
	defer fetchTroubles.Unlock()
	if len(fetchTroubles.known) > maxFetchTroubles {
		clear(fetchTroubles.known)
	}
	for _, uid := range uids {
		trouble := fetchTroubles.known[s.messageKey(mailbox, uid)]
		change(&trouble)
		fetchTroubles.known[s.messageKey(mailbox, uid)] = trouble
	}
}

func (s *Session) forgetTrouble(mailbox string, uids []goimap.UID) {
	fetchTroubles.Lock()
	defer fetchTroubles.Unlock()
	for _, uid := range uids {
		delete(fetchTroubles.known, s.messageKey(mailbox, uid))
	}
}

// headerSection is the whole header. It stands in for ENVELOPE and also carries Content-Type for the attachment hint;
// see mail.Header for why neither ENVELOPE nor HEADER.FIELDS works against QQ.
var headerSection = &goimap.FetchItemBodySection{Specifier: goimap.PartSpecifierHeader, Peek: true}

// pageFetch is what one listing has found out on the way.
type pageFetch struct {
	// split is set when the rows did not come from one command, and so not in order.
	split bool
	// answered is a message whose header the server gave, zero before there is one.
	answered goimap.UID
	// proved is set once it gave another one's after it had refused the first.
	proved bool
}

func (p *pageFetch) note(items []*imapclient.FetchMessageBuffer) {
	if len(items) > 0 {
		p.answered = items[len(items)-1].UID
	}
}

// fetchHeaderRows fetches the list metadata of uids in the open mailbox. A message the server no longer has is absent;
// one it has and does not hand over comes back with nothing but its UID and Unavailable. byNumber says that the caller
// named the messages itself: then those are asked for again which a listing leaves alone (refusalWaits), and those the
// mailbox may have lost are looked up. The caller holds s.mu.
func (s *Session) fetchHeaderRows(mailbox string, uids []goimap.UID, byNumber bool) ([]MessageInfo, error) {
	var together, again, alone, given []goimap.UID
	for _, uid := range uids {
		switch trouble, known := s.trouble(mailbox, uid); {
		case !known:
			together = append(together, uid)
		case trouble.unreadable >= maxUnreadableAnswers:
			given = append(given, uid)
		case trouble.refused == 0:
			alone = append(alone, uid)
		case byNumber || trouble.isDue():
			again = append(again, uid)
		default:
			given = append(given, uid)
		}
	}
	page := &pageFetch{split: len(again) > 0 || len(alone) > 0 || len(given) > 0}
	rows, err := s.fetchTogether(mailbox, together, page)
	if err != nil {
		return nil, err
	}
	// The refused by themselves, so that the rest is not halved for them, and each of the others alone.
	for _, uids := range append([][]goimap.UID{again}, slices.Collect(slices.Chunk(alone, 1))...) {
		more, err := s.fetchTogether(mailbox, uids, page)
		if err != nil {
			return nil, err
		}
		rows = append(rows, more...)
	}
	if len(given) > 0 {
		left := given
		if byNumber {
			if left, err = s.stillThere(given); err != nil {
				return nil, err
			}
		}
		for _, uid := range left {
			rows = append(rows, unavailable(uid))
		}
	}
	if page.split {
		slices.SortFunc(rows, func(a, b MessageInfo) int { return cmp.Compare(a.UID, b.UID) })
	}
	if rows == nil {
		rows = []MessageInfo{} // never null in the JSON
	}
	return rows, nil
}

func unavailable(uid goimap.UID) MessageInfo { return MessageInfo{UID: int64(uid), Unavailable: true} }

// fetchTogether fetches uids with one command. A refused one is halved: the connection is still good, and halving finds
// the message in a few commands where asking for each would take two hundred.
func (s *Session) fetchTogether(mailbox string, uids []goimap.UID, page *pageFetch) ([]MessageInfo, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	items, raw, err := s.fetchItems(goimap.UIDSetNum(uids...), true)
	switch {
	case err == nil:
		page.note(items)
		s.forgetTrouble(mailbox, uids)
		return messageInfos(items), nil
	case isUnreadableAnswer(raw):
		s.changeTrouble(mailbox, uids, func(trouble *fetchTrouble) {
			// Asked for alone from now on.
			trouble.refused = 0
			if len(uids) == 1 {
				trouble.unreadable++
			}
		})
		return nil, err
	case !isRefusedCommand(raw):
		return nil, err
	}
	page.split = true
	if len(uids) == 1 {
		return s.refused(mailbox, uids[0], page, err)
	}
	half := len(uids) / 2
	rows, err := s.fetchTogether(mailbox, uids[:half], page)
	if err != nil {
		return nil, err
	}
	more, err := s.fetchTogether(mailbox, uids[half:], page)
	if err != nil {
		return nil, err
	}
	return append(rows, more...), nil
}

// refused settles a message whose header the server refused. It is passed by only while the server still hands over
// another one's: a throttle worded in a way isRefusedCommand does not know refuses that too, and so does a server that
// can read no mail for the moment, whose index goes on answering for the flags. Then refusal is what the caller hears.
// Which one is asked for matters: damaged mail lies side by side, and with the two next to it damaged as well the page
// failed as if the server had refused everything.
func (s *Session) refused(mailbox string, uid goimap.UID, page *pageFetch, refusal error) ([]MessageInfo, error) {
	items, raw, err := s.fetchItems(goimap.UIDSetNum(uid), false)
	switch {
	case err == nil && !slices.ContainsFunc(items, func(item *imapclient.FetchMessageBuffer) bool { return item.UID == uid }):
		// Without mention of it, it is gone.
		return nil, nil
	case err != nil && !isRefusedCommand(raw):
		return nil, err
	}
	if !page.proved {
		if err := s.handsOverAnother(uid, page, refusal); err != nil {
			return nil, err
		}
		page.proved = true
	}
	s.changeTrouble(mailbox, []goimap.UID{uid}, func(trouble *fetchTrouble) {
		if trouble.refused < len(refusalWaits) {
			trouble.again = time.Now().Add(refusalWaits[trouble.refused])
		}
		trouble.refused++
	})
	return []MessageInfo{unavailable(uid)}, nil
}

// handsOverAnother returns the refusal when the server hands over no other message's header either.
func (s *Session) handsOverAnother(uid goimap.UID, page *pageFetch, refusal error) error {
	var others []goimap.NumSet
	switch open := s.client.Mailbox(); {
	case page.answered != 0:
		others = append(others, goimap.UIDSetNum(page.answered))
	case open != nil && open.NumMessages > 1:
		for _, place := range []uint32{open.NumMessages, 1, (open.NumMessages + 1) / 2} {
			others = append(others, goimap.SeqSetNum(place))
		}
	default:
		// There is no other. About a number that has no message, the server has nothing to say but that it is done.
		others = append(others, goimap.UIDSetNum(uid+1))
	}
	for _, other := range others {
		items, raw, err := s.fetchItems(other, true)
		if err == nil {
			page.note(items)
			return nil
		}
		if !isRefusedCommand(raw) {
			return err
		}
	}
	return refusal
}

// stillThere names those of uids the mailbox has, for messages that are not asked for any more.
func (s *Session) stillThere(uids []goimap.UID) ([]goimap.UID, error) {
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	found, err := s.client.UIDSearch(&goimap.SearchCriteria{UID: []goimap.UIDSet{goimap.UIDSetNum(uids...)}}, nil).Wait()
	if err != nil {
		return nil, classify(err, ctx)
	}
	return slices.DeleteFunc(found.AllUIDs(), func(uid goimap.UID) bool { return !slices.Contains(uids, uid) }), nil
}

// fetchItems runs one FETCH within the time of one command: with the header, or for the flags alone. FLAGS goes with
// UID because QQ answers a UID by itself in a form the client rejects. It returns an error both as the library gave it
// and as the bridge reports it.
func (s *Session) fetchItems(set goimap.NumSet, header bool) (items []*imapclient.FetchMessageBuffer, raw, err error) {
	// Armed on the socket: the deadline, the session's Close and nothing else can interrupt a command that imapclient is
	// waiting on.
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	options := &goimap.FetchOptions{UID: true, Flags: true}
	if header {
		options.RFC822Size, options.InternalDate = true, true
		options.BodySection = []*goimap.FetchItemBodySection{headerSection}
	}
	items, raw = s.client.Fetch(set, options).Collect()
	return items, raw, classify(raw, ctx)
}

func messageInfos(items []*imapclient.FetchMessageBuffer) []MessageInfo {
	rows := make([]MessageInfo, 0, len(items))
	for _, item := range items {
		raw := item.FindBodySection(headerSection)
		info := MessageInfo{UID: int64(item.UID), SizeBytes: item.RFC822Size, HasAttachments: attachmentHint(raw)}
		for _, flag := range item.Flags {
			switch flag {
			case goimap.FlagSeen:
				info.IsRead = true
			case goimap.FlagFlagged:
				info.IsStarred = true
			case goimap.FlagAnswered:
				info.IsAnswered = true
			default:
				// Keywords are the same in any case (RFC 9051 §2.3.2).
				if strings.EqualFold(string(flag), string(goimap.FlagMDNSent)) {
					info.IsReceiptSent = true
				}
			}
		}
		fillFromHeader(&info, raw)
		info.ArrivedMs = 0 // DateMs says it
		if !item.InternalDate.IsZero() {
			info.DateMs = item.InternalDate.UnixMilli()
		}
		rows = append(rows, info)
	}
	return rows
}

// isRefusedCommand reports whether the server answered one command with NO or BAD for a reason of that command's own:
// not a throttle, a lock or a login that ran out, which would meet the next command as well. SERVERBUG is not among
// those: it is what Dovecot says of one damaged message.
func isRefusedCommand(err error) bool {
	var status *goimap.Error
	if !errors.As(err, &status) || status.Type != goimap.StatusResponseTypeNo && status.Type != goimap.StatusResponseTypeBad {
		return false
	}
	switch status.Code {
	case goimap.ResponseCodeUnavailable, goimap.ResponseCodeInUse, goimap.ResponseCodeLimit,
		goimap.ResponseCodeAuthenticationFailed, goimap.ResponseCodeAuthorizationFailed, goimap.ResponseCodeExpired:
		return false
	}
	text := strings.ToLower(status.Text)
	return !slices.ContainsFunc([]string{
		"system busy", "too many", "rate limit", "rate exceeded", "quota exceeded", "try later", "try again later", "login fail",
	}, func(words string) bool { return strings.Contains(text, words) })
}

// isUnreadableAnswer reports whether the client gave up on what the server sent, as opposed to losing the connection.
// go-imap closes the connection either way and keeps no error type, so its text is all there is to go by. A connection
// that drops in the middle of an answer reports the read error instead and does not match.
func isUnreadableAnswer(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return slices.ContainsFunc([]string{"imapwire: ", "parsing time ", "imapclient: panic reading response"},
		func(words string) bool { return strings.Contains(err.Error(), words) })
}
