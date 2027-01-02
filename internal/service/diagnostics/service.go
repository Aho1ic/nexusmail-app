// Package diagnostics writes the report an owner can send along when something does not work. It says what version runs
// where, how each mailbox does and what went wrong lately. It is built from a list of things it may say, not by taking
// things out: no address, name, folder, subject, server of the owner's or credential is in it, and a mailbox is its number,
// the same as in the log's lines. Only what came from outside, such as a server's answer, is searched for such things.
//
// Its form is that of the apps' report, so the feedback board reads both (internal/feedback/logs).
package diagnostics

import (
	"context"
	"fmt"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"time"

	"nexusmail/internal/config"
	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider"
	"nexusmail/internal/version"
)

// Repo is what the report reads.
type Repo interface {
	ListAccounts(context.Context) ([]domain.Account, error)
	ListMailboxes(context.Context, int64) ([]domain.Mailbox, error)
	ListPushTargets(context.Context) ([]domain.PushTarget, error)
	ListTempDomains(context.Context) ([]domain.TempDomain, error)
	ListGatewayLogs(context.Context, ports.GatewayLogFilter) (ports.GatewayLogPage, error)
	StoreStats(context.Context) (ports.StoreStats, error)
}

type Service struct {
	cfg     config.Config
	repo    Repo
	log     *Recorder
	started time.Time
	now     func() time.Time
}

// New returns a service. log may be nil, and the report has no recent failures then.
func New(cfg config.Config, repo Repo, log *Recorder) *Service {
	return &Service{cfg: cfg, repo: repo, log: log, started: time.Now(), now: time.Now}
}

// publicDomains are those a mail address tells nothing by.
var publicDomains = []string{"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "msn.com", "qq.com", "foxmail.com", "163.com", "126.com", "yeah.net", "icloud.com", "me.com", "mac.com"}

// Report writes the report. A part that cannot be read says so in its place: a broken database is when it is needed.
func (s *Service) Report(ctx context.Context) string {
	var out strings.Builder
	now := s.now().UTC()
	fmt.Fprintf(&out, "NexusMail diagnostics report (self-hosted server)\ngenerated: %s\napp: NexusMail %s (server)\nsystem: %s %s %s\n",
		stamp(now.UnixMilli()), orNone(strings.TrimPrefix(version.Value, "v")), runtime.GOOS, runtime.GOARCH, runtime.Version())
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	fmt.Fprintf(&out, "up since: %s\nprocess: %d CPUs, %d goroutines, %s in use\n", stamp(s.started.UnixMilli()), runtime.NumCPU(), runtime.NumGoroutine(), size(int64(memory.Sys)))
	s.settings(&out)
	s.database(ctx, &out)

	accounts, err := s.repo.ListAccounts(ctx)
	section(&out, "Mailboxes", len(accounts), err)
	boxes := make(map[int64][]domain.Mailbox, len(accounts))
	for _, account := range accounts {
		boxes[account.ID], _ = s.repo.ListMailboxes(ctx, account.ID)
	}
	hide := newHider(s.private(ctx, accounts, boxes))
	for _, account := range accounts {
		s.mailbox(&out, hide, account, boxes[account.ID])
	}

	targets, err := s.repo.ListPushTargets(ctx)
	section(&out, "Push targets", len(targets), err)
	for i, target := range targets {
		fmt.Fprintf(&out, "- %d  format=%s  enabled=%t  failures=%d  last-delivered=%s\n", i+1, target.Format, target.Enabled, target.Failures, stamp(target.LastDeliveredAt))
		if target.LastError != "" {
			fmt.Fprintf(&out, "    %s\n", hide.hide(target.LastError))
		}
	}
	s.gatewayLog(ctx, &out, hide)
	s.failures(&out, hide)
	return out.String()
}

func (s *Service) settings(out *strings.Builder) {
	// In the words of the apps' report, which the board looks for.
	proxy := "none"
	if at, err := url.Parse(s.cfg.MailProxyURL); err == nil && at.Scheme != "" {
		proxy = at.Scheme
	}
	fmt.Fprintf(out, "mail proxy: %s\n\n== Settings\n", proxy)
	public := "not set"
	if at, err := url.Parse(s.cfg.PublicURL); err == nil && at.Scheme != "" {
		public = at.Scheme
		if host := at.Hostname(); host == "localhost" || host == "127.0.0.1" || host == "::1" {
			public += ", this machine only"
		}
	}
	for _, item := range []struct {
		name  string
		value any
	}{
		{"public address", public},
		{"trusted proxies", len(s.cfg.TrustedProxies)},
		{"log level", orNone(s.cfg.LogLevel)},
		{"google client in environment", s.cfg.Google.ClientID != ""},
		{"microsoft client in environment", s.cfg.Microsoft.ClientID != ""},
		{"translation", s.cfg.TranslateURL != ""},
		{"signed inbound", s.cfg.InboundSecret != ""},
		{"lmtp", s.cfg.LMTPAddr != ""},
		{"mx host", s.cfg.GatewayMXHost != ""},
		{"private targets allowed", s.cfg.PolicyAllowPrivateTargets},
		{"blob cache", size(s.cfg.BlobCacheBytes)},
		{"largest outgoing mail", size(s.cfg.MaxOutboundBytes)},
	} {
		fmt.Fprintf(out, "%s: %v\n", item.name, item.value)
	}
}

func (s *Service) database(ctx context.Context, out *strings.Builder) {
	stats, err := s.repo.StoreStats(ctx)
	fmt.Fprintf(out, "\n== Database\n")
	if err != nil {
		fmt.Fprintf(out, "(cannot be read: %s)\n", newHider(nil).hide(err.Error()))
		return
	}
	fmt.Fprintf(out, "migration: %d\nsize: %s, and %s in %d files\n", stats.Schema, size(stats.Bytes), size(stats.BlobBytes), stats.Blobs)
	for _, count := range stats.Counts {
		fmt.Fprintf(out, "%s: %d\n", count.Name, count.Count)
	}
}

func (s *Service) mailbox(out *strings.Builder, hide hider, account domain.Account, boxes []domain.Mailbox) {
	health := account.Status
	if health == "connected" {
		health = "healthy"
	}
	var newest, oldest int64
	roles := map[string]int{}
	for _, box := range boxes {
		roles[box.Role]++
		if box.LastSyncAt == nil || (box.Role != "inbox" && box.SyncMode == "lazy") {
			continue
		}
		if *box.LastSyncAt > newest {
			newest = *box.LastSyncAt
		}
		if oldest == 0 || *box.LastSyncAt < oldest {
			oldest = *box.LastSyncAt
		}
	}
	connected := int64(0)
	if account.LastConnectedAt != nil {
		connected = *account.LastConnectedAt
	}
	fmt.Fprintf(out, "- account %d  provider=%s  sign-in=%s  health=%s\n", account.ID, account.Provider, account.AuthType, health)
	fmt.Fprintf(out, "    last connected %s, folders synced between %s and %s\n", stamp(connected), stamp(oldest), stamp(newest))
	names := make([]string, 0, len(roles))
	for role, count := range roles {
		names = append(names, fmt.Sprintf("%s %d", role, count))
	}
	slices.Sort(names)
	fmt.Fprintf(out, "    folders: %s\n", orNone(strings.Join(names, ", ")))
	if account.LastError != nil && *account.LastError != "" {
		fmt.Fprintf(out, "    last error: %s\n", hide.hide(*account.LastError))
	}
}

// private is what the owner's things are called. A server may say any of it back in an error.
func (s *Service) private(ctx context.Context, accounts []domain.Account, boxes map[int64][]domain.Mailbox) []string {
	var names []string
	for _, account := range accounts {
		names = append(names, account.Email, account.Username)
		if local, at, ok := strings.Cut(account.Email, "@"); ok {
			names = append(names, local)
			if !slices.Contains(publicDomains, strings.ToLower(at)) {
				names = append(names, at)
			}
		}
		preset, err := provider.Get(account.Provider)
		if err != nil || preset.IMAPHost != account.IMAPHost {
			names = append(names, account.IMAPHost)
		}
		if err != nil || preset.SMTPHost != account.SMTPHost {
			names = append(names, account.SMTPHost)
		}
		for _, box := range boxes[account.ID] {
			if box.Role == "custom" {
				names = append(names, box.RemoteName, box.DisplayName)
			}
		}
	}
	domains, _ := s.repo.ListTempDomains(ctx)
	for _, item := range domains {
		names = append(names, item.Domain, item.BaseDomain)
	}
	if at, err := url.Parse(s.cfg.PublicURL); err == nil && at.Hostname() != "localhost" {
		names = append(names, at.Hostname())
	}
	if at, err := url.Parse(s.cfg.MailProxyURL); err == nil && at.User != nil {
		names = append(names, at.Hostname(), at.User.Username())
	}
	return append(names, s.cfg.GatewayMXHost)
}

// gatewayLog is what the temporary mailboxes' own log has of warnings. The address or the rule a line is about stays out.
func (s *Service) gatewayLog(ctx context.Context, out *strings.Builder, hide hider) {
	var items []domain.GatewayLog
	var failed error
	for _, level := range []string{"warn", "error"} {
		page, err := s.repo.ListGatewayLogs(ctx, ports.GatewayLogFilter{Level: level, Limit: 50})
		if err != nil {
			failed = err
		}
		items = append(items, page.Items...)
	}
	slices.SortStableFunc(items, func(a, b domain.GatewayLog) int { return int(a.CreatedAt - b.CreatedAt) })
	section(out, "Temporary mail warnings", len(items), failed)
	for _, item := range items {
		fmt.Fprintf(out, "%s %s.%s %s: %s\n", stamp(item.CreatedAt), item.Module, item.Action, item.Status, hide.hide(item.Message))
	}
}

func (s *Service) failures(out *strings.Builder, hide hider) {
	if s.log == nil {
		return
	}
	kept, total := s.log.kept.snapshot()
	fmt.Fprintf(out, "\n== Recent failures (%d since the start, newest last)\n", total)
	if len(kept) == 0 {
		out.WriteString("(none)\n")
	}
	for _, item := range kept {
		fmt.Fprintf(out, "%s %s %s\n", stamp(item.at.UnixMilli()), item.text, hide.hide(item.details))
	}
}

func section(out *strings.Builder, name string, count int, err error) {
	fmt.Fprintf(out, "\n== %s (%d)\n", name, count)
	switch {
	case err != nil:
		fmt.Fprintf(out, "(cannot be read: %s)\n", newHider(nil).hide(err.Error()))
	case count == 0:
		out.WriteString("(none)\n")
	}
}

func stamp(ms int64) string {
	if ms <= 0 {
		return "never"
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func size(bytes int64) string {
	if bytes < 1<<20 {
		return fmt.Sprintf("%d KB", (bytes+1023)>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(bytes)/(1<<20))
}

func orNone(text string) string {
	if text == "" {
		return "none"
	}
	return text
}
