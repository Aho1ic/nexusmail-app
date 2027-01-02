package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type WebhookHeader struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Secret bool   `json:"secret"`
}

type WebhookActionConfig struct {
	URL       string          `json:"url"`
	Method    string          `json:"method"` // GET | POST
	Headers   []WebhookHeader `json:"headers"`
	BodyType  string          `json:"body_type"` // none | json | form | text
	Body      string          `json:"body"`
	TimeoutMS int             `json:"timeout_ms"`
	Sign      bool            `json:"sign"`
	// DeliveryID goes along as X-Nexus-Delivery, the same each time the same action is tried for the same message: a
	// receiver whose answer was lost knows by it that it has the message already.
	DeliveryID string `json:"-"`
}

type WebhookSender struct {
	client       *http.Client
	allowPrivate bool
}

func NewWebhookSender(allowPrivate bool) *WebhookSender {
	transport := &http.Transport{
		DialContext: SafeDialer(allowPrivate).DialContext,
	}
	return &WebhookSender{
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: sameOriginRedirect,
		},
		allowPrivate: allowPrivate,
	}
}

func (w *WebhookSender) Send(ctx context.Context, cfg WebhookActionConfig, secret string) (int, error) {
	timeout := 8 * time.Second
	if cfg.TimeoutMS > 0 {
		timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
		if timeout > 15*time.Second {
			timeout = 15 * time.Second
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	parsedURL, err := url.Parse(cfg.URL)
	if err != nil {
		return 0, err
	}
	if err := ValidateTargetHost(ctx, parsedURL.Hostname(), w.allowPrivate); err != nil {
		return 0, err
	}

	method := cfg.Method
	if method == "" {
		method = http.MethodPost
	}

	var bodyReader io.Reader
	bodyBytes := []byte(cfg.Body)
	if method != http.MethodGet && len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, cfg.URL, bodyReader)
	if err != nil {
		return 0, Redact(err)
	}

	switch cfg.BodyType {
	case "json":
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	case "form":
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	case "text":
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}

	if cfg.DeliveryID != "" {
		req.Header.Set("X-Nexus-Delivery", cfg.DeliveryID)
	}
	for _, h := range cfg.Headers {
		req.Header.Set(h.Key, h.Value)
	}

	if cfg.Sign && secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		base := fmt.Sprintf("%s\n%s", ts, cfg.Body)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(base))
		sig := hex.EncodeToString(mac.Sum(nil))

		req.Header.Set("X-Nexus-Timestamp", ts)
		req.Header.Set("X-Nexus-Signature", "v1="+sig)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return 0, Redact(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

// MayPass reports whether a failed delivery is worth another try later: the other side was out of reach, busy or broken. What
// it refused, and what this side refuses to do, will be refused again. status is the answer's, 0 without one.
func MayPass(status int, err error) bool {
	var refused StatusError
	if errors.As(err, &refused) {
		status, err = int(refused), nil
	}
	if err != nil {
		var malformed *url.Error
		return !errors.Is(err, ErrPrivateIPBlocked) && !errors.Is(err, errRedirectRefused) && !errors.Is(err, errTooManyRedirects) &&
			!(errors.As(err, &malformed) && malformed.Op == "parse")
	}
	return status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests
}

// errTooManyRedirects ends a webhook that is sent in circles.
var errTooManyRedirects = errors.New("webhook stopped after too many redirects")

// errRedirectRefused is what a webhook gets for a redirect off its own origin.
var errRedirectRefused = errors.New("webhook redirect to another origin refused")

const maxWebhookRedirects = 3

// sameOriginRedirect follows a redirect only to the origin (scheme, host, port)
// the action was configured with. The client copies every header on a redirect
// and Go strips only Authorization, Cookie and WWW-Authenticate when the host
// changes, so a custom credential header (and the rendered body, on 307/308)
// would otherwise reach whatever host the first one points at. A scheme change
// is a different origin too, which refuses an HTTPS -> HTTP downgrade. The
// refusal fails the action instead of returning the 3xx, so the policy log
// says the delivery did not happen.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxWebhookRedirects {
		return errTooManyRedirects
	}
	if !sameOrigin(via[0].URL, req.URL) {
		return errRedirectRefused
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}
