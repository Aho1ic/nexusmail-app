package internalapi

// The gateway's two reports to the control plane: its request log rows and its daily committed counts.
//
// They exist because the admin console reads both from the control database and has no credential for the gateway
// database. The gateway is the authority for both facts and pushes them here; nothing on the control side reads
// the gateway. Why the figures travel this way:
// .agents/notes/implemented/architecture/2026-12-04-gateway-metrics-reported-to-control.md.
const (
	// CallsReportPath takes a batch of the gateway's request log rows (`calllog.Report`).
	CallsReportPath = "/internal/v1/reports/calls"
	// UsageReportPath takes the gateway's committed counts per UTC day (`UsageReport`).
	UsageReportPath = "/internal/v1/reports/usage"
)

// MaxReportedCalls bounds one calls report, so a single request cannot ask the control plane to write an unbounded
// batch. The gateway's recorder flushes in smaller batches than this.
const MaxReportedCalls = 500

// MaxReportedDays bounds one usage report. The gateway sends today and yesterday.
const MaxReportedDays = 7

// UsageReport is the gateway's committed counts for some UTC days.
type UsageReport struct {
	// NodeID names the reporting node, for the control plane's log line.
	NodeID string     `json:"node_id"`
	Days   []UsageDay `json:"days"`
	// MailboxAccounts is how many accounts ever created a mailbox, as the gateway's ledger still holds them: one
	// number, never which accounts. nil when the reporter does not count them.
	MailboxAccounts *int64 `json:"mailbox_accounts,omitempty"`
	// InboundProbeAtMs is when the last self-test message reached the gateway, or 0 when none has. nil when the node
	// has no probe address.
	InboundProbeAtMs *int64 `json:"inbound_probe_at_ms,omitempty"`
}

// UsageDay is one UTC day's committed counts, read from the gateway's own ledger.
//
// The counts are totals for the whole day as the gateway's database holds them at the time of the report, not
// increments, so a repeated report is idempotent and two nodes sharing one database report the same figure.
type UsageDay struct {
	// Day is the UTC day, "2006-01-02".
	Day string `json:"day"`
	// MailboxCreations is the committed creations: ledger rows, one per created mailbox (deduplicated by
	// operation id).
	MailboxCreations int64 `json:"mailbox_creations"`
	// MessagesReceived is the committed distinct messages: accepted receipts with a stored message. A rejected
	// fourth message and a redelivery are not counted.
	MessagesReceived int64 `json:"messages_received"`
}

// ReportResponse acknowledges a report.
type ReportResponse struct {
	Accepted     int   `json:"accepted"`
	ServerTimeMs int64 `json:"server_time_ms"`
}
