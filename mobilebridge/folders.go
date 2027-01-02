package mobilebridge

import (
	"errors"
	"strings"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// listAllOptions asks for every mailbox's special-use flags (RFC 6154) when the server can return them. A plain LIST
// may leave \Sent, \Trash and the rest out, and then a folder named in the account's language ("Gesendet",
// "Corbeille") is recognized neither by the app nor by the role lookups here. RETURN (SPECIAL-USE) is LIST-EXTENDED
// syntax, so both capabilities are required; any other server gets the plain LIST it always got.
func listAllOptions(client *imapclient.Client) *goimap.ListOptions {
	caps := client.Caps()
	if caps.Has(goimap.CapSpecialUse) && caps.Has(goimap.CapListExtended) {
		return &goimap.ListOptions{ReturnSpecialUse: true}
	}
	return nil
}

// MailboxMissing asks about one mailbox the folder list left out (STATUS, which leaves the open mailbox open): a LIST can
// be incomplete, and what is not in it is gone only once the server says so of that very name. True for that answer
// alone. A server that is busy, refuses for another reason or is lost is an error: it said nothing about the mailbox.
// The self-hosted server asks the same way (isMissingMailbox in internal/provider/imap/errors.go).
func (s *Session) MailboxMissing(mailbox string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return false, err
	}
	if mailbox == "" {
		return false, newError(CodeInvalidArgument, "mailbox is required")
	}
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	_, err := s.client.Status(mailbox, &goimap.StatusOptions{UIDValidity: true}).Wait()
	if err == nil {
		return false, nil
	}
	var answer *goimap.Error
	if isRefusedCommand(err) && errors.As(err, &answer) && answer.Type == goimap.StatusResponseTypeNo {
		switch answer.Code {
		case goimap.ResponseCodeNonExistent, goimap.ResponseCodeTryCreate:
			return true, nil
		case "":
			// Many servers send no code with it. NetEase's "Unsafe Login" has none either, and is about the account.
			if !strings.Contains(strings.ToLower(answer.Text), "login") {
				return true, nil
			}
		}
	}
	return false, classify(err, ctx)
}
