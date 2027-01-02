package mail

import (
	"bufio"
	"bytes"
	"net/mail"
	"strings"
	"time"

	"github.com/emersion/go-message/textproto"
)

// Header is read from the whole header block an IMAP list fetch asks for as
// BODY.PEEK[HEADER], in place of the server-built ENVELOPE. Both shortcuts the
// protocol offers failed against QQ:
//
//   - ENVELOPE makes the server re-quote every header value, and QQ sends a
//     Message-ID such as <id."user@example.cn"@host> with its inner quotes
//     unescaped. The strict parser stops at the first one and go-imap closes
//     the connection on any parse error, so the same message failed every
//     sync and blocked the mailbox.
//   - HEADER.FIELDS would cut the bytes down, but go-imap always sends the
//     field names as quoted strings, and QQ answers every quoted name with an
//     empty header.
//
// The whole header arrives as a literal with a byte count, so nothing in it
// depends on the server's quoting or field matching.
// Header is the list-level metadata of one message. Message IDs are bare, without angle brackets, the way IMAP ENVELOPE
// reports them, so callers that switched from ENVELOPE keep the same strings.
type Header struct {
	Date time.Time
	// Received is when the server the message was read from took it in: the date of the topmost Received line, zero
	// when there is none.
	Received  time.Time
	Subject   string
	From      []*mail.Address
	Sender    []*mail.Address
	ReplyTo   []*mail.Address
	To        []*mail.Address
	CC        []*mail.Address
	BCC       []*mail.Address
	MessageID string
	InReplyTo []string
	// Bulk marks mail sent to a list or by a machine rather than written to the reader: it carries List-Id or
	// List-Unsubscribe, Precedence bulk/list/junk, or Auto-Submitted other than "no" (RFC 2369, 2919, 3834).
	Bulk bool
	// AutoReply marks a machine's answer to a message, such as an out-of-office note (isAutoReply). A person's answer
	// through a mailing list is Bulk but not this.
	AutoReply bool
	// Category is the inbox category the header puts the message in: CategoryPrimary (""), CategorySubscription or
	// CategoryNotification (headerCategory).
	Category string
	// AsksReceipt is whom the message asks to tell once it was read (receiptRequest); never nil.
	AsksReceipt []string
	// Report is ReportReceipt or ReportDelivery when the header says that the message is one, empty for a letter. A receipt
	// can also show only in the body (ReportFromMessage).
	Report string
	// Copied says that NexusMail put the mail into this mailbox from another one of the person's (CopyHeader).
	Copied bool
}

// CopyHeader is the field a mail has that NexusMail copied from one mailbox of the person's into another. The copy has the original's
// Message-ID, sender, subject and date, so nothing else tells the two apart.
const CopyHeader = "X-NexusMail-Copy"

// ParseHeader reads a raw header block. It never fails: a field that does not
// parse is left empty or recovered as far as it can be, because one malformed
// header must not keep a message out of the list.
func ParseHeader(raw []byte) Header {
	// A header section normally ends with the empty line; a server that trims
	// it would otherwise make the reader report EOF for the last field.
	if !bytes.HasSuffix(raw, []byte("\r\n\r\n")) && !bytes.HasSuffix(raw, []byte("\n\n")) {
		raw = append(append([]byte(nil), raw...), "\r\n\r\n"...)
	}
	fields, _ := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	result := Header{
		Subject:   decodeHeader(fields.Get("Subject")),
		From:      lenientAddressList(fields.Get("From")),
		Sender:    lenientAddressList(fields.Get("Sender")),
		ReplyTo:   lenientAddressList(fields.Get("Reply-To")),
		To:        lenientAddressList(fields.Get("To")),
		CC:        lenientAddressList(fields.Get("Cc")),
		BCC:       lenientAddressList(fields.Get("Bcc")),
		MessageID: firstMsgID(fields.Get("Message-Id")),
		InReplyTo: msgIDList(fields.Get("In-Reply-To")),
		Bulk:      isBulk(fields),
		AutoReply: isAutoReply(fields),

		AsksReceipt: receiptRequest(fields),
		Report:      headerReport(fields),
		Copied:      fields.Has(CopyHeader),
	}
	from := ""
	if len(result.From) > 0 {
		from = result.From[0].Address
	}
	result.Category = headerCategory(fields, from)
	if date, err := mail.ParseDate(strings.TrimSpace(fields.Get("Date"))); err == nil {
		result.Date = date
	}
	received := fields.Get("Received")
	if date, err := mail.ParseDate(strings.TrimSpace(received[strings.LastIndex(received, ";")+1:])); err == nil {
		result.Received = date
	}
	return result
}

// isFromList reports the headers of a mailing list or of a bulk sender. A machine that writes to one person has none.
func isFromList(fields textproto.Header) bool {
	if fields.Has("List-Id") || fields.Has("List-Unsubscribe") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(fields.Get("Precedence"))) {
	case "bulk", "list", "junk":
		return true
	}
	return false
}

func isBulk(fields textproto.Header) bool {
	if isFromList(fields) {
		return true
	}
	submitted := strings.ToLower(strings.TrimSpace(fields.Get("Auto-Submitted")))
	return submitted != "" && submitted != "no"
}

// isAutoReply reports whether a machine answered another message: Auto-Submitted says auto-replied (RFC 3834), or it has
// one of the older fields vacation programs write. "auto-generated" does not count: help desks send what a person wrote
// that way.
func isAutoReply(fields textproto.Header) bool {
	if fields.Has("X-Autoreply") || fields.Has("X-Autorespond") || fields.Has("X-Autoreply-From") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(fields.Get("Precedence")), "auto_reply") {
		return true
	}
	submitted := strings.ToLower(fields.Get("Auto-Submitted"))
	// Parameters and comments may follow the keyword.
	if end := strings.IndexAny(submitted, ";("); end >= 0 {
		submitted = submitted[:end]
	}
	return strings.TrimSpace(submitted) == "auto-replied"
}

// lenientAddressList parses an address header, falling back to one address at
// a time when the list as a whole is malformed. Mail from bulk senders often
// carries one bad entry, and dropping the whole From for it would show the
// message with no sender.
func lenientAddressList(value string) []*mail.Address {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	// Made readable as a whole: one name of a few raw bytes says less about its charset than the list does.
	value = readableText(value)
	if list, err := parseAddressList(value); err == nil {
		return list
	}
	var list []*mail.Address
	for _, part := range strings.Split(value, ",") {
		if address, err := parseAddressList(part); err == nil {
			list = append(list, address...)
			continue
		}
		if address := bareAddress(part); address != nil {
			list = append(list, address)
		}
	}
	return list
}

// bareAddress recovers user@host from text the address parser rejected,
// keeping whatever precedes an angle-bracketed address as the display name.
func bareAddress(value string) *mail.Address {
	value = strings.TrimSpace(value)
	name := ""
	if open := strings.LastIndex(value, "<"); open >= 0 {
		if end := strings.Index(value[open:], ">"); end > 0 {
			name = strings.Trim(strings.TrimSpace(value[:open]), `"`)
			value = value[open+1 : open+end]
		}
	}
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, " \t<>") || !strings.Contains(value, "@") {
		return nil
	}
	return &mail.Address{Name: decodeHeader(name), Address: value}
}

// msgIDList splits a Message-ID style header into bare IDs. It only relies on
// the angle brackets, so an ID whose local part is a quoted string — legal in
// RFC 5322 and what started this file — survives intact.
func msgIDList(value string) []string {
	var ids []string
	for {
		open := strings.Index(value, "<")
		if open < 0 {
			break
		}
		end := strings.Index(value[open:], ">")
		if end < 0 {
			break
		}
		if id := strings.TrimSpace(value[open+1 : open+end]); id != "" {
			ids = append(ids, id)
		}
		value = value[open+end+1:]
	}
	if len(ids) == 0 {
		if id := strings.TrimSpace(value); id != "" && !strings.ContainsAny(id, " \t") {
			ids = append(ids, id)
		}
	}
	return ids
}

func firstMsgID(value string) string {
	if ids := msgIDList(value); len(ids) > 0 {
		return ids[0]
	}
	return ""
}
