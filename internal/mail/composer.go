package mail

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// headerFoldOctets is the RFC 5322 §2.1.1 recommended line length, CRLF excluded.
// Folding here rather than at the 998-octet SMTP hard limit leaves room for an
// MTA to rewrite or re-encode a header without pushing it over the line that
// RFC 5321 §4.5.3.1.6 refuses.
const headerFoldOctets = 78

// headerLineHardOctets is the RFC 5321 §4.5.3.1.6 ceiling. A line that cannot
// be folded below it is still emitted, because dropping a Message-ID or a
// References token would silently break threading; that case is the caller's
// to avoid, not this writer's to invent a fold point for.
const headerLineHardOctets = 998

type OutgoingAttachment struct {
	Filename    string
	ContentType string
	Data        io.Reader
	// ContentID marks an image the HTML body shows through "cid:". With an
	// HTML body it travels inline inside multipart/related; without one it is
	// an ordinary attachment.
	ContentID string
}

type Outgoing struct {
	MessageID string
	From      mail.Address
	To        []mail.Address
	CC        []mail.Address
	BCC       []mail.Address
	Subject   string
	BodyText  string
	// BodyHTML, when set, is sent as the multipart/alternative sibling of
	// BodyText, which stays the plain-text rendition.
	BodyHTML     string
	InReplyTo    string
	References   []string
	ExtraHeaders map[string]string // whitelist: X-NexusMail-Loop, Auto-Submitted
	Attachments  []OutgoingAttachment
	// Draft composes a copy for the Drafts mailbox rather than for delivery: recipients may be missing, and Bcc is
	// written into the header, because a draft is read back by the author's other devices, never sent as is.
	Draft bool
	// WriteBCC writes the Bcc header into a message for delivery too: Microsoft Graph's sendMail takes the
	// recipients from the headers and strips Bcc from the copies it delivers.
	WriteBCC bool
	// DraftRich, for a draft only, is the app's formatting record, written base64-encoded into X-NexusMail-Rich.
	DraftRich string
	// DraftQuote, for a draft only, says where the original under an answer begins, in X-NexusMail-Quote: digits and spaces.
	DraftQuote string
	// ReplyTo is where answers go when that is not From; nil for the usual case.
	ReplyTo *mail.Address
	// Important marks the message as one that should not wait: Importance (RFC 2156) and the older X-Priority, which each half of
	// the mail programs reads.
	Important bool
	// CalendarReply is an iCalendar REPLY to a meeting invitation (iMIP, RFC 6047): it travels as the
	// "text/calendar; method=REPLY" alternative after the text, where Outlook, Google and Apple calendars look for
	// it. The caller has checked it; a draft never carries one.
	CalendarReply string
	// Receipt makes the message a read receipt (receiptEntity): BodyText is its words, and of the rest only the addresses,
	// the subject and the ids are used. Its References names the message that was read. No In-Reply-To: with one it would
	// count as an answer. A draft never is one.
	Receipt *OutgoingReceipt
	// Date is when the message was sent, for a copy composed later; zero is now.
	Date time.Time
}

func Compose(input Outgoing) ([]byte, error) {
	if input.From.Address == "" || (!input.Draft && len(input.To)+len(input.CC)+len(input.BCC) == 0) {
		return nil, errors.New("sender and at least one recipient are required")
	}
	var output bytes.Buffer
	date := input.Date
	if date.IsZero() {
		date = time.Now()
	}
	writeHeader(&output, "Date", date.Format(time.RFC1123Z))
	writeHeader(&output, "Message-ID", BracketID(input.MessageID))
	writeHeader(&output, "From", input.From.String())
	if input.ReplyTo != nil {
		writeHeader(&output, "Reply-To", input.ReplyTo.String())
	}
	writeHeader(&output, "To", joinAddresses(input.To))
	if len(input.CC) > 0 {
		writeHeader(&output, "Cc", joinAddresses(input.CC))
	}
	if (input.Draft || input.WriteBCC) && len(input.BCC) > 0 {
		writeHeader(&output, "Bcc", joinAddresses(input.BCC))
	}
	writeHeader(&output, "Subject", encodeUnstructured(input.Subject))
	writeHeader(&output, "MIME-Version", "1.0")
	if input.InReplyTo != "" {
		writeHeader(&output, "In-Reply-To", BracketID(input.InReplyTo))
	}
	if input.Receipt != nil && !input.Draft {
		writeHeader(&output, "References", BracketID(input.Receipt.OriginalMessageID))
		// So that nothing answers it, and other programs know it for a machine's (RFC 3834).
		writeHeader(&output, "Auto-Submitted", "auto-replied")
	} else if len(input.References) > 0 {
		references := make([]string, len(input.References))
		for i, id := range input.References {
			references[i] = BracketID(id)
		}
		writeHeader(&output, "References", strings.Join(references, " "))
	}
	if input.Draft && input.DraftRich != "" {
		// Base64 in 64-character words, so the header folds at the spaces between them; the reader drops the spaces.
		encoded := base64.StdEncoding.EncodeToString([]byte(input.DraftRich))
		words := make([]string, 0, len(encoded)/64+1)
		for len(encoded) > 64 {
			words, encoded = append(words, encoded[:64]), encoded[64:]
		}
		writeHeader(&output, "X-NexusMail-Rich", strings.Join(append(words, encoded), " "))
	}
	if input.Draft {
		writeHeader(&output, "X-NexusMail-Quote", input.DraftQuote)
	}
	if input.Important && input.Receipt == nil {
		writeHeader(&output, "Importance", "high")
		writeHeader(&output, "X-Priority", "1 (Highest)")
	}
	for key, val := range input.ExtraHeaders {
		if strings.EqualFold(key, "X-NexusMail-Loop") || strings.EqualFold(key, "Auto-Submitted") {
			writeHeader(&output, key, val)
		}
	}
	// The shape grows only as far as the content needs: text/plain alone;
	// multipart/alternative once there is HTML; multipart/related around the
	// HTML for its inline images; multipart/mixed around all of it for files.
	var inline, files []entity
	for _, attachment := range input.Attachments {
		if attachment.ContentID != "" && input.BodyHTML != "" {
			inline = append(inline, attachmentEntity(attachment, true))
		} else {
			files = append(files, attachmentEntity(attachment, false))
		}
	}
	alternatives := []entity{textEntity("plain", input.BodyText)}
	if input.BodyHTML != "" {
		html := textEntity("html", input.BodyHTML)
		if len(inline) > 0 {
			html = multipartEntity("related", map[string]string{"type": "text/html"}, append([]entity{html}, inline...))
		}
		alternatives = append(alternatives, html)
	}
	if input.CalendarReply != "" && !input.Draft {
		alternatives = append(alternatives, calendarReplyEntity(input.CalendarReply))
	}
	body := alternatives[0]
	if len(alternatives) > 1 {
		body = multipartEntity("alternative", nil, alternatives)
	}
	if len(files) > 0 {
		body = multipartEntity("mixed", nil, append([]entity{body}, files...))
	}
	if input.Receipt != nil && !input.Draft {
		body = receiptEntity(input.BodyText, *input.Receipt)
	}
	writeHeader(&output, "Content-Type", body.header.Get("Content-Type"))
	writeHeader(&output, "Content-Transfer-Encoding", body.header.Get("Content-Transfer-Encoding"))
	output.WriteString("\r\n")
	if err := body.write(&output); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// entity is one MIME part: its headers and a writer for its body, so nested
// multiparts are streamed rather than assembled in memory.
type entity struct {
	header textproto.MIMEHeader
	write  func(io.Writer) error
}

func textEntity(subtype, value string) entity {
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", fmt.Sprintf(`text/%s; charset="UTF-8"`, subtype))
	header.Set("Content-Transfer-Encoding", "quoted-printable")
	return entity{header: header, write: func(writer io.Writer) error {
		writeQuotedPrintable(writer, value)
		return nil
	}}
}

// calendarReplyEntity is base64, so the calendar's own CRLF line ends and folding reach the reader unchanged.
func calendarReplyEntity(ics string) entity {
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", mime.FormatMediaType("text/calendar", map[string]string{"charset": "UTF-8", "method": "REPLY"}))
	header.Set("Content-Transfer-Encoding", "base64")
	return entity{header: header, write: func(writer io.Writer) error {
		encoder := base64.NewEncoder(base64.StdEncoding, &lineWriter{writer: writer})
		if _, err := io.WriteString(encoder, ics); err != nil {
			_ = encoder.Close()
			return err
		}
		return encoder.Close()
	}}
}

func attachmentEntity(attachment OutgoingAttachment, inline bool) entity {
	header := textproto.MIMEHeader{}
	filename := filepath.Base(attachment.Filename)
	disposition := "attachment"
	if inline {
		disposition = "inline"
		header.Set("Content-ID", "<"+headerSanitizer.Replace(attachment.ContentID)+">")
	}
	header.Set("Content-Type", formatPartType(attachment.ContentType, filename))
	header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	header.Set("Content-Transfer-Encoding", "base64")
	return entity{header: header, write: func(writer io.Writer) error {
		encoder := base64.NewEncoder(base64.StdEncoding, &lineWriter{writer: writer})
		if _, err := io.Copy(encoder, attachment.Data); err != nil {
			_ = encoder.Close()
			return err
		}
		return encoder.Close()
	}}
}

func multipartEntity(subtype string, params map[string]string, parts []entity) entity {
	boundary := multipart.NewWriter(io.Discard).Boundary()
	values := map[string]string{"boundary": boundary}
	for key, value := range params {
		values[key] = value
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", mime.FormatMediaType("multipart/"+subtype, values))
	return entity{header: header, write: func(writer io.Writer) error {
		multipartWriter := multipart.NewWriter(writer)
		if err := multipartWriter.SetBoundary(boundary); err != nil {
			return err
		}
		for _, part := range parts {
			partWriter, err := multipartWriter.CreatePart(part.header)
			if err != nil {
				return err
			}
			if err := part.write(partWriter); err != nil {
				return err
			}
		}
		return multipartWriter.Close()
	}}
}

// headerSanitizer removes both CR and LF from a header value. Stripping CR alone
// was not enough: MTAs and most parsers accept a bare LF as a line terminator, so
// an embedded "\n" splits the header exactly as CRLF would and injects whatever
// follows it. The guarantee has to be made here rather than inherited from the
// callers that happen to Q-encode or otherwise neutralise their values — reply
// threading feeds In-Reply-To and References straight from remote message
// headers, which is precisely the untrusted case.
var headerSanitizer = strings.NewReplacer("\r", "", "\n", "")

// BracketID is a Message-ID as a header spells it, in angle brackets. Reading a message gives the bare id, so an id
// may come here either way: a reply to a message we had read named its parent without them, which a strict client does
// not thread, and the copy of a draft of ours did not match its row (2026-12-28 B-01).
func BracketID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "<") {
		return id
	}
	return "<" + id + ">"
}

func writeHeader(writer io.Writer, key, value string) {
	if value == "" {
		return
	}
	_, _ = io.WriteString(writer, foldHeader(key+": "+headerSanitizer.Replace(value)))
	_, _ = io.WriteString(writer, "\r\n")
}

// foldHeader inserts CRLF + SP at RFC 5322 FWS so no physical line exceeds
// headerFoldOctets when a legal break exists. A break is a single SP with a
// non-space on both sides: that is the only transformation that unfolding
// (CRLF + WSP → SP) reconstitutes byte-for-byte. Encoded-words are never cut
// internally because they contain no such space; they fold at the SP that
// already separates adjacent words. Address lists fold at the ", " that
// joinAddresses emits.
func foldHeader(line string) string {
	if len(line) <= headerFoldOctets {
		return line
	}
	var output strings.Builder
	output.Grow(len(line) + 16)
	lineStart := 0
	lastBreak := -1
	for index := range line {
		if index-lineStart >= headerFoldOctets && lastBreak > lineStart {
			output.WriteString(line[lineStart:lastBreak])
			output.WriteString("\r\n")
			lineStart = lastBreak
			lastBreak = -1
		}
		if isFoldPoint(line, index) {
			lastBreak = index
		}
	}
	output.WriteString(line[lineStart:])
	return output.String()
}

func isFoldPoint(line string, index int) bool {
	return index > 0 && index+1 < len(line) && line[index] == ' ' && line[index-1] != ' ' && line[index+1] != ' '
}

// encodeUnstructured Q-encodes a Subject (or any unstructured field). Go's
// WordEncoder leaves a long ASCII run alone, so a 2000-character subject with
// no spaces is one unfoldable token past headerLineHardOctets. Those are
// rewritten as adjacent encoded-words, which foldHeader can then break between.
func encodeUnstructured(value string) string {
	encoded := mime.QEncoding.Encode("UTF-8", value)
	if longestUnfoldableRun(encoded) <= headerLineHardOctets-len("Subject: ") {
		return encoded
	}
	return encodedWords(value)
}

func longestUnfoldableRun(value string) int {
	longest, last := 0, 0
	for index := range value {
		if isFoldPoint(value, index) {
			if run := index - last; run > longest {
				longest = run
			}
			last = index + 1
		}
	}
	if run := len(value) - last; run > longest {
		return run
	}
	return longest
}

// encodedWords emits RFC 2047 B-encoded words even for ASCII. Each word is
// capped at 75 octets (RFC 2047 §2) by packing at most 45 raw bytes, which
// base64-encode to 60 and leave room for the `=?UTF-8?B?...?=` wrapper. Cuts
// fall on rune boundaries so a decoder never sees a torn character.
func encodedWords(value string) string {
	const maxRaw = 45
	var words []string
	for len(value) > 0 {
		cut := maxRaw
		if cut >= len(value) {
			words = append(words, encodedWord(value))
			break
		}
		// Back up to the start of the rune that straddles the cut. A rune is at
		// most 4 octets, so this cannot walk the cut to zero on valid UTF-8; on
		// invalid input it can, and the whole remainder goes in one word rather
		// than looping forever.
		for cut > 0 && !utf8.RuneStart(value[cut]) {
			cut--
		}
		if cut == 0 {
			words = append(words, encodedWord(value))
			break
		}
		words = append(words, encodedWord(value[:cut]))
		value = value[cut:]
	}
	return strings.Join(words, " ")
}

func encodedWord(raw string) string {
	return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(raw)) + "?="
}

// formatPartType builds a Content-Type with a name parameter via
// mime.FormatMediaType so a filename carrying a quote cannot break out of the
// parameter and inject a second filename= that some clients honour over the
// first. Incoming types may already carry parameters (a browser's
// "text/plain; charset=utf-8"), so they are parsed rather than treated as a
// bare type; FormatMediaType rejects a type with a semicolon in it. A type
// that cannot be represented falls back to application/octet-stream so a
// binary attachment is never labelled as text.
func formatPartType(contentType, filename string) string {
	contentType = headerSanitizer.Replace(contentType)
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType == "" {
		mediaType = "application/octet-stream"
		params = map[string]string{}
	}
	if params == nil {
		params = map[string]string{}
	}
	params["name"] = filename
	formatted := mime.FormatMediaType(mediaType, params)
	if formatted == "" {
		return mime.FormatMediaType("application/octet-stream", map[string]string{"name": filename})
	}
	return formatted
}

func writeQuotedPrintable(writer io.Writer, value string) {
	encoder := quotedprintable.NewWriter(writer)
	_, _ = io.WriteString(encoder, strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n"))
	_ = encoder.Close()
}

// WithBcc returns a copy of a composed delivery message with a Bcc header in front, for a submission that takes
// its recipients from the headers rather than an SMTP envelope (the Gmail API, which removes the header before
// delivering and keeps it only in the sender's Sent copy). Without Bcc addresses it returns the message unchanged.
func WithBcc(message []byte, bcc []mail.Address) []byte {
	if len(bcc) == 0 {
		return message
	}
	var output bytes.Buffer
	writeHeader(&output, "Bcc", joinAddresses(bcc))
	output.Write(message)
	return output.Bytes()
}

func joinAddresses(addresses []mail.Address) string {
	values := make([]string, 0, len(addresses))
	for _, address := range addresses {
		values = append(values, address.String())
	}
	return strings.Join(values, ", ")
}

type lineWriter struct {
	writer io.Writer
	column int
}

func (w *lineWriter) Write(input []byte) (int, error) {
	written := 0
	for len(input) > 0 {
		remaining := 76 - w.column
		if remaining == 0 {
			if _, err := io.WriteString(w.writer, "\r\n"); err != nil {
				return written, err
			}
			w.column = 0
			remaining = 76
		}
		chunk := len(input)
		if chunk > remaining {
			chunk = remaining
		}
		n, err := w.writer.Write(input[:chunk])
		written += n
		w.column += n
		input = input[n:]
		if err != nil {
			return written, err
		}
	}
	return written, nil
}
