package mail

import (
	"bufio"
	"bytes"
	"io"
	"mime/quotedprintable"
	"regexp"
	"slices"
	"strings"
	"unicode"

	message "github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

// Read receipts (RFC 8098), from both ends: who asks for one, what a receipt or a bounce that came says, and the
// document of one this app sends (receiptEntity).

// maxReceiptAddresses is as many as one message may go to.
const maxReceiptAddresses = 100

// ReceiptRequest is what a message says of the receipt it wants.
type ReceiptRequest struct {
	// To is whom it asks to tell (receiptRequest); never nil.
	To []string `json:"to"`
	// List: it came through a mailing list or was sent in bulk. Everybody on it would answer, and nobody wants that.
	List bool `json:"list,omitempty"`
}

// ReceiptRequestFromMessage reads the request from a message's outermost header.
func ReceiptRequestFromMessage(raw []byte) ReceiptRequest {
	fields, _ := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	return ReceiptRequest{To: receiptRequest(fields), List: fields.Has("List-Post") || isFromList(fields)}
}

// receiptRequest reads Disposition-Notification-To, else the older X-Confirm-Reading-To: bare addresses, lower case,
// each once. All of them are kept, since several are a reason to look twice. Return-Receipt-To is not among them: with
// Microsoft it asks for a delivery receipt, and nobody wants to know there whether the mail was read. An address counts
// when its name cannot be read.
func receiptRequest(fields textproto.Header) []string {
	addresses := []string{}
	for _, name := range []string{"Disposition-Notification-To", "X-Confirm-Reading-To"} {
		for field := fields.FieldsByKey(name); field.Next(); {
			for _, one := range lenientAddressList(field.Value()) {
				address := strings.ToLower(strings.TrimSpace(one.Address))
				if isBareAddress(address) && len(addresses) < maxReceiptAddresses && !slices.Contains(addresses, address) {
					addresses = append(addresses, address)
				}
			}
		}
		if len(addresses) > 0 {
			break
		}
	}
	return addresses
}

// isBareAddress reports text that is one address and nothing else, as it can stand in a line of its own.
func isBareAddress(address string) bool {
	at := strings.IndexByte(address, '@')
	return at > 0 && at == strings.LastIndexByte(address, '@') && at < len(address)-1 && len(address) <= 254 &&
		!strings.ContainsFunc(address, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`<>,;"`, r)
		})
}

// What a message is besides a letter.
const (
	// ReportReceipt: a program says what became of a message, such as that it was shown.
	ReportReceipt = "receipt"
	// ReportDelivery: a mail server says what became of one, such as that it could not be delivered.
	ReportDelivery = "delivery"
)

// What a receipt says. Only the first is one of having been read.
const (
	ReceiptDisplayed = "displayed"
	// ReceiptDeleted: thrown away without having been marked read. Whoever did may have seen it all the same.
	ReceiptDeleted = "deleted"
	// ReceiptOther: anything else, such as "dispatched", "denied" or one with an error.
	ReceiptOther = "other"
)

// Report is what a receipt or a bounce says about the message it is about. Everything in it is the sender's word.
type Report struct {
	// Kind is ReportReceipt or ReportDelivery, empty for a letter.
	Kind string `json:"kind,omitempty"`
	// Outcome of a receipt is one of the three above; of a delivery report its Action ("failed", "delayed", "delivered",
	// "relayed", "expanded"), empty when it names none of these.
	Outcome string `json:"outcome,omitempty"`
	// OriginalIDs may be the Message-ID of the message it is about, angle brackets included, the likeliest first. No one
	// field always has it: Exchange writes In-Reply-To alone, Google References alone.
	OriginalIDs []string `json:"originalIds,omitempty"`
	// Recipient is Final-Recipient, a bare address in lower case.
	Recipient string `json:"recipient,omitempty"`
	// Worded: an ordinary message whose whole text is the sentence a mail service sends as its receipt. It is one only if it
	// answers something the person sent, which has to be looked up.
	Worded bool `json:"worded,omitempty"`
}

// headerReport is what a header alone says the message is.
func headerReport(fields textproto.Header) string {
	value := fields.Get("Content-Type")
	mediaType := looseMediaType(value)
	if mediaType != "multipart/report" {
		return partReport(mediaType)
	}
	switch strings.ToLower(strings.TrimSpace(headerParameter(value, "report-type"))) {
	case "disposition-notification":
		return ReportReceipt
	case "delivery-status":
		return ReportDelivery
	}
	return ""
}

// partReport is the kind of report a part of this type is the machine's half of.
func partReport(mediaType string) string {
	switch mediaType {
	case "message/disposition-notification", "message/global-disposition-notification":
		return ReportReceipt
	case "message/delivery-status", "message/global-delivery-status":
		return ReportDelivery
	}
	return ""
}

// looseMediaType is a Content-Type without its parameters, lower case, whatever is wrong with those.
func looseMediaType(value string) string {
	value, _, _ = strings.Cut(value, ";")
	return strings.ToLower(strings.TrimSpace(value))
}

const (
	// The machine's half is a few lines; that of a bounce has as many for each recipient.
	maxReportPartBytes = 64 << 10
	// The report stands among the first parts. A message with more in front of it, or with a file, is a letter.
	maxReportParts    = 12
	maxBeforeReport   = 1 << 20
	maxReportIDOctets = 900
)

// ReportFromMessage reads the report a message is. The report part decides and never the subject, which anybody can write
// and which people answer: "Re: 已读: …" is a letter. text is the message as the reader shows it, for a receipt that is an
// ordinary message (isWordedReceipt).
//
// It walks the message on its own, not with Parse. What that shows, for temporary mail and the gateway too, stays what it
// is; and the part has to be read as it stands in the message, since Google calls plain text base64.
func ReportFromMessage(raw []byte, text string) Report {
	reader := bufio.NewReader(bytes.NewReader(raw))
	fields, err := textproto.ReadHeader(reader)
	if err != nil && fields.Len() == 0 {
		return Report{}
	}
	walk := reportWalk{}
	if from := lenientAddressList(fields.Get("From")); len(from) > 0 {
		walk.from = strings.ToLower(from[0].Address)
	}
	declared := headerReport(fields)
	walk.read(fields, reader, 0, looseMediaType(fields.Get("Content-Type")) == "multipart/report")

	ids := &reportIDs{}
	switch {
	// First: a bounce has much the same fields, and as a receipt it would say that somebody read what never arrived.
	case declared == ReportDelivery || walk.delivery != nil:
		ids.add(walk.returned)
		ids.addReplied(fields)
		report := Report{Kind: ReportDelivery, OriginalIDs: ids.all}
		if walk.delivery != nil {
			report.Recipient = walk.delivery.recipient()
			if action := strings.ToLower(walk.delivery.first("action")); slices.Contains(deliveryActions, action) {
				report.Outcome = action
			}
		}
		return report
	case declared == ReportReceipt || walk.receipt != nil:
		report := Report{Kind: ReportReceipt, Outcome: ReceiptOther}
		if walk.receipt != nil {
			ids.add(walk.receipt.first("original-message-id"))
			report.Recipient, report.Outcome = walk.receipt.recipient(), dispositionOutcome(walk.receipt.first("disposition"))
		}
		ids.addReplied(fields)
		report.OriginalIDs = ids.all
		return report
	}
	if ids.addReplied(fields); len(ids.all) > 0 && isWordedReceipt(text) {
		return Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: ids.all, Worded: true}
	}
	return Report{}
}

var deliveryActions = []string{"failed", "delayed", "delivered", "relayed", "expanded"}

// dispositionOutcome reads "manual-action/MDN-sent-manually; displayed", with or without the spaces.
func dispositionOutcome(value string) string {
	_, kind, found := strings.Cut(value, ";")
	if !found {
		kind = value
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "displayed":
		return ReceiptDisplayed
	case "deleted":
		return ReceiptDeleted
	}
	return ReceiptOther
}

type reportIDs struct{ all []string }

func (ids *reportIDs) add(value string) {
	id := firstMsgID(value)
	if id == "" || len(id) > maxReportIDOctets || strings.ContainsFunc(id, unicode.IsControl) || slices.Contains(ids.all, "<"+id+">") {
		return
	}
	ids.all = append(ids.all, "<"+id+">")
}

// addReplied adds what the message answers: In-Reply-To, then the last of References.
func (ids *reportIDs) addReplied(fields textproto.Header) {
	ids.add(fields.Get("In-Reply-To"))
	if references := msgIDList(fields.Get("References")); len(references) > 0 {
		ids.add("<" + references[len(references)-1] + ">")
	}
}

// reportWalk is one look through the first parts of a message for the machine's half of a report.
type reportWalk struct {
	from              string
	parts             int
	delivery, receipt reportFields
	// returned is the Message-ID of the message a bounce brings back.
	returned string
	over     bool
}

// read looks at an entity whose body is as the message has it, still encoded. inReport: it stands in a multipart/report.
func (w *reportWalk) read(fields textproto.Header, body io.Reader, depth int, inReport bool) {
	declared := fields.Get("Content-Type")
	mediaType := looseMediaType(declared)
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := headerParameter(declared, "boundary")
		if boundary == "" || depth >= maxParsedMIMEDepth {
			return
		}
		parts := textproto.NewMultipartReader(body, boundary)
		for !w.over {
			part, err := parts.NextPart()
			if err != nil {
				return
			}
			w.read(part.Header, part, depth+1, inReport || mediaType == "multipart/report")
		}
		return
	}
	if w.parts++; w.parts > maxReportParts {
		w.over = true
		return
	}
	header := message.Header{Header: fields}
	kind := partReport(mediaType)
	switch {
	case kind != "":
		found := readReportFields(body, fields.Get("Content-Transfer-Encoding"), kind)
		// Outside a multipart/report it may be a file somebody passes on: "look what came back". It counts where the mail
		// is by whom the report speaks of, or by a mail server.
		if !inReport && depth > 0 && !w.speaksFor(kind, found) {
			return
		}
		if kind == ReportDelivery && w.delivery == nil {
			w.delivery = found
		} else if kind == ReportReceipt && w.receipt == nil {
			w.receipt = found
		}
	case w.receipt == nil && depth > 0 && w.parts > 1 && isUnnamedPart(mediaType, declaredFilename(header)):
		// NetEase's web mail lists its own receipts with a second part of no type.
		found := readReportFields(body, fields.Get("Content-Transfer-Encoding"), ReportReceipt)
		if found.first("final-recipient") != "" && found.first("disposition") != "" && w.speaksFor(ReportReceipt, found) {
			w.receipt = found
		}
	case inReport && w.returned == "" && (mediaType == "message/rfc822" || mediaType == "message/global" || mediaType == "text/rfc822-headers"):
		if original, _ := textproto.ReadHeader(bufio.NewReader(io.LimitReader(body, maxReportPartBytes))); original.Len() > 0 {
			w.returned = original.Get("Message-Id")
		}
	}
	if left, _ := io.CopyN(io.Discard, body, maxBeforeReport); left == maxBeforeReport {
		w.over = true
	}
}

func (w *reportWalk) speaksFor(kind string, fields reportFields) bool {
	if kind == ReportReceipt {
		return w.from != "" && fields.recipient() == w.from
	}
	local, _ := splitAddress(w.from)
	return w.from == "" || strings.HasPrefix(local, "mailerdaemon") || local == "postmaster"
}

// isUnnamedPart is a part nobody said anything about, or that a mail server named for want of a name ("ATT00002.bin").
func isUnnamedPart(mediaType, name string) bool {
	return (mediaType == "" || mediaType == "application/octet-stream") && (name == "" || serverGivenName.MatchString(name))
}

var serverGivenName = regexp.MustCompile(`(?i)^att\d+\.(bin|dat|txt)$`)

// reportFields are the "Name: value" lines of a report, by name in lower case. Those of the first recipient go before the
// others'.
type reportFields map[string][]string

func (f reportFields) first(name string) string {
	if values := f[name]; len(values) > 0 {
		return values[0]
	}
	return ""
}

// recipient reads "rfc822; ann@example.test", with or without the kind and the space.
func (f reportFields) recipient() string {
	for _, name := range []string{"final-recipient", "original-recipient"} {
		value := f.first(name)
		if _, address, found := strings.Cut(value, ";"); found {
			value = address
		}
		if address := strings.ToLower(strings.Trim(strings.TrimSpace(value), "<>")); isBareAddress(address) {
			return address
		}
	}
	return ""
}

// readReportFields reads the part decoded, or as it stands where that says nothing: Google's receipts call their plain text
// base64. Never nil.
func readReportFields(body io.Reader, encoding, kind string) reportFields {
	raw, _ := io.ReadAll(io.LimitReader(body, maxReportPartBytes))
	wanted := "disposition"
	if kind == ReportDelivery {
		wanted = "action"
	}
	for _, text := range [][]byte{decodedReport(encoding, raw), raw} {
		if fields := parseReportFields(string(text)); fields.first(wanted) != "" {
			return fields
		}
	}
	return reportFields{}
}

func decodedReport(encoding string, raw []byte) []byte {
	encoding = strings.ToLower(strings.TrimSpace(encoding))
	if encoding == "quoted-printable" {
		decoded, _ := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
		return decoded
	}
	decoded, err := DecodeTransferEncoding(encoding, raw)
	if err != nil {
		return nil
	}
	return decoded
}

func parseReportFields(text string) reportFields {
	fields := reportFields{}
	last := ""
	for _, line := range strings.Split(normalizeLineEnds(text), "\n") {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if values := fields[last]; len(values) > 0 {
				values[len(values)-1] = strings.TrimSpace(values[len(values)-1] + " " + strings.TrimSpace(line))
			}
			continue
		}
		name, value, found := strings.Cut(line, ":")
		if last = strings.ToLower(strings.TrimSpace(name)); !found || last == "" || strings.ContainsAny(last, " \t") {
			last = ""
			continue
		}
		fields[last] = append(fields[last], strings.TrimSpace(value))
	}
	return fields
}

// wordedReceipts are the receipts that look like ordinary mail, all of them here: the whole text, without its spaces, with
// half-width signs and in lower case. What follows the sentence is what the provider adds, and it is bounded, so that a
// person's words behind it make the mail a letter again.
var wordedReceipts = []*regexp.Regexp{
	// QQ 邮箱 answers "Re: …" with this sentence, and may put the original under its line.
	regexp.MustCompile(`^您发送的这封邮件已经被打开\.?(-{3,}(原始邮件|original).*)?$`),
	// 飞书: "主题", "收件人" and "发送时间" follow, and the time it was read at the end.
	regexp.MustCompile(`^您发送的邮件已被阅读,详情如下:主题:.*阅读时间:[^.!?]{0,40}$`),
	regexp.MustCompile(`^yourmessagehasbeenread\.details:subject:.*read(time|at|on)?:[^!?]{0,40}$`),
	// Foxmail, Outlook Express and 163, some with "这是邮件收条, … 的信件已被接收" before it.
	regexp.MustCompile(`^(这是邮件收条.{0,600})?此收条只?表明收件人的(计算机|电脑)上曾显示过?此邮件[,.]?(显示时间:?[^!?]{0,40})?$`),
}

var halfWidth = strings.NewReplacer("，", ",", "。", ".", "：", ":", "！", "!", "？", "?", "&nbsp;", "")

// isWordedReceipt reports whether text is a mail service's receipt and nothing else.
func isWordedReceipt(text string) bool {
	if len(text) > 16<<10 {
		return false
	}
	text = strings.ToLower(halfWidth.Replace(strings.Map(func(r rune) rune {
		if !isPrinted(r) {
			return -1
		}
		return r
	}, text)))
	return slices.ContainsFunc(wordedReceipts, func(sentence *regexp.Regexp) bool { return sentence.MatchString(text) })
}

// OutgoingReceipt is what the machine's half of a receipt says of the message that was read. The caller has checked both.
type OutgoingReceipt struct {
	// FinalRecipient is the person's address the message was sent to.
	FinalRecipient string
	// OriginalMessageID is empty when the message has none.
	OriginalMessageID string
}

// receiptEntity is a receipt the person chose to send (RFC 8098): the words for a person, then the same for a program. It
// names no version, no system and no host, and brings nothing of the original back: that is known to who wrote it.
func receiptEntity(text string, receipt OutgoingReceipt) entity {
	header := map[string][]string{
		"Content-Type":              {"message/disposition-notification"},
		"Content-Transfer-Encoding": {"7bit"},
	}
	return multipartEntity("report", map[string]string{"report-type": "disposition-notification"}, []entity{
		textEntity("plain", text),
		{header: header, write: func(writer io.Writer) error {
			// Not folded, which a header may be: whoever reads these lines one by one would miss the id.
			fields := "Reporting-UA: NexusMail\r\nFinal-Recipient: rfc822; " + headerSanitizer.Replace(receipt.FinalRecipient) + "\r\n"
			if receipt.OriginalMessageID != "" {
				fields += "Original-Message-ID: " + headerSanitizer.Replace(BracketID(receipt.OriginalMessageID)) + "\r\n"
			}
			_, err := io.WriteString(writer, fields+"Disposition: manual-action/MDN-sent-manually; displayed\r\n")
			return err
		}},
	})
}
