// Package calllog records the §14.8 request log off the request path.
//
// It is shared by the control plane and the gateway. Both mount the same middleware; what differs is the sink a
// recorder flushes to: the control plane writes its own rows into the control database, and the gateway sends its
// rows to the control plane's internal report surface, because the gateway holds no control-database credential
// (see the hosted split note, .agents/notes/implemented/architecture/2026-10-12-hosted-services-split-by-secret.md).
//
// A record holds only the fields §14.8 allows and AGENTS.md leaves open: the route *template*, the method, the
// status, the stable error code, the latency, the node and the rule hit, plus the server-generated request id that
// joins a row to a log line. There is no field for a URL, a query string, a header, a body, an address, a token or
// an IP, so a caller cannot put one into the log by mistake.
package calllog

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"time"
)

// UnmatchedRoute is the template recorded for a request no route matched.
//
// The raw path of such a request is exactly what must not be stored (a scanner's path can carry anything), so the
// row says only that nothing matched.
const UnmatchedRoute = "(unmatched)"

// OtherMethod is recorded for a method outside the standard set, so a caller cannot write an arbitrary token.
const OtherMethod = "OTHER"

// The §16.2 outcome classes. They are the values `call_log.outcome` admits.
const (
	OutcomeSuccess       = "business_success"
	OutcomeClientRefusal = "client_refusal"
	OutcomeRateLimited   = "rate_limited"
	OutcomeQuotaExceeded = "quota_exceeded"
	OutcomeServerFailure = "server_failure"
)

// Record is one request, as the middleware observed it.
//
// The JSON names are the wire form the gateway reports in (internalapi.CallsReportRequest), so the two sides
// share one shape rather than two that could drift.
type Record struct {
	OccurredAtMs  int64  `json:"occurred_at_ms"`
	RequestID     string `json:"request_id"`
	RouteTemplate string `json:"route_template"`
	Method        string `json:"method"`
	Status        int    `json:"status"`
	ErrorCode     string `json:"error_code"`
	LatencyMs     int    `json:"latency_ms"`
	NodeID        string `json:"node_id"`
	RuleHit       string `json:"rule_hit"`
	// Reason is why a credential was refused, one of the Reason* words, or "". A control plane older than the field
	// ignores it, so a gateway may report it first.
	Reason string `json:"reason,omitempty"`
}

// Why a credential was refused. The answer to the caller stays one code (telling "expired" from "forged" would tell a
// guesser which half was right); the log keeps the difference, because a signed-out app that keeps asking, a token on
// its way to be renewed and a forged one ask for different actions.
const (
	// ReasonNoCredential is a request that carried none: an app nobody is signed in to, or a stranger.
	ReasonNoCredential = "no_credential"
	// ReasonCredentialExpired is an access token past its time, which an app renews by itself.
	ReasonCredentialExpired = "credential_expired"
	// ReasonCredentialInvalid is one that does not verify.
	ReasonCredentialInvalid = "credential_invalid"
	// ReasonSessionEnded is a valid token of a session that was signed out, revoked or replaced.
	ReasonSessionEnded = "session_ended"
	// ReasonSessionReplayed is a refresh token presented a second time, which ends its session.
	ReasonSessionReplayed = "session_replayed"
)

// Reasons is the closed set a record may carry.
var Reasons = []string{ReasonNoCredential, ReasonCredentialExpired, ReasonCredentialInvalid, ReasonSessionEnded, ReasonSessionReplayed}

// quotaCodes are the error codes that mean a budget was spent. They are classified as quota rather than as a
// rate limit even though the status is 429, because §16.2 counts "out of quota" separately from "too fast".
// `capacity_unavailable` is the platform's configured ceiling, which is a budget too, not an outage.
var quotaCodes = map[string]bool{
	"quota_exhausted":      true,
	"quota_exceeded":       true,
	"capacity_unavailable": true,
}

// closedByOperator is the code a create gets while temporary mail is closed from the console.
const closedByOperator = "temporary_mail_closed"

// Outcome classifies a request for §16.2's success-rate metric.
//
// The classification is made here, once, for both processes: the control plane applies it to its own rows and to
// the rows the gateway reports, so a gateway cannot report a refusal as a success.
func Outcome(status int, errorCode string) string {
	switch {
	case quotaCodes[errorCode]:
		return OutcomeQuotaExceeded
	case status == http.StatusTooManyRequests:
		return OutcomeRateLimited
	case errorCode == closedByOperator:
		// The service works; its operator closed it. Counted as a failure it would read as an outage.
		return OutcomeClientRefusal
	case status >= 500:
		return OutcomeServerFailure
	case status >= 400:
		return OutcomeClientRefusal
	case status >= 100:
		return OutcomeSuccess
	default:
		return ""
	}
}

// latencyBuckets are the §14.8 latency classes, upper bounds exclusive.
var latencyBuckets = []struct {
	belowMs int
	name    string
}{
	{50, "<50ms"},
	{100, "<100ms"},
	{250, "<250ms"},
	{500, "<500ms"},
	{1000, "<1s"},
	{2500, "<2.5s"},
	{5000, "<5s"},
}

// LatencyBucket names the class a latency falls in.
func LatencyBucket(latencyMs int) string {
	for _, bucket := range latencyBuckets {
		if latencyMs < bucket.belowMs {
			return bucket.name
		}
	}
	return ">=5s"
}

var (
	// codePattern is a stable machine code: lower case, digits, underscores and dots. Free text cannot match it,
	// so a message that quotes a request never reaches the error-code column.
	codePattern = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)
	// templatePattern is a gin route template: path segments, `:name` and `*name` parameters. It has no `?`, `%`,
	// `=`, `@` or space, so a raw path with a query, an encoded value or an address does not pass as a template.
	templatePattern = regexp.MustCompile(`^/[A-Za-z0-9_\-./:*]{0,255}$`)
	// identifierPattern covers the request id and the node id.
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9_.:\-]{0,64}$`)
)

// standardMethods is the set a record may name; anything else is recorded as OtherMethod.
var standardMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
	http.MethodConnect: true, http.MethodTrace: true, OtherMethod: true,
}

// NormalizeMethod maps a request method onto the recorded set.
func NormalizeMethod(method string) string {
	if standardMethods[method] {
		return method
	}
	return OtherMethod
}

// IsCode reports whether a value is a stable machine code.
func IsCode(value string) bool { return codePattern.MatchString(value) }

// ReportWindow bounds how old or how far ahead a reported record may be. A record older than this was held by a
// reporter for longer than any flush interval, and one far ahead is a clock fault; neither is stored.
const (
	ReportMaxAge  = 24 * time.Hour
	ReportMaxSkew = 5 * time.Minute
)

// ErrInvalidRecord covers a reported record that does not fit the call log's shape.
var ErrInvalidRecord = errors.New("the call record is not valid")

// Validate checks a record another process reported, before it is stored.
//
// The middleware cannot produce an invalid record, so this exists for the report surface: the gateway is an
// authenticated caller, but the shape rules are what keep a URL, a query or free text out of the log, and they
// must hold for every writer rather than only for the one that happens to be well behaved.
func (r Record) Validate(now time.Time) error {
	nowMs := now.UnixMilli()
	switch {
	case r.OccurredAtMs < nowMs-ReportMaxAge.Milliseconds() || r.OccurredAtMs > nowMs+ReportMaxSkew.Milliseconds():
		return fmt.Errorf("%w: occurred_at_ms is outside the accepted window", ErrInvalidRecord)
	case r.RouteTemplate != UnmatchedRoute && !templatePattern.MatchString(r.RouteTemplate):
		return fmt.Errorf("%w: route_template is not a route template", ErrInvalidRecord)
	case !standardMethods[r.Method]:
		return fmt.Errorf("%w: method is not a standard method", ErrInvalidRecord)
	case r.Status < 100 || r.Status > 599:
		return fmt.Errorf("%w: status is not an HTTP status", ErrInvalidRecord)
	case r.ErrorCode != "" && !codePattern.MatchString(r.ErrorCode):
		return fmt.Errorf("%w: error_code is not a machine code", ErrInvalidRecord)
	case r.RuleHit != "" && !codePattern.MatchString(r.RuleHit):
		return fmt.Errorf("%w: rule_hit is not a machine code", ErrInvalidRecord)
	case r.Reason != "" && !slices.Contains(Reasons, r.Reason):
		return fmt.Errorf("%w: reason is not a known word", ErrInvalidRecord)
	case !identifierPattern.MatchString(r.RequestID):
		return fmt.Errorf("%w: request_id is not an identifier", ErrInvalidRecord)
	case r.NodeID == "" || !identifierPattern.MatchString(r.NodeID):
		return fmt.Errorf("%w: node_id is required and must be an identifier", ErrInvalidRecord)
	case r.LatencyMs < 0:
		return fmt.Errorf("%w: latency_ms is negative", ErrInvalidRecord)
	}
	return nil
}

// clampLatency fits a duration into the column. A long-lived connection (an event socket) can outlast an int32 of
// milliseconds, and the row should say "very long" rather than wrap negative.
func clampLatency(elapsed time.Duration) int {
	ms := elapsed.Milliseconds()
	switch {
	case ms < 0:
		return 0
	case ms > math.MaxInt32:
		return math.MaxInt32
	default:
		return int(ms)
	}
}

// Report is a batch of records one process delivers to another: the gateway's calls report to the control plane
// (internalapi.CallsReportPath).
type Report struct {
	Calls []Record `json:"calls"`
}
