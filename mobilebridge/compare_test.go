package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// comparedMailbox is an INBOX whose answers to SEARCH a test may tamper with, and a record of what was asked.
type comparedMailbox struct {
	*Session
	validity int64
	mu       sync.Mutex
	searches []string
	commands int
	longest  int
	partial  string
	tamper   tamper
}

// tamper turns the right answer to one search ("ALL", "UNSEEN", "SEEN"…) into the one the server gives.
type tamper func(keys string, answer goimap.UIDSet) (goimap.UIDSet, error)

// Write receives the server's traffic, both ways; the client's commands are what counts here.
func (m *comparedMailbox) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lines := strings.Split(m.partial+string(p), "\r\n")
	m.partial = lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		fields := strings.SplitN(line, " ", 3)
		if len(fields) > 1 && strings.HasPrefix(fields[0], "T") && !slices.Contains([]string{"OK", "NO", "BAD"}, fields[1]) {
			m.commands++
			m.longest = max(m.longest, len(line))
		}
	}
	return len(p), nil
}

type tamperedSession struct {
	imapserver.Session
	mailbox *comparedMailbox
}

func (s *tamperedSession) Search(
	kind imapserver.NumKind, criteria *goimap.SearchCriteria, options *goimap.SearchOptions,
) (*goimap.SearchData, error) {
	keys := "ALL"
	for _, flag := range criteria.Flag {
		keys = strings.ToUpper(strings.TrimPrefix(string(flag), "\\"))
	}
	for _, flag := range criteria.NotFlag {
		keys = "UN" + strings.ToUpper(strings.TrimPrefix(string(flag), "\\"))
	}
	data, err := s.Session.Search(kind, criteria, options)
	if err != nil {
		return nil, err
	}
	s.mailbox.mu.Lock()
	s.mailbox.searches = append(s.mailbox.searches, keys)
	change := s.mailbox.tamper
	s.mailbox.mu.Unlock()
	if set, ok := data.All.(goimap.UIDSet); ok && change != nil {
		if data.All, err = change(keys, set); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// startComparedMailbox serves an INBOX with one message for each entry, carrying those flags. UIDs count from 1.
func startComparedMailbox(t *testing.T, messages [][]goimap.Flag) *comparedMailbox {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	backend.AddUser(user)
	for _, flags := range messages {
		if _, err := user.Append("INBOX", bytes.NewReader([]byte("Subject: x\r\n\r\n")), &goimap.AppendOptions{Flags: flags}); err != nil {
			t.Fatal(err)
		}
	}
	mailbox := &comparedMailbox{}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &tamperedSession{Session: backend.NewSession(), mailbox: mailbox}, nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true, DebugWriter: mailbox,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = listener.Close(); <-served; _ = server.Close() })
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit",
	}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	mailbox.Session = session
	mailbox.validity = actionValidity(t, session)
	return mailbox
}

// answers sets how the server answers searches from now on, and forgets what it was asked so far.
func (m *comparedMailbox) answers(change tamper) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tamper, m.searches, m.commands, m.longest = change, nil, 0, 0
}

func (m *comparedMailbox) asked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.searches)
}

func (m *comparedMailbox) expunge(t *testing.T, uids ...goimap.UID) {
	t.Helper()
	if _, err := m.client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	flags := &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}
	for part := range slices.Chunk(uids, 500) {
		if err := m.client.Store(goimap.UIDSetNum(part...), flags, nil).Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.client.Expunge().Close(); err != nil {
		t.Fatal(err)
	}
}

func (m *comparedMailbox) compare(t *testing.T, cached cachedMessages) cacheDifferences {
	t.Helper()
	request, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := m.CompareCacheJSON("INBOX", m.validity, string(request))
	if err != nil {
		t.Fatal(err)
	}
	var found cacheDifferences
	if err := json.Unmarshal([]byte(answer), &found); err != nil {
		t.Fatal(err)
	}
	return found
}

func uidRange(first, last goimap.UID) []goimap.UID {
	uids := make([]goimap.UID, 0, last-first+1)
	for uid := first; uid <= last; uid++ {
		uids = append(uids, uid)
	}
	return uids
}

// Each kind of change in one answer, in the words the app decodes (CacheComparisonTests reads the same JSON). Nothing
// is said of mail that is as it was cached, or that was never cached.
func TestCompareCacheTellsWhatChanged(t *testing.T) {
	const seen, flagged, answered = goimap.FlagSeen, goimap.FlagFlagged, goimap.FlagAnswered
	mailbox := startComparedMailbox(t, [][]goimap.Flag{
		{seen}, {}, {seen, flagged}, {flagged}, {seen, answered}, {seen}, {}, {seen, flagged}, {flagged},
	})
	mailbox.expunge(t, 6)
	answer, err := mailbox.CompareCacheJSON("INBOX", mailbox.validity,
		`{"uids":[8,1,2,3,4,5,6,7,7],"unread":[1,2],"starred":[1,3],"answered":[2]}`)
	if err != nil {
		t.Fatal(err)
	}
	if answer != `{"missing":[6],"read":[1],"unread":[4,7],"starred":[4,8],"unstarred":[1],"answered":[5]}` {
		t.Fatalf("answer = %s", answer)
	}
	// A cache that agrees costs the list and one search for each mark.
	mailbox.answers(nil)
	found := mailbox.compare(t, cachedMessages{
		UIDs: []goimap.UID{1, 2, 3, 4, 5}, Unread: []goimap.UID{2, 4}, Starred: []goimap.UID{3, 4}, Answered: []goimap.UID{2, 5},
	})
	if len(found.Missing)+len(found.Read)+len(found.Unread)+len(found.Starred)+len(found.Unstarred)+len(found.Answered) != 0 {
		t.Fatalf("differences in a cache that agrees: %+v", found)
	}
	if got := mailbox.asked(); !slices.Equal(got, []string{"ALL", "UNSEEN", "FLAGGED", "ANSWERED"}) {
		t.Fatalf("asked %v", got)
	}

	_, err = mailbox.CompareCacheJSON("INBOX", mailbox.validity+1, `{"uids":[1]}`)
	requireCode(t, err, CodeProtocol)
	for _, bad := range []string{``, `[1]`, `{}`, `{"uids":[]}`, `{"uids":[0,1]}`, `{"uids":[-1]}`, `{"uids":[4294967296]}`} {
		_, err := mailbox.CompareCacheJSON("INBOX", mailbox.validity, bad)
		requireCode(t, err, CodeInvalidArgument)
	}
	tooMany, _ := json.Marshal(cachedMessages{UIDs: uidRange(1, maxComparedUIDs+1)})
	_, err = mailbox.CompareCacheJSON("INBOX", mailbox.validity, string(tooMany))
	requireCode(t, err, CodeInvalidArgument)
}

// An answer to one search never changes a mark by itself. "No unread mail" is what a folder read to the end gives, and
// also what a server gives that left something out; the opposite search tells the two apart.
func TestCompareCacheChangesNoMarkOnOneAnswer(t *testing.T) {
	const seen, flagged = goimap.FlagSeen, goimap.FlagFlagged
	mailbox := startComparedMailbox(t, [][]goimap.Flag{{seen, flagged}, {}, {flagged}, {seen}, {seen}})
	// As the server has it.
	agreeing := cachedMessages{UIDs: uidRange(1, 5), Unread: []goimap.UID{2, 3}, Starred: []goimap.UID{1, 3}}
	// Everything the other way round.
	opposed := cachedMessages{UIDs: uidRange(1, 5), Unread: []goimap.UID{1, 4, 5}, Starred: []goimap.UID{2, 4, 5}}
	marks := func(found cacheDifferences) int {
		return len(found.Read) + len(found.Unread) + len(found.Starred) + len(found.Unstarred) + len(found.Answered)
	}

	for name, change := range map[string]tamper{
		"leaves everything out of the searches for a mark": func(keys string, answer goimap.UIDSet) (goimap.UIDSet, error) {
			if keys != "ALL" {
				return goimap.UIDSet{}, nil
			}
			return answer, nil
		},
		"leaves the unread and the starred out": func(keys string, answer goimap.UIDSet) (goimap.UIDSet, error) {
			if keys == "UNSEEN" || keys == "FLAGGED" {
				return goimap.UIDSet{}, nil
			}
			return answer, nil
		},
		"passes over every key and lists the folder": func(string, goimap.UIDSet) (goimap.UIDSet, error) {
			return goimap.UIDSet{{Start: 1, Stop: 5}}, nil
		},
	} {
		mailbox.answers(change)
		if found := mailbox.compare(t, agreeing); marks(found) != 0 || len(found.Missing) != 0 {
			t.Errorf("a server that %s changed marks: %+v", name, found)
		}
	}
	// Half of a list: what is left of it is believed, the rest is not taken for read.
	mailbox.answers(func(keys string, answer goimap.UIDSet) (goimap.UIDSet, error) {
		if keys == "UNSEEN" {
			return goimap.UIDSetNum(2), nil
		}
		return answer, nil
	})
	half := mailbox.compare(t, cachedMessages{UIDs: uidRange(1, 5), Unread: []goimap.UID{3, 4}, Starred: []goimap.UID{1, 3}})
	if !slices.Equal(half.Unread, []goimap.UID{2}) || !slices.Equal(half.Read, []goimap.UID{4}) {
		t.Errorf("half a list: %+v", half)
	}

	// What really changed is told, also when one answer is rightly empty: everything read, no star left.
	mailbox.answers(nil)
	found := mailbox.compare(t, opposed)
	if !slices.Equal(found.Read, []goimap.UID{1, 4, 5}) || !slices.Equal(found.Unread, []goimap.UID{2, 3}) ||
		!slices.Equal(found.Starred, []goimap.UID{1, 3}) || !slices.Equal(found.Unstarred, []goimap.UID{2, 4, 5}) {
		t.Errorf("the reverse of the server: %+v", found)
	}
	found = mailbox.compare(t, cachedMessages{UIDs: []goimap.UID{4, 5}, Unread: []goimap.UID{4, 5}, Starred: []goimap.UID{4}})
	if !slices.Equal(found.Read, []goimap.UID{4, 5}) || !slices.Equal(found.Unstarred, []goimap.UID{4}) {
		t.Errorf("all read, none starred: %+v", found)
	}
}

// A server that will not search this way is told apart from one that is busy and from a lost connection: only the
// first has the app read the headers instead.
func TestCompareCacheSaysWhenTheServerWillNotSearch(t *testing.T) {
	mailbox := startComparedMailbox(t, [][]goimap.Flag{{goimap.FlagSeen}, {}})
	refusal := &goimap.Error{Type: goimap.StatusResponseTypeBad, Text: "unknown search key"}
	for _, sc := range []struct {
		name  string
		keys  string
		reply *goimap.Error
		want  string
	}{
		{"does not know the key", "UNSEEN", refusal, CodeUnsupported},
		{"refuses to list UIDs", "ALL", &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: "SEARCH failed"}, CodeUnsupported},
		{"does not know the opposite", "SEEN", refusal, CodeUnsupported},
		{"is busy", "FLAGGED", &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeUnavailable}, CodeNetwork},
	} {
		mailbox.answers(func(keys string, answer goimap.UIDSet) (goimap.UIDSet, error) {
			if keys == sc.keys {
				return nil, sc.reply
			}
			return answer, nil
		})
		_, err := mailbox.CompareCacheJSON("INBOX", mailbox.validity, `{"uids":[1,2],"unread":[1,2]}`)
		var bridge *BridgeError
		if !errors.As(err, &bridge) || bridge.Code != sc.want {
			t.Errorf("a server that %s: %v, want %s", sc.name, err, sc.want)
		}
	}
	mailbox.answers(nil)
	found := mailbox.compare(t, cachedMessages{UIDs: []goimap.UID{1, 2}, Unread: []goimap.UID{1, 2}})
	if !slices.Equal(found.Read, []goimap.UID{1}) {
		t.Errorf("the session after the refusals: %+v", found)
	}
	_ = mailbox.Close()
	_, err := mailbox.CompareCacheJSON("INBOX", mailbox.validity, `{"uids":[1]}`)
	requireCode(t, err, CodeCanceled)
}

// 30,000 cached messages of a folder most of whose numbers have no mail any more: three comparisons of a few short
// commands each.
func TestCompareCacheOfALargeFolder(t *testing.T) {
	const numbers = 45_000
	messages := make([][]goimap.Flag, numbers)
	var cached, unread, gone []goimap.UID
	for i := range messages {
		uid := goimap.UID(i + 1)
		if uid%3 == 0 {
			gone = append(gone, uid) // left long ago, not cached either
			continue
		}
		cached = append(cached, uid)
		if uid%10 == 0 {
			unread = append(unread, uid)
		} else {
			messages[i] = []goimap.Flag{goimap.FlagSeen}
		}
	}
	mailbox := startComparedMailbox(t, messages)
	mailbox.expunge(t, append(gone, 299, 44_000)...)
	mailbox.answers(nil)
	started := time.Now()
	var missing []goimap.UID
	parts := 0
	for part := range slices.Chunk(cached, maxComparedUIDs) {
		found := mailbox.compare(t, cachedMessages{UIDs: part, Unread: unread})
		if len(found.Read)+len(found.Unread)+len(found.Starred)+len(found.Unstarred)+len(found.Answered) != 0 {
			t.Fatalf("marks changed: %d read, %d unread", len(found.Read), len(found.Unread))
		}
		missing = append(missing, found.Missing...)
		parts++
	}
	if len(cached) != 30_000 || parts != 3 || !slices.Equal(missing, []goimap.UID{299, 44_000}) {
		t.Fatalf("%d cached in %d parts, missing %v", len(cached), parts, missing)
	}
	if mailbox.commands != parts*5 {
		t.Errorf("%d commands, want SELECT and four searches for each part", mailbox.commands)
	}
	if mailbox.longest > 8192 {
		t.Errorf("a command line of %d bytes", mailbox.longest)
	}
	t.Logf("compared in %v", time.Since(started))
}

func TestSearchRangesCoverEveryMessageWithinTheLimit(t *testing.T) {
	for _, sc := range []struct {
		name string
		uids []goimap.UID
		want string
	}{
		{"one", []goimap.UID{7}, "7"},
		{"a run", uidRange(5, 9), "5:9"},
		{"fewer gaps than ranges", []goimap.UID{1, 2, 5, 9, 10}, "1:2,5,9:10"},
		// Three ranges at most: the two widest gaps split, the narrow ones are covered.
		{"more gaps than ranges", []goimap.UID{1, 3, 5, 100, 102, 5000}, "1:5,100:102,5000"},
		// Equal gaps are no reason to split at some of them only.
		{"equal gaps", []goimap.UID{2, 4, 6, 8, 10, 12}, "2:12"},
	} {
		if got := searchRanges(sc.uids, 3).String(); got != sc.want {
			t.Errorf("%s: %s, want %s", sc.name, got, sc.want)
		}
	}
	// Whatever is cached, every message is covered, and the line stays short even with the longest numbers.
	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		uids := make([]goimap.UID, 0, 2000)
		next := uint32(4_000_000_000)
		for range 1 + random.IntN(2000) {
			next += 1 + uint32(random.IntN(1+random.IntN(400)))
			uids = append(uids, goimap.UID(next))
		}
		set := searchRanges(uids, maxSearchRanges)
		if len(set) > maxSearchRanges || len("T1234 UID SEARCH UID  UNANSWERED")+len(set.String()) > 8192 {
			t.Fatalf("%d ranges, %d bytes", len(set), len(set.String()))
		}
		for _, uid := range uids {
			if !set.Contains(uid) {
				t.Fatalf("%d is not covered", uid)
			}
		}
	}
}
