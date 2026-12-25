package imap

import (
	netmail "net/mail"
	"strings"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	mailparser "nexusmail/internal/mail"
)

// envelopeSection is the whole header, fetched in place of ENVELOPE; see
// mailparser.Header for why neither ENVELOPE nor HEADER.FIELDS is used.
var envelopeSection = &goimap.FetchItemBodySection{Specifier: goimap.PartSpecifierHeader, Peek: true}

// fillEnvelopes builds each message's Envelope from its fetched header, so
// everything downstream keeps reading fetched.Envelope. A message whose header
// is missing keeps a nil Envelope, which is how fetchNewMessages knows to ask for
// it again.
func fillEnvelopes(messages []*imapclient.FetchMessageBuffer) {
	for _, fetched := range messages {
		if raw := fetched.FindBodySection(envelopeSection); raw != nil {
			fetched.Envelope = headerEnvelope(raw)
		}
	}
}

func headerEnvelope(raw []byte) *goimap.Envelope {
	header := mailparser.ParseHeader(raw)
	return &goimap.Envelope{
		Date: header.Date, Subject: header.Subject,
		From: envelopeAddresses(header.From), Sender: envelopeAddresses(header.Sender),
		ReplyTo: envelopeAddresses(header.ReplyTo), To: envelopeAddresses(header.To),
		Cc: envelopeAddresses(header.CC), Bcc: envelopeAddresses(header.BCC),
		InReplyTo: header.InReplyTo, MessageID: header.MessageID,
	}
}

func envelopeAddresses(list []*netmail.Address) []goimap.Address {
	if len(list) == 0 {
		return nil
	}
	out := make([]goimap.Address, 0, len(list))
	for _, address := range list {
		mailbox, host := address.Address, ""
		if at := strings.LastIndex(mailbox, "@"); at >= 0 {
			mailbox, host = mailbox[:at], mailbox[at+1:]
		}
		out = append(out, goimap.Address{Name: address.Name, Mailbox: mailbox, Host: host})
	}
	return out
}
