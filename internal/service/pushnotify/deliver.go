package pushnotify

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"nexusmail/internal/domain"
	"nexusmail/internal/provider/notify"
)

const deliveryTimeout = 10 * time.Second

// Reasons a delivery failed, kept on the target and shown on the settings page. They are stable codes: the page
// words them, and no address, token or response text is ever part of one.
const (
	ReasonTimeout      = "timeout"
	ReasonBlocked      = "blocked_address"
	ReasonInsecure     = "plain_http_public"
	ReasonRedirect     = "redirect"
	ReasonConnect      = "connect_failed"
	ReasonStoredSecret = "stored_secret_unreadable"
	// ReasonHTTPStatus is followed by the status code: "http_401".
	ReasonHTTPStatus = "http_"
)

// Notification is what one notification may say. For trims it to what a target is allowed to carry.
type Notification struct {
	Account string
	Count   int
	Sender  string
	Subject string
	Code    string
	Link    string
	Test    bool
}

// For keeps only what the target was set to include.
func (n Notification) For(t domain.PushTarget) Notification {
	if !t.IncludeSender {
		n.Sender = ""
	}
	if !t.IncludeSubject {
		n.Subject = ""
	}
	if !t.IncludeCode {
		n.Code = ""
	}
	if !t.IncludeLink {
		n.Link = ""
	}
	return n
}

func clip(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit-1]) + "…"
}

// Title and Body are the words of a notification. The page around them is Chinese, so they are too.
func (n Notification) Title() string {
	account := clip(n.Account, 80)
	if account == "" {
		account = "NexusMail"
	}
	if n.Count <= 1 {
		return account + " · 新邮件"
	}
	return fmt.Sprintf("%s · %d 封新邮件", account, n.Count)
}

func (n Notification) Body() string {
	var lines []string
	if n.Code != "" {
		lines = append(lines, "验证码 "+clip(n.Code, 32))
	}
	if n.Subject != "" {
		lines = append(lines, clip(n.Subject, 200))
	}
	if n.Sender != "" {
		lines = append(lines, "发件人："+clip(n.Sender, 120))
	}
	if len(lines) == 0 {
		if n.Test {
			return "这是一条测试通知。"
		}
		return "收到新邮件"
	}
	return strings.Join(lines, "\n")
}

func buildRequest(ctx context.Context, format, target, token string, n Notification) (*http.Request, error) {
	var body []byte
	contentType := "application/json; charset=utf-8"
	headers := map[string]string{}
	switch format {
	case FormatBark:
		payload := map[string]any{"title": n.Title(), "body": n.Body(), "group": "NexusMail"}
		if n.Code != "" {
			// Bark copies this when the notification is long-pressed.
			payload["copy"] = n.Code
		}
		if n.Link != "" {
			payload["url"] = n.Link
		}
		body, _ = json.Marshal(payload)
	case FormatNtfy:
		contentType = "text/plain; charset=utf-8"
		body = []byte(n.Body())
		// ntfy decodes RFC 2047 in headers; plain ASCII keeps a Chinese title a valid header.
		headers["Title"] = "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(n.Title())) + "?="
		headers["Tags"] = "envelope"
		if n.Link != "" {
			headers["Click"] = n.Link
		}
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	case FormatGotify:
		payload := map[string]any{"title": n.Title(), "message": n.Body(), "priority": 5}
		if n.Link != "" {
			payload["extras"] = map[string]any{"client::notification": map[string]any{"click": map[string]string{"url": n.Link}}}
		}
		body, _ = json.Marshal(payload)
		headers["X-Gotify-Key"] = token
	default:
		payload := map[string]any{"event": "new_mail", "account": clip(n.Account, 200), "count": n.Count, "test": n.Test}
		if n.Sender != "" {
			payload["sender"] = clip(n.Sender, 200)
		}
		if n.Subject != "" {
			payload["subject"] = clip(n.Subject, 500)
		}
		if n.Code != "" {
			payload["code"] = n.Code
		}
		if n.Link != "" {
			payload["url"] = n.Link
		}
		body, _ = json.Marshal(payload)
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "NexusMail")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req, nil
}

// Doer sends one request; tests replace the real client.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

func deliverRequest(client Doer, req *http.Request) string {
	resp, err := client.Do(req)
	if err != nil {
		return reasonOf(err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Nothing in the answer is used; a little is read so the connection can be reused, never the whole of it.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return ReasonRedirect
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ReasonHTTPStatus + strconv.Itoa(resp.StatusCode)
	}
	return ""
}

func reasonOf(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, errInsecure):
		return ReasonInsecure
	case errors.Is(err, errBlocked), errors.Is(err, notify.ErrPrivateIPBlocked):
		return ReasonBlocked
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return ReasonTimeout
	}
	return ReasonConnect
}

// errInsecure marks plain HTTP to an address that is not local.
var errInsecure = errors.New("plain http to a public address")

// NewClient returns the client notifications go out on. No proxy from the environment (it would hide the address
// actually dialled), no redirects (a push service answers where it is asked), and every dial checked against
// dialControl.
func NewClient(allowPrivate bool) *http.Client {
	transport := func(plainHTTP bool) *http.Transport {
		dialer := &net.Dialer{Timeout: 5 * time.Second, Control: dialControl(plainHTTP, allowPrivate)}
		return &http.Transport{
			Proxy: nil, DialContext: dialer.DialContext, TLSHandshakeTimeout: 5 * time.Second,
			ResponseHeaderTimeout: deliveryTimeout, MaxIdleConns: 8, IdleConnTimeout: 90 * time.Second,
		}
	}
	return &http.Client{
		Transport:     schemeTransport{https: transport(false), http: transport(true)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type schemeTransport struct{ https, http http.RoundTripper }

func (t schemeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" {
		return t.http.RoundTrip(req)
	}
	return t.https.RoundTrip(req)
}

// dialControl decides on the address actually dialled, after resolution, so a name that resolves somewhere else
// between the check and the connection is still caught. A local address needs allowPrivate; plain HTTP needs a
// local address, so a key in a Bark address never crosses the internet unencrypted.
func dialControl(plainHTTP, allowPrivate bool) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = address
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return errBlocked
		}
		local := notify.IsLocalIP(ip)
		switch {
		case local && !allowPrivate:
			return errBlocked
		case plainHTTP && !local:
			return errInsecure
		}
		return nil
	}
}
