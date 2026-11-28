package tempmail

import (
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"time"

	"nexusmail/internal/domain"
)

type TemplateContext struct {
	From       string
	FromName   string
	To         string
	Mailbox    string
	Subject    string
	Snippet    string
	OTP        string
	ReceivedAt int64
	MessageID  int64
	ShareURL   string
}

func RenderTemplate(tmpl string, format string, ctx TemplateContext) string {
	receivedTimeStr := time.UnixMilli(ctx.ReceivedAt).Format(time.RFC3339)

	vars := map[string]string{
		"from":        ctx.From,
		"from_name":   ctx.FromName,
		"to":          ctx.To,
		"mailbox":     ctx.Mailbox,
		"subject":     ctx.Subject,
		"snippet":     ctx.Snippet,
		"otp":         ctx.OTP,
		"received_at": receivedTimeStr,
		"message_id":  strconv.FormatInt(ctx.MessageID, 10),
		"share_url":   ctx.ShareURL,
	}

	result := tmpl
	for k, val := range vars {
		var escaped string
		switch format {
		case "html":
			escaped = html.EscapeString(val)
		case "json":
			escaped = escapeJSONString(val)
		case "form":
			escaped = url.QueryEscape(val)
		default:
			escaped = val
		}

		placeholder := fmt.Sprintf("{{%s}}", k)
		result = strings.ReplaceAll(result, placeholder, escaped)
	}

	return result
}

func escapeJSONString(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func ExtractTemplateContext(msg domain.TempMessage, shareURL string) TemplateContext {
	otp := ""
	if msg.OTPCode != nil {
		otp = *msg.OTPCode
	}

	fromName := msg.Sender
	if idx := strings.Index(fromName, "<"); idx > 0 {
		fromName = strings.TrimSpace(fromName[:idx])
	}

	return TemplateContext{
		From:       msg.EnvelopeFrom,
		FromName:   fromName,
		To:         msg.Recipients,
		Mailbox:    msg.Recipients,
		Subject:    msg.Subject,
		Snippet:    msg.Snippet,
		OTP:        otp,
		ReceivedAt: msg.ReceivedAt,
		MessageID:  msg.ID,
		ShareURL:   shareURL,
	}
}
