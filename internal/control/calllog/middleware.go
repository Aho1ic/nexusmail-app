package calllog

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
)

// ruleHitKey is the gin context key a handler sets when a protective rule refused or shaped the request.
const ruleHitKey = "calllog.rule_hit"

// reasonKey is the gin context key a handler sets when it refused a credential.
const reasonKey = "calllog.reason"

// MarkReason records why this request's credential was refused. A word outside Reasons is not recorded.
func MarkReason(c *gin.Context, reason string) {
	if slices.Contains(Reasons, reason) {
		c.Set(reasonKey, reason)
	}
}

// requestIDKey is where both processes' request-id middleware put the correlation id.
const requestIDKey = "request_id"

// MarkRuleHit records which protective rule acted on this request (a rate limit, a flood guard).
//
// The rule is a code constant at the call site, never a value taken from the request.
func MarkRuleHit(c *gin.Context, rule string) {
	if IsCode(rule) {
		c.Set(ruleHitKey, rule)
	}
}

// MiddlewareConfig shapes the middleware.
type MiddlewareConfig struct {
	// NodeID is recorded on every row, so a page can tell which process served a request.
	NodeID string
	// Skip lists route templates that are never recorded: the probes, and a report surface whose own requests
	// would otherwise add a row for every batch they deliver.
	Skip []string
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// Middleware records every request it wraps, after the handler has answered.
//
// The route is gin's matched *template* (`c.FullPath()`), never `c.Request.URL`: a template cannot carry a mailbox
// id, an address or a query string, and an unmatched request is recorded as UnmatchedRoute rather than by its path.
// The error code is read from the response's own `{"error":{"code":...}}` envelope, and only when the status is an
// error; the rest of the body is not kept.
//
// A nil recorder makes the middleware a pass-through, so a composition root can mount it unconditionally.
func Middleware(recorder *Recorder, cfg MiddlewareConfig) gin.HandlerFunc {
	skip := make(map[string]bool, len(cfg.Skip))
	for _, route := range cfg.Skip {
		skip[route] = true
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return func(c *gin.Context) {
		route := c.FullPath()
		if recorder == nil || skip[route] {
			c.Next()
			return
		}
		started := now()
		capture := &errorCapture{ResponseWriter: c.Writer}
		c.Writer = capture

		record := func(status int, errorCode string) {
			if route == "" {
				route = UnmatchedRoute
			}
			recorder.Offer(Record{
				OccurredAtMs:  started.UnixMilli(),
				RequestID:     c.GetString(requestIDKey),
				RouteTemplate: route,
				Method:        NormalizeMethod(c.Request.Method),
				Status:        status,
				ErrorCode:     errorCode,
				LatencyMs:     clampLatency(now().Sub(started)),
				NodeID:        cfg.NodeID,
				RuleHit:       c.GetString(ruleHitKey),
				Reason:        c.GetString(reasonKey),
			})
		}
		defer func() {
			// A handler that panicked never wrote its status; the recovery middleware outside this one will
			// answer 500. The row records that, and the panic continues to the recovery middleware unchanged.
			if recovered := recover(); recovered != nil {
				record(500, "internal_error")
				panic(recovered)
			}
		}()

		c.Next()
		record(capture.Status(), capture.errorCode())
	}
}

// captureLimit bounds how much of an error body is held to find its code. The envelope is small; a body longer
// than this is not an envelope this package needs to read.
const captureLimit = 2048

// errorCapture keeps the start of an error response so its stable code can be read. Success bodies are not kept.
type errorCapture struct {
	gin.ResponseWriter
	body []byte
}

func (w *errorCapture) keeping() bool {
	return w.ResponseWriter.Status() >= 400 && len(w.body) < captureLimit
}

func (w *errorCapture) keep(p []byte) {
	room := captureLimit - len(w.body)
	if len(p) > room {
		p = p[:room]
	}
	w.body = append(w.body, p...)
}

// Write passes the bytes through and keeps the start of an error body.
func (w *errorCapture) Write(p []byte) (int, error) {
	if w.keeping() {
		w.keep(p)
	}
	return w.ResponseWriter.Write(p)
}

// WriteString passes the string through and keeps the start of an error body.
func (w *errorCapture) WriteString(s string) (int, error) {
	if w.keeping() {
		w.keep([]byte(s))
	}
	return w.ResponseWriter.WriteString(s)
}

// errorCode returns the envelope's code, or "" when there is none or it is not a machine code.
func (w *errorCapture) errorCode() string {
	if w.ResponseWriter.Status() < 400 || len(w.body) == 0 {
		return ""
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.body, &envelope); err != nil {
		return ""
	}
	if !IsCode(envelope.Error.Code) {
		return ""
	}
	return envelope.Error.Code
}
