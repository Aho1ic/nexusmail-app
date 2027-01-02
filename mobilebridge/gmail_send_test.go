package mobilebridge

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeGmailAPI stands in for users.messages.send. It records every request it receives, so a test can prove that
// a message reached Google exactly once, or not at all.
type fakeGmailAPI struct {
	mu       sync.Mutex
	requests []fakeGmailRequest
}

type fakeGmailRequest struct {
	path, query, authorization, contentType string
	body                                    []byte
}

func (f *fakeGmailAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// useFakeGmailAPI points the fallback at a local TLS server that answers with respond, and treats "localhost" as a
// Gmail SMTP host for the length of the test.
func useFakeGmailAPI(t *testing.T, respond func(http.ResponseWriter, *http.Request)) *fakeGmailAPI {
	t.Helper()
	api := &fakeGmailAPI{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		api.mu.Lock()
		api.requests = append(api.requests, fakeGmailRequest{
			path: r.URL.Path, query: r.URL.RawQuery, authorization: r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"), body: body,
		})
		api.mu.Unlock()
		respond(w, r)
	}))
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	previousURL, previousHosts, previousRoots := gmailSendURL, gmailSMTPHosts, gmailAPIRoots
	gmailSendURL = server.URL + "/upload/gmail/v1/users/me/messages/send?uploadType=media"
	gmailSMTPHosts = map[string]bool{"localhost": true}
	gmailAPIRoots = roots
	t.Cleanup(func() {
		server.Close()
		gmailSendURL, gmailSMTPHosts, gmailAPIRoots = previousURL, previousHosts, previousRoots
	})
	return api
}

func gmailAccepts(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"18c0ffee","threadId":"18c0ffee","labelIds":["SENT"]}`)
}

// blockedSMTP is a Gmail OAuth submission config whose port refuses connections, like a proxy node that drops
// 465 and 587.
func blockedSMTP(t *testing.T) *ConnectConfig {
	t.Helper()
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return &ConnectConfig{Host: "localhost", Port: port, Username: "sender@example.test", TLSMode: "implicit", AuthType: "oauth2"}
}

func submitWithFallback(t *testing.T, smtp, imap *ConnectConfig, saves, fallback bool) (submissionResult, string) {
	t.Helper()
	return submitWithToken(t, "access-token", smtp, imap, saves, fallback)
}

func submitWithToken(t *testing.T, token string, smtp, imap *ConnectConfig, saves, fallback bool) (submissionResult, string) {
	t.Helper()
	encoded, err := json.Marshal(outgoingFixture())
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, err := Submit(smtp, token, imap, "secret", saves, fallback, string(encoded), nil)
	if err != nil {
		t.Fatal(err)
	}
	var result submissionResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		t.Fatal(err)
	}
	return result, resultJSON
}

func TestSubmitSendsThroughTheGmailAPIWhenSMTPCannotConnect(t *testing.T) {
	api := useFakeGmailAPI(t, gmailAccepts)
	// The IMAP server is unreachable too: Gmail files API mail in Sent itself, so no APPEND may be attempted.
	imap := blockedSMTP(t)
	imap.AuthType = ""
	result, _ := submitWithFallback(t, blockedSMTP(t), imap, false, true)
	if result.Outcome != "sent" || result.Via != "gmail-api" || result.MessageID != "<stable-id@example.test>" ||
		result.SentArchiveFailed || result.Stage != "" || result.SMTPCode != 0 {
		t.Fatalf("unexpected result %#v", result)
	}
	if api.count() != 1 {
		t.Fatalf("Gmail API received %d requests, want 1", api.count())
	}
	request := api.requests[0]
	if request.path != "/upload/gmail/v1/users/me/messages/send" || request.query != "uploadType=media" ||
		request.authorization != "Bearer access-token" || request.contentType != "message/rfc822" {
		t.Fatalf("unexpected request %#v", request)
	}
	// The same message SMTP would have sent, plus the Bcc header the API reads its blind recipients from.
	if !bytes.HasPrefix(request.body, []byte("Bcc: <private-bcc@example.test>\r\n")) ||
		!bytes.Contains(request.body, []byte("Message-ID: <stable-id@example.test>")) ||
		!bytes.Contains(request.body, []byte("In-Reply-To: <parent@example.test>")) {
		t.Fatalf("unexpected MIME:\n%s", request.body)
	}
}

// The API is the better second way, so the other SMTP port is not tried before it. Where the API may not be used, it is.
func TestSubmitGoesToTheGmailAPIBeforeTheOtherPort(t *testing.T) {
	api := useFakeGmailAPI(t, gmailAccepts)
	dialled := standardPorts(t, nil)
	preferIPv4.Store(true) // makes Submit dial through directDial, which the test watches
	t.Cleanup(func() { preferIPv4.Store(false) })
	smtp := blockedSMTP(t)
	smtp.Port = 465
	if result, _ := submitWithFallback(t, smtp, blockedSMTP(t), true, true); result.Outcome != "sent" || result.Via != viaGmailAPI {
		t.Fatalf("unexpected result %#v", result)
	}
	if got := dialled(); !slices.Equal(got, []string{"465"}) || api.count() != 1 {
		t.Fatalf("dialled %q, %d API requests", got, api.count())
	}
	if result, _ := submitWithFallback(t, smtp, blockedSMTP(t), true, false); result.Outcome != "retryable" || result.Stage != "connect" {
		t.Fatalf("unexpected result %#v", result)
	}
	if got := dialled(); !slices.Equal(got, []string{"465", "465", "587"}) || api.count() != 1 {
		t.Fatalf("dialled %q, %d API requests", got, api.count())
	}
}

func TestSubmitNeverFallsBackOnceTheSMTPServerAnswered(t *testing.T) {
	for _, test := range []struct {
		name    string
		backend *submissionSMTPBackend
		outcome string
		stage   string
	}{
		{"login rejected", &submissionSMTPBackend{rejectAuth: true}, "permanent", "auth"},
		{"recipient rejected", &submissionSMTPBackend{code: 550}, "permanent", "rcpt-to"},
		{"recipient deferred", &submissionSMTPBackend{code: 451}, "retryable", "rcpt-to"},
		{"lost after DATA", &submissionSMTPBackend{dropAfterData: true}, "unknown", "data-commit"},
		{"accepted", &submissionSMTPBackend{}, "sent", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := useFakeGmailAPI(t, gmailAccepts)
			test.backend.oauth = true
			smtp := submissionSMTP(t, test.backend, "implicit")
			smtp.AuthType = "oauth2"
			result, _ := submitWithToken(t, "secret", smtp, nil, true, true) // the token the fake server takes
			if result.Outcome != test.outcome || result.Stage != test.stage || result.Via != "" {
				t.Fatalf("unexpected result %#v", result)
			}
			if api.count() != 0 {
				t.Fatal("a message the SMTP server had answered for went to the Gmail API too")
			}
		})
	}
}

func TestSubmitFallsBackOnlyForAGmailOAuthAccountThatAskedForIt(t *testing.T) {
	for _, test := range []struct {
		name     string
		change   func(*ConnectConfig)
		fallback bool
	}{
		{"not requested", func(*ConnectConfig) {}, false},
		{"app password", func(c *ConnectConfig) { c.AuthType = "" }, true},
		{"another provider's token", func(c *ConnectConfig) { c.Host = "127.0.0.1" }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := useFakeGmailAPI(t, gmailAccepts)
			smtp := blockedSMTP(t)
			test.change(smtp)
			result, _ := submitWithFallback(t, smtp, nil, true, test.fallback)
			if result.Outcome != "retryable" || result.Stage != "connect" || result.Via != "" {
				t.Fatalf("unexpected result %#v", result)
			}
			if api.count() != 0 {
				t.Fatal("the token went to the Gmail API")
			}
		})
	}
}

func TestGmailAPIAnswersNeverRiskASecondDelivery(t *testing.T) {
	status := func(code int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	rateLimited := `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded","message":"DO_NOT_EXPOSE_SERVER_PAYLOAD"}]}}`
	forbidden := `{"error":{"code":403,"errors":[{"reason":"insufficientPermissions","message":"DO_NOT_EXPOSE_SERVER_PAYLOAD"}]}}`
	for _, test := range []struct {
		name    string
		respond func(http.ResponseWriter, *http.Request)
		outcome string
		stage   string
		code    int
	}{
		{"token rejected", status(401, `{"error":{"message":"DO_NOT_EXPOSE_SERVER_PAYLOAD"}}`), "permanent", "gmail-api", 401},
		{"bad message", status(400, ""), "permanent", "gmail-api", 400},
		{"not allowed", status(403, forbidden), "permanent", "gmail-api", 403},
		{"rate limited 403", status(403, rateLimited), "retryable", "gmail-api", 403},
		{"too many requests", status(429, ""), "retryable", "gmail-api", 429},
		{"server error", status(500, ""), "unknown", "gmail-api", 500},
		{"unavailable", status(503, ""), "unknown", "gmail-api", 503},
		{"lost after the request", func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, "unknown", "gmail-api", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := useFakeGmailAPI(t, test.respond)
			result, encoded := submitWithFallback(t, blockedSMTP(t), nil, true, true)
			if result.Outcome != test.outcome || result.Stage != test.stage || result.SMTPCode != test.code ||
				result.Via != "gmail-api" || result.MessageID != "<stable-id@example.test>" {
				t.Fatalf("unexpected result %#v", result)
			}
			if api.count() != 1 {
				t.Fatalf("Gmail API received %d requests, want exactly 1", api.count())
			}
			if strings.Contains(encoded, "DO_NOT_EXPOSE") || strings.Contains(encoded, "access-token") {
				t.Fatal("Google's answer or the token leaked into the result")
			}
		})
	}
}

func TestGmailAPIUnreachableIsRetryable(t *testing.T) {
	useFakeGmailAPI(t, gmailAccepts)
	closed := blockedSMTP(t)
	gmailSendURL = "https://localhost:" + strconv.Itoa(closed.Port) + "/upload/gmail/v1/users/me/messages/send?uploadType=media"
	result, _ := submitWithFallback(t, blockedSMTP(t), nil, true, true)
	if result.Outcome != "retryable" || result.Stage != "gmail-api-connect" || result.SMTPCode != 0 || result.Via != "gmail-api" {
		t.Fatalf("unexpected result %#v", result)
	}
}
