package calllog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// memorySink collects what a recorder flushes.
type memorySink struct {
	mu      sync.Mutex
	batches [][]Record
	fail    error
	block   chan struct{}
}

func (s *memorySink) WriteCalls(ctx context.Context, records []Record) error {
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.batches = append(s.batches, records)
	return nil
}

func (s *memorySink) records() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Record
	for _, batch := range s.batches {
		out = append(out, batch...)
	}
	return out
}

func TestOutcomeSeparatesRefusalsFromFailures(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   string
	}{
		{200, "", OutcomeSuccess},
		{204, "", OutcomeSuccess},
		{101, "", OutcomeSuccess},
		{304, "", OutcomeSuccess},
		{400, "invalid_request", OutcomeClientRefusal},
		{401, "authentication_required", OutcomeClientRefusal},
		{404, "", OutcomeClientRefusal},
		{429, "rate_limited", OutcomeRateLimited},
		{429, "signature_failures_exceeded", OutcomeRateLimited},
		// A spent quota answers 429 but is its own class (§16.2).
		{429, "quota_exhausted", OutcomeQuotaExceeded},
		// The platform's configured ceiling is a budget, not an outage.
		{503, "capacity_unavailable", OutcomeQuotaExceeded},
		// Closed by its operator is a decision, not an outage.
		{503, "temporary_mail_closed", OutcomeClientRefusal},
		{500, "internal_error", OutcomeServerFailure},
		{502, "", OutcomeServerFailure},
		{0, "", ""},
	}
	for _, tc := range cases {
		if got := Outcome(tc.status, tc.code); got != tc.want {
			t.Errorf("Outcome(%d, %q) = %q, want %q", tc.status, tc.code, got, tc.want)
		}
	}
}

func TestLatencyBucketBoundaries(t *testing.T) {
	cases := map[int]string{0: "<50ms", 49: "<50ms", 50: "<100ms", 999: "<1s", 1000: "<2.5s", 4999: "<5s", 5000: ">=5s"}
	for ms, want := range cases {
		if got := LatencyBucket(ms); got != want {
			t.Errorf("LatencyBucket(%d) = %q, want %q", ms, got, want)
		}
	}
}

// routerWith mounts the middleware the way the two composition roots do: after a request-id middleware.
func routerWith(recorder *Recorder, skip ...string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gin.RecoveryWithWriter(nil), func(c *gin.Context) {
		c.Set("request_id", "req-1")
		c.Next()
	}, Middleware(recorder, MiddlewareConfig{NodeID: "node-a", Skip: skip}))
	router.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })
	router.GET("/api/mailboxes/:id", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"address": "someone@example.com", "subject": "secret"})
	})
	router.POST("/api/mailboxes", func(c *gin.Context) {
		MarkRuleHit(c, "auth_attempt_limit")
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": gin.H{
			"code": "quota_exhausted", "message": "owner someone@example.com spent 3 of 3", "request_id": "req-1",
		}})
	})
	router.GET("/api/free-text", func(c *gin.Context) {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "Contains Spaces and someone@example.com"}})
	})
	router.GET("/api/panics", func(c *gin.Context) { panic("boom") })
	return router
}

// queued reads what the middleware offered without running the recorder.
func queued(recorder *Recorder) []Record {
	var out []Record
	for {
		select {
		case record := <-recorder.queue:
			out = append(out, record)
		default:
			return out
		}
	}
}

func serve(router *gin.Engine, method, target string) {
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, target, nil))
}

// TestMiddlewareRecordsTheTemplateNeverThePath is the §14.8 guarantee: the mailbox id in the path, the query string
// and the response body (an address, a subject) never reach a record.
func TestMiddlewareRecordsTheTemplateNeverThePath(t *testing.T) {
	recorder, _ := NewRecorder(&memorySink{}, Config{})
	router := routerWith(recorder)
	serve(router, http.MethodGet, "/api/mailboxes/4711?token=abc&address=someone%40example.com")

	records := queued(recorder)
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	got := records[0]
	if got.RouteTemplate != "/api/mailboxes/:id" || got.Method != http.MethodGet || got.Status != http.StatusOK {
		t.Fatalf("record = %+v", got)
	}
	if got.NodeID != "node-a" || got.RequestID != "req-1" || got.ErrorCode != "" {
		t.Fatalf("record = %+v", got)
	}
	for _, field := range []string{got.RouteTemplate, got.ErrorCode, got.RuleHit, got.RequestID} {
		for _, leaked := range []string{"4711", "token", "abc", "someone", "secret", "?"} {
			if strings.Contains(field, leaked) {
				t.Fatalf("a record field carries %q: %+v", leaked, got)
			}
		}
	}
}

func TestMiddlewareReadsTheErrorCodeAndRuleHit(t *testing.T) {
	recorder, _ := NewRecorder(&memorySink{}, Config{})
	router := routerWith(recorder)
	serve(router, http.MethodPost, "/api/mailboxes")
	serve(router, http.MethodGet, "/api/free-text")

	records := queued(recorder)
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	if records[0].Status != http.StatusTooManyRequests || records[0].ErrorCode != "quota_exhausted" ||
		records[0].RuleHit != "auth_attempt_limit" {
		t.Fatalf("refusal record = %+v", records[0])
	}
	// A code that is not a machine code is dropped rather than stored: it is free text, and free text can quote
	// a request.
	if records[1].Status != http.StatusBadRequest || records[1].ErrorCode != "" {
		t.Fatalf("free-text record = %+v", records[1])
	}
}

func TestMiddlewareRecordsUnmatchedSkipsProbesAndCountsPanics(t *testing.T) {
	recorder, _ := NewRecorder(&memorySink{}, Config{})
	router := routerWith(recorder, "/healthz")
	serve(router, http.MethodGet, "/healthz")
	serve(router, http.MethodGet, "/wp-login.php?user=admin")
	serve(router, "PROPFIND", "/api/mailboxes")
	serve(router, http.MethodGet, "/api/panics")

	records := queued(recorder)
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3 (the probe is skipped): %+v", len(records), records)
	}
	if records[0].RouteTemplate != UnmatchedRoute || records[0].Status != http.StatusNotFound {
		t.Fatalf("unmatched record = %+v", records[0])
	}
	if records[1].Method != OtherMethod {
		t.Fatalf("a non-standard method was recorded as %q", records[1].Method)
	}
	if records[2].RouteTemplate != "/api/panics" || records[2].Status != http.StatusInternalServerError {
		t.Fatalf("panic record = %+v", records[2])
	}
}

func TestANilRecorderIsAPassThrough(t *testing.T) {
	router := routerWith(nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/mailboxes/1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
}

// TestOfferNeverBlocks is the bound on the request path: with nothing draining the queue, the request after the
// queue is full is dropped and counted, and the call returns at once.
func TestOfferNeverBlocks(t *testing.T) {
	recorder, _ := NewRecorder(&memorySink{}, Config{QueueSize: 2})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			recorder.Offer(Record{RequestID: "r"})
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Offer blocked on a full queue")
	}
	if _, dropped, _ := recorder.Stats(); dropped != 3 {
		t.Fatalf("dropped = %d, want 3", dropped)
	}
}

func TestRunFlushesInBatchesAndDrainsOnCancel(t *testing.T) {
	sink := &memorySink{}
	recorder, _ := NewRecorder(sink, Config{BatchSize: 3, FlushEvery: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.Run(ctx)
	}()
	for i := 0; i < 3; i++ {
		recorder.Offer(Record{RequestID: "full-batch"})
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(sink.records()) < 3 {
		if time.Now().After(deadline) {
			t.Fatal("a full batch was not flushed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Two more stay in a partial batch with an hour-long tick; cancelling must still write them.
	recorder.Offer(Record{RequestID: "tail"})
	recorder.Offer(Record{RequestID: "tail"})
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if got := len(sink.records()); got != 5 {
		t.Fatalf("written = %d, want 5", got)
	}
	if written, _, _ := recorder.Stats(); written != 5 {
		t.Fatalf("written stat = %d, want 5", written)
	}
}

// TestAHungSinkCannotHoldShutdown is the bounded exit: the final flush runs under WriteTimeout.
func TestAHungSinkCannotHoldShutdown(t *testing.T) {
	sink := &memorySink{block: make(chan struct{})}
	recorder, _ := NewRecorder(sink, Config{FlushEvery: time.Hour, WriteTimeout: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.Run(ctx)
	}()
	recorder.Offer(Record{RequestID: "stuck"})
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run waited on a hung sink past its write timeout")
	}
	if _, _, failed := recorder.Stats(); failed != 1 {
		t.Fatalf("failed = %d, want 1", failed)
	}
}

func TestAFailedWriteIsCountedNotRetried(t *testing.T) {
	sink := &memorySink{fail: errors.New("database is down")}
	recorder, _ := NewRecorder(sink, Config{BatchSize: 1, FlushEvery: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.Run(ctx)
	}()
	recorder.Offer(Record{RequestID: "lost"})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, _, failed := recorder.Stats(); failed == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed write was not counted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestValidateRefusesWhatIsNotARecord(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	valid := Record{
		OccurredAtMs: now.UnixMilli(), RequestID: "gw-1", RouteTemplate: "/api/gateway/v2/mailboxes/:id",
		Method: http.MethodGet, Status: 200, NodeID: "official", LatencyMs: 12,
	}
	if err := valid.Validate(now); err != nil {
		t.Fatalf("a valid record was refused: %v", err)
	}
	unmatched := valid
	unmatched.RouteTemplate = UnmatchedRoute
	if err := unmatched.Validate(now); err != nil {
		t.Fatalf("the unmatched template was refused: %v", err)
	}
	mutations := map[string]func(*Record){
		"query in template":   func(r *Record) { r.RouteTemplate = "/api/mailboxes?token=abc" },
		"address in template": func(r *Record) { r.RouteTemplate = "/api/someone@example.com" },
		"encoded template":    func(r *Record) { r.RouteTemplate = "/api/a%40b" },
		"relative template":   func(r *Record) { r.RouteTemplate = "api/x" },
		"free-text code":      func(r *Record) { r.ErrorCode = "owner someone@example.com" },
		"free-text rule":      func(r *Record) { r.RuleHit = "Rule With Spaces" },
		"invented method":     func(r *Record) { r.Method = "BREW" },
		"status":              func(r *Record) { r.Status = 42 },
		"missing node":        func(r *Record) { r.NodeID = "" },
		"request id":          func(r *Record) { r.RequestID = "id with space" },
		"too old":             func(r *Record) { r.OccurredAtMs = now.Add(-25 * time.Hour).UnixMilli() },
		"in the future":       func(r *Record) { r.OccurredAtMs = now.Add(time.Hour).UnixMilli() },
		"negative latency":    func(r *Record) { r.LatencyMs = -1 },
	}
	for name, mutate := range mutations {
		record := valid
		mutate(&record)
		if err := record.Validate(now); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("%s: Validate = %v, want ErrInvalidRecord", name, err)
		}
	}
}

// TestAReasonIsOneOfAFixedSetOfWords: the reason is grouped by and shown, so free text must reach the log neither from a
// handler here nor from a gateway's report.
func TestAReasonIsOneOfAFixedSetOfWords(t *testing.T) {
	recorder, _ := NewRecorder(&memorySink{}, Config{})
	router := routerWith(recorder)
	for _, reason := range append([]string{"someone@example.com", "SESSION_ENDED"}, Reasons...) {
		path := "/api/refused/" + strings.ReplaceAll(reason, "@", "-at-")
		router.GET(path, func(c *gin.Context) {
			MarkReason(c, reason)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": gin.H{"code": "authentication_required"}})
		})
		serve(router, http.MethodGet, path)
	}
	records := queued(recorder)
	if len(records) != 2+len(Reasons) {
		t.Fatalf("%d records", len(records))
	}
	now := time.UnixMilli(records[0].OccurredAtMs)
	for i, record := range records {
		want := ""
		if i >= 2 {
			want = Reasons[i-2]
		}
		if record.Reason != want {
			t.Errorf("record %d has reason %q, want %q", i, record.Reason, want)
		}
		if err := record.Validate(now); err != nil {
			t.Errorf("a record with reason %q was refused: %v", record.Reason, err)
		}
	}
	reported := records[0]
	reported.Reason = "because"
	if err := reported.Validate(now); !errors.Is(err, ErrInvalidRecord) {
		t.Errorf("a reported reason outside the set gave %v, want ErrInvalidRecord", err)
	}
}
