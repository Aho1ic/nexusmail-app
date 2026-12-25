package gatewayv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/control/calllog"
	"nexusmail/internal/control/internalapi"
)

var reportTestKey = []byte("gateway-report-test-key-at-least-32-bytes")

// reportServer stands in for the control plane: it checks the credential's scope and keeps what it was sent.
type reportServer struct {
	mu     sync.Mutex
	paths  []string
	calls  []calllog.Record
	usage  []internalapi.UsageReport
	status int
}

func (s *reportServer) handler(t *testing.T, auth *internalapi.Authenticator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope := map[string]string{
			internalapi.CallsReportPath: internalapi.ScopeCallsReport,
			internalapi.UsageReportPath: internalapi.ScopeUsageReport,
		}[r.URL.Path]
		if _, err := auth.RequireScope(r.Header.Get(internalapi.HeaderName), scope); scope == "" || err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.paths = append(s.paths, r.URL.Path)
		switch r.URL.Path {
		case internalapi.CallsReportPath:
			var report calllog.Report
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Errorf("decode calls: %v", err)
			}
			s.calls = append(s.calls, report.Calls...)
		case internalapi.UsageReportPath:
			var report internalapi.UsageReport
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Errorf("decode usage: %v", err)
			}
			s.usage = append(s.usage, report)
		}
		if s.status != 0 {
			w.WriteHeader(s.status)
			return
		}
		_ = json.NewEncoder(w).Encode(internalapi.ReportResponse{Accepted: 1})
	}
}

func reportClientFor(t *testing.T) (*ControlReportClient, *reportServer) {
	t.Helper()
	auth, err := internalapi.NewAuthenticator(reportTestKey, "gateway", nil)
	if err != nil {
		t.Fatal(err)
	}
	server := &reportServer{}
	httpServer := httptest.NewServer(server.handler(t, auth))
	t.Cleanup(httpServer.Close)
	client, err := NewControlReportClient(httpServer.URL+"/", auth, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, server
}

func TestTheReportClientDeliversCallsUnderTheCallsScope(t *testing.T) {
	client, server := reportClientFor(t)
	records := []calllog.Record{{RouteTemplate: "/api/gateway/v2/mailboxes", Method: "POST", Status: 201, NodeID: "official"}}
	if err := client.WriteCalls(context.Background(), records); err != nil {
		t.Fatalf("WriteCalls: %v", err)
	}
	if len(server.calls) != 1 || server.calls[0].RouteTemplate != "/api/gateway/v2/mailboxes" {
		t.Fatalf("delivered = %+v", server.calls)
	}
}

func TestTheReportClientReturnsARefusal(t *testing.T) {
	client, server := reportClientFor(t)
	server.status = http.StatusBadRequest
	if err := client.WriteCalls(context.Background(), []calllog.Record{{NodeID: "official"}}); err == nil {
		t.Fatal("a refused report was reported as delivered")
	}
}

func TestTheReportClientRequiresAnAbsoluteURL(t *testing.T) {
	auth, _ := internalapi.NewAuthenticator(reportTestKey, "gateway", nil)
	for _, base := range []string{"", "control:8081", "ftp://control"} {
		if _, err := NewControlReportClient(base, auth, nil); err == nil {
			t.Errorf("base %q was accepted", base)
		}
	}
}

type countedWindow struct{ fromMs, toMs int64 }

type fakeCounter struct {
	windows []countedWindow
	fail    error
	// failAccounts fails only the count of accounts, after the days were counted.
	failAccounts error
}

func (f *fakeCounter) CountMailboxAccounts(context.Context) (int64, error) { return 34, f.failAccounts }

func (f *fakeCounter) CountUsage(_ context.Context, fromMs, toMs int64) (int64, int64, error) {
	if f.fail != nil {
		return 0, 0, f.fail
	}
	f.windows = append(f.windows, countedWindow{fromMs, toMs})
	// Distinct figures per day so the test can tell which went where.
	return int64(len(f.windows)), int64(10 * len(f.windows)), nil
}

func TestTheUsageReporterSendsYesterdayAndTodayAsUTCDays(t *testing.T) {
	client, server := reportClientFor(t)
	counter := &fakeCounter{}
	// 00:30 in UTC+8 is still the previous UTC day: the reporter must use UTC.
	now := time.Date(2027, 1, 15, 0, 30, 0, 0, time.FixedZone("UTC+8", 8*3600))
	reporter, err := NewUsageReporter(counter, client, "official", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.ReportOnce(context.Background()); err != nil {
		t.Fatalf("ReportOnce: %v", err)
	}
	yesterday := time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC)
	today := time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC)
	wantWindows := []countedWindow{
		{yesterday.UnixMilli(), today.UnixMilli()},
		{today.UnixMilli(), today.AddDate(0, 0, 1).UnixMilli()},
	}
	if len(counter.windows) != 2 || counter.windows[0] != wantWindows[0] || counter.windows[1] != wantWindows[1] {
		t.Fatalf("counted windows = %+v, want %+v", counter.windows, wantWindows)
	}
	if len(server.usage) != 1 {
		t.Fatalf("reports = %d, want 1", len(server.usage))
	}
	report := server.usage[0]
	if report.NodeID != "official" || len(report.Days) != 2 {
		t.Fatalf("report = %+v", report)
	}
	if report.Days[0] != (internalapi.UsageDay{Day: "2027-01-13", MailboxCreations: 1, MessagesReceived: 10}) ||
		report.Days[1] != (internalapi.UsageDay{Day: "2027-01-14", MailboxCreations: 2, MessagesReceived: 20}) {
		t.Fatalf("days = %+v", report.Days)
	}
}

func TestAFailedCountSendsNothing(t *testing.T) {
	client, server := reportClientFor(t)
	down := errors.New("database is down")
	for name, counter := range map[string]*fakeCounter{"the days": {fail: down}, "the accounts": {failAccounts: down}, "the self-test": {}} {
		reporter, _ := NewUsageReporter(counter, client, "official", nil)
		if name == "the self-test" {
			reporter.WithInboundProbe(&fakeProbe{fail: down})
		}
		if err := reporter.ReportOnce(context.Background()); err == nil {
			t.Fatalf("a failed count of %s was reported as sent", name)
		}
	}
	if len(server.usage) != 0 {
		t.Fatal("a partial report was sent")
	}
}

// A node without a self-test says nothing about one; a node with one says 0 until the first message arrives, which the
// control plane must not read as "not measured".
func TestTheUsageReportCarriesTheAccountsAndTheSelfTest(t *testing.T) {
	client, server := reportClientFor(t)
	reporter, _ := NewUsageReporter(&fakeCounter{}, client, "official", nil)
	probe := &fakeProbe{}
	send := func() internalapi.UsageReport {
		t.Helper()
		if err := reporter.ReportOnce(context.Background()); err != nil {
			t.Fatalf("ReportOnce: %v", err)
		}
		return server.usage[len(server.usage)-1]
	}
	report := send()
	if report.MailboxAccounts == nil || *report.MailboxAccounts != 34 {
		t.Errorf("mailbox accounts = %v, want 34", report.MailboxAccounts)
	}
	if report.InboundProbeAtMs != nil {
		t.Errorf("a node without a self-test reports %d", *report.InboundProbeAtMs)
	}
	reporter.WithInboundProbe(probe)
	if report := send(); report.InboundProbeAtMs == nil || *report.InboundProbeAtMs != 0 {
		t.Errorf("before the first arrival = %v, want 0", report.InboundProbeAtMs)
	}
	probe.arrivals = []int64{1_800_000_000_000}
	if report := send(); report.InboundProbeAtMs == nil || *report.InboundProbeAtMs != 1_800_000_000_000 {
		t.Errorf("after an arrival = %v", report.InboundProbeAtMs)
	}
}

func TestTheUsageReporterStopsWithItsContext(t *testing.T) {
	client, _ := reportClientFor(t)
	reporter, _ := NewUsageReporter(&fakeCounter{}, client, "official", nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reporter.Run(ctx, time.Hour)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}
