package mobilebridge

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	goimap "github.com/emersion/go-imap/v2"
)

// maxSearchQueryBytes bounds what one search sends to the server; a mail
// search box never needs more, and the server sees the words as typed.
const maxSearchQueryBytes = 256

// SearchMessagesJSON asks the server for messages whose headers or body
// contain query (IMAP SEARCH TEXT) and returns the headers of the newest
// limit of them, newest last like ListMessagesJSON. It finds mail older than
// the local cache; the caller stores what comes back like any other page.
// The mailbox epoch must match, so results always belong to the cached folder.
func (s *Session) SearchMessagesJSON(mailbox string, uidValidity int64, query string, limit int) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > maxSearchQueryBytes || !utf8.ValidString(query) || strings.ContainsFunc(query, unicode.IsControl) {
		return "", newError(CodeInvalidArgument, "query must be 1 to 256 bytes of text")
	}
	if limit <= 0 || limit > maxListLimit {
		return "", newError(CodeInvalidArgument, "limit must be between 1 and 500")
	}
	// go-imap sends a non-ASCII query as a UTF-8 literal with CHARSET UTF-8.
	uids, err := s.searchUIDs(mailbox, uidValidity, &goimap.SearchCriteria{Text: []string{query}}, limit)
	if err != nil {
		return "", err
	}
	if len(uids) == 0 {
		return "[]", nil
	}
	return s.fetchHeadersJSON(mailbox, uids)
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
	return s.fetchHeadersJSON(mailbox, uids)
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
