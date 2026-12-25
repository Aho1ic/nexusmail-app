package gatewayv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nexusmail/internal/control/calllog"
	"nexusmail/internal/control/internalapi"
)

// The gateway's two reports to the control plane (internalapi.CallsReportPath and UsageReportPath).
//
// The gateway is the authority for its request log and for its committed counts, and the admin console reads both
// from the control database. The gateway therefore pushes them; the control plane never reads the gateway
// database, and the admin console holds no credential for it. Why:
// .agents/notes/implemented/architecture/2026-12-04-gateway-metrics-reported-to-control.md.

// ControlReportClient delivers reports to the control plane. It is the gateway's `calllog.Sink`.
type ControlReportClient struct {
	callsURL string
	usageURL string
	auth     *internalapi.Authenticator
	client   *http.Client
}

// NewControlReportClient builds the client over the control plane's base URL.
func NewControlReportClient(baseURL string, auth *internalapi.Authenticator, client *http.Client) (*ControlReportClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	parsed, err := url.Parse(base)
	if base == "" || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("the report client requires an absolute http or https base URL")
	}
	if auth == nil {
		return nil, errors.New("the report client requires the internal authenticator")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &ControlReportClient{
		callsURL: base + internalapi.CallsReportPath,
		usageURL: base + internalapi.UsageReportPath,
		auth:     auth, client: client,
	}, nil
}

// WriteCalls delivers one batch of request log rows. A refused or failed delivery is returned to the recorder,
// which counts the batch as lost: the log is operational detail, and retrying would hold memory for an outage.
func (c *ControlReportClient) WriteCalls(ctx context.Context, records []calllog.Record) error {
	return c.post(ctx, c.callsURL, internalapi.ScopeCallsReport, calllog.Report{Calls: records})
}

// ReportUsage delivers the committed counts for some UTC days.
func (c *ControlReportClient) ReportUsage(ctx context.Context, report internalapi.UsageReport) error {
	return c.post(ctx, c.usageURL, internalapi.ScopeUsageReport, report)
}

func (c *ControlReportClient) post(ctx context.Context, target, scope string, body any) error {
	credential, err := c.auth.Issue("gateway", []string{scope}, time.Minute, "")
	if err != nil {
		return fmt.Errorf("issue internal credential: %w", err)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set(internalapi.HeaderName, credential)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(request)
	if err != nil {
		return fmt.Errorf("deliver the %s report: %w", scope, err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the control plane refused the %s report with %d", scope, response.StatusCode)
	}
	return nil
}

// UsageCounter reads the committed counts for a half-open window from the gateway's own ledger.
//
// Creations are ledger rows (one per created mailbox, deduplicated by operation id); received messages are
// accepted receipts with a stored message. Both are read across tenants, which is why only the PostgreSQL store's
// owner connection implements it.
type UsageCounter interface {
	CountUsage(ctx context.Context, fromMs, toMs int64) (mailboxCreations, messagesReceived int64, err error)
	// CountMailboxAccounts is how many accounts ever created a mailbox, as far as the ledger still shows: one
	// number, never which accounts.
	CountMailboxAccounts(ctx context.Context) (int64, error)
}

// UsageSender delivers a usage report; ControlReportClient is the production one.
type UsageSender interface {
	ReportUsage(ctx context.Context, report internalapi.UsageReport) error
}

// UsageReporter sends today's and yesterday's committed counts to the control plane on an interval.
//
// It sends totals, not increments: a repeated report is idempotent, and the control plane keeps the larger of the
// stored and reported figure for a day, so a purge that removes receipts after a day has been reported cannot
// lower it. Yesterday is included so the last minutes before midnight are counted once the day has closed.
type UsageReporter struct {
	counter UsageCounter
	sender  UsageSender
	nodeID  string
	now     func() time.Time
	// probe is where the inbound self-test's arrival is read from, nil when this node has no self-test.
	probe InboundProbeStore
}

// WithInboundProbe adds the inbound self-test's last arrival to every report. Without it the report says nothing
// about one, which the control plane reads as "not measured".
func (r *UsageReporter) WithInboundProbe(store InboundProbeStore) { r.probe = store }

// NewUsageReporter builds the reporter.
func NewUsageReporter(counter UsageCounter, sender UsageSender, nodeID string, now func() time.Time) (*UsageReporter, error) {
	if counter == nil {
		return nil, errors.New("the usage reporter requires a counter")
	}
	if sender == nil {
		return nil, errors.New("the usage reporter requires a sender")
	}
	if strings.TrimSpace(nodeID) == "" {
		return nil, errors.New("the usage reporter requires a node id")
	}
	if now == nil {
		now = time.Now
	}
	return &UsageReporter{counter: counter, sender: sender, nodeID: nodeID, now: now}, nil
}

// ReportOnce counts yesterday and today (UTC) and sends both.
func (r *UsageReporter) ReportOnce(ctx context.Context) error {
	now := r.now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	report := internalapi.UsageReport{NodeID: r.nodeID}
	for _, day := range []time.Time{today.AddDate(0, 0, -1), today} {
		creations, received, err := r.counter.CountUsage(ctx, day.UnixMilli(), day.AddDate(0, 0, 1).UnixMilli())
		if err != nil {
			return fmt.Errorf("count usage for %s: %w", day.Format("2006-01-02"), err)
		}
		report.Days = append(report.Days, internalapi.UsageDay{
			Day: day.Format("2006-01-02"), MailboxCreations: creations, MessagesReceived: received,
		})
	}
	accounts, err := r.counter.CountMailboxAccounts(ctx)
	if err != nil {
		return fmt.Errorf("count the accounts with a mailbox: %w", err)
	}
	report.MailboxAccounts = &accounts
	if r.probe != nil {
		arrivedAtMs, err := r.probe.InboundProbeAt(ctx)
		if err != nil {
			return fmt.Errorf("read the inbound self-test's arrival: %w", err)
		}
		report.InboundProbeAtMs = &arrivedAtMs
	}
	return r.sender.ReportUsage(ctx, report)
}

// DefaultUsageReportInterval is how often the counts are sent. A day's figure is at most this stale on the
// overview, and a message purged within one interval of arriving is the only one the report can miss.
const DefaultUsageReportInterval = 5 * time.Minute

// Run reports at once and then on every interval until ctx is cancelled; its return is the exit a composition
// root joins on. A failed pass is logged and the next one tries again with fresh totals, so nothing is queued.
func (r *UsageReporter) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultUsageReportInterval
	}
	pass := func() {
		if err := r.ReportOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("reporting usage to the control plane failed; the next pass sends fresh totals", "err", err)
		}
	}
	pass()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}
