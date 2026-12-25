package imap

import (
	"log/slog"
	"time"

	"nexusmail/internal/domain"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// The list fetch of new mail, and what it does about a message the server cannot
// hand over: refused with NO, answered in a form the client cannot parse, or
// answered without its header. A pass asks for messages in blocks, so one of them
// used to fail its whole block, and the same block failed again on every pass.

type fetchTroubleKey struct {
	mailboxID     int64
	validity, uid uint32
}

// fetchTrouble is what earlier passes learnt about one message. An entry at all
// means the message is asked for on its own.
type fetchTrouble struct {
	// noStructure is set when the client could not read the answer that included
	// BODYSTRUCTURE.
	noStructure bool
	// failures counts the passes in which even the header alone did not come.
	failures int
}

// fetchNewMessages fetches what ingest needs for uids. held are the messages to ask
// for again on a later pass: the cursor must stay below them.
func (s *Supervisor) fetchNewMessages(client *imapclient.Client, mailbox domain.Mailbox, uids []goimap.UID) (found []*imapclient.FetchMessageBuffer, held []goimap.UID, err error) {
	if len(uids) > 1 && !s.hasFetchTrouble(mailbox, uids) {
		messages, missing, err := fetchHeaders(client, uids, true)
		switch {
		case err == nil:
			found, uids = messages, missing
		case isCommandRefused(err):
			// The connection is still good, so halving finds the message in a few
			// commands where asking for each would take a hundred.
			half := len(uids) / 2
			found, held, err = s.fetchNewMessages(client, mailbox, uids[:half])
			if err != nil {
				return nil, nil, err
			}
			more, moreHeld, err := s.fetchNewMessages(client, mailbox, uids[half:])
			if err != nil {
				return nil, nil, err
			}
			return append(found, more...), append(held, moreHeld...), nil
		case isUnreadableResponse(err):
			// The connection is gone and the error does not say which message it
			// was, so the next connection asks for these one at a time.
			for _, uid := range uids {
				s.fetchTroubles.LoadOrStore(troubleKey(mailbox, uid), fetchTrouble{})
			}
			return nil, nil, err
		default:
			return nil, nil, err
		}
	}
	for _, uid := range uids {
		message, again, err := s.fetchSingleMessage(client, mailbox, uid)
		if err != nil {
			return nil, nil, err
		}
		if again {
			held = append(held, uid)
		} else if message != nil {
			found = append(found, message)
		}
	}
	return found, held, nil
}

// fetchSingleMessage fetches one message, first as every message is fetched and then
// without BODYSTRUCTURE, which is the part servers get wrong: the mail is then stored
// as usual but lists no attachments.
//
// When not even the header comes, again is true for the first passes. After
// maxFetchAttempts of them the message is stored with its date and size only, or left
// out if the server does not say even that. That step is final, so it is taken only
// while the server answers other questions on the same connection: a throttle that
// words its refusal in a way isRateLimited does not know refuses those too.
func (s *Supervisor) fetchSingleMessage(client *imapclient.Client, mailbox domain.Mailbox, uid goimap.UID) (message *imapclient.FetchMessageBuffer, again bool, err error) {
	key := troubleKey(mailbox, uid)
	var trouble fetchTrouble
	if value, ok := s.fetchTroubles.Load(key); ok {
		trouble, _ = value.(fetchTrouble)
	}
	if trouble.failures > maxFetchAttempts {
		// Its date and size could not be read either, and asking cost the connection.
		slog.Warn("message left out, the server's answer for it cannot be read", "account_id", mailbox.AccountID, "mailbox_id", mailbox.ID, "uid", uint32(uid))
		return nil, false, nil
	}
	if trouble.failures < maxFetchAttempts {
		for _, structure := range []bool{true, false} {
			if structure && trouble.noStructure {
				continue
			}
			messages, _, err := fetchHeaders(client, []goimap.UID{uid}, structure)
			if len(messages) > 0 {
				return messages[0], false, nil
			}
			if isUnreadableResponse(err) {
				if structure {
					trouble.noStructure = true
				} else {
					trouble.failures++
				}
				s.fetchTroubles.Store(key, trouble)
				return nil, false, err
			}
			if err != nil && !isCommandRefused(err) {
				return nil, false, err
			}
		}
	}
	bare, err := fetchWithoutHeader(client, uid)
	switch {
	case isUnreadableResponse(err):
		trouble.failures++
		s.fetchTroubles.Store(key, trouble)
		return nil, false, err
	case isCommandRefused(err):
		if err := answersForNeighbour(client, uid); err != nil {
			return nil, false, err
		}
	case err != nil:
		return nil, false, err
	}
	trouble.failures = min(trouble.failures+1, maxFetchAttempts)
	s.fetchTroubles.Store(key, trouble)
	if trouble.failures < maxFetchAttempts {
		return nil, true, nil
	}
	slog.Warn("message header not available from the server", "account_id", mailbox.AccountID, "mailbox_id", mailbox.ID, "uid", uint32(uid), "stored", bare != nil)
	return bare, false, nil
}

// fetchHeaders fetches uids for the list. missing are the ones that came back without
// a header or not at all.
//
// The header section stands in for ENVELOPE: a server that mis-quotes one envelope
// breaks the parser and the connection with it. fillEnvelopes rebuilds the envelope.
func fetchHeaders(client *imapclient.Client, uids []goimap.UID, structure bool) (complete []*imapclient.FetchMessageBuffer, missing []goimap.UID, err error) {
	options := &goimap.FetchOptions{
		UID: true, Flags: true, InternalDate: true, RFC822Size: true,
		BodySection: []*goimap.FetchItemBodySection{envelopeSection},
	}
	if structure {
		options.BodyStructure = &goimap.FetchItemBodyStructure{Extended: true}
	}
	messages, err := client.Fetch(goimap.UIDSetNum(uids...), options).Collect()
	if err != nil {
		return nil, nil, err
	}
	fillEnvelopes(messages)
	have := make(map[goimap.UID]bool, len(messages))
	for _, message := range messages {
		if message.UID != 0 && message.Envelope != nil {
			have[message.UID] = true
			complete = append(complete, message)
		}
	}
	for _, uid := range uids {
		if !have[uid] {
			missing = append(missing, uid)
		}
	}
	return complete, missing, nil
}

// fetchWithoutHeader fetches a message's flags, date and size, or nil when the server
// answers without mentioning it.
func fetchWithoutHeader(client *imapclient.Client, uid goimap.UID) (*imapclient.FetchMessageBuffer, error) {
	messages, err := client.Fetch(goimap.UIDSetNum(uid), &goimap.FetchOptions{UID: true, Flags: true, InternalDate: true, RFC822Size: true}).Collect()
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		if message.UID == uid {
			if message.InternalDate.IsZero() {
				message.InternalDate = time.Now()
			}
			return message, nil
		}
	}
	return nil, nil
}

// answersForNeighbour asks for the flags of the messages beside uid and returns nil
// when the server accepts either request; whether such a message exists does not
// matter. FLAGS goes with UID because QQ answers a UID alone in a form the client
// rejects.
func answersForNeighbour(client *imapclient.Client, uid goimap.UID) error {
	neighbours := []goimap.UID{uid + 1}
	if uid > 1 {
		neighbours = []goimap.UID{uid - 1, uid + 1}
	}
	var err error
	for _, neighbour := range neighbours {
		if _, err = client.Fetch(goimap.UIDSetNum(neighbour), &goimap.FetchOptions{UID: true, Flags: true}).Collect(); err == nil {
			return nil
		}
	}
	return err
}

func troubleKey(mailbox domain.Mailbox, uid goimap.UID) fetchTroubleKey {
	return fetchTroubleKey{mailboxID: mailbox.ID, validity: mailbox.UIDValidity, uid: uint32(uid)}
}

func (s *Supervisor) hasFetchTrouble(mailbox domain.Mailbox, uids []goimap.UID) bool {
	for _, uid := range uids {
		if _, ok := s.fetchTroubles.Load(troubleKey(mailbox, uid)); ok {
			return true
		}
	}
	return false
}

// forgetFetchTrouble drops what is remembered about messages the stored cursor has
// passed. Not before it is stored: a pass that fails later in the mailbox starts over,
// and would run into the same message again.
func (s *Supervisor) forgetFetchTrouble(mailboxID int64, lastUID uint32) {
	s.fetchTroubles.Range(func(key, _ any) bool {
		if known, ok := key.(fetchTroubleKey); ok && known.mailboxID == mailboxID && known.uid <= lastUID {
			s.fetchTroubles.Delete(key)
		}
		return true
	})
}
