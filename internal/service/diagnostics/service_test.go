//go:build sqlite_fts5

package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/config"
	"nexusmail/internal/domain"
	"nexusmail/internal/repository/sqlite"
)

// Everything of the owner's that is put in below. None of it may come out.
var ownersThings = []string{
	"zhangsan.private", "zhang-family.example", "客户资料", "mail.zhang-family.example", "inbox.temp-zone.example", "nexus.zhang-family.example",
	"friend@elsewhere.example", "hunter2hunter2", "wkqxmzpabcdefgh", "bk4Zt9Qm2Lx7Rv5Ws8Yp", "ntfy.zhang-family.example", "我的规则", "http://10.0.0.9:7890",
}

func TestTheReportSaysWhatIsWrongAndNothingOfTheOwners(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UnixMilli()
	account := domain.Account{Email: "zhangsan.private@zhang-family.example", DisplayName: "张三", Username: "zhangsan.private", Provider: "gmail", AuthType: "oauth2",
		IMAPHost: "mail.zhang-family.example", IMAPPort: 993, IMAPTLSMode: "implicit", SMTPHost: "mail.zhang-family.example", SMTPPort: 465, SMTPTLSMode: "implicit",
		SecretCiphertext: []byte("sealed"), Status: "error", CreatedAt: now, UpdatedAt: now}
	if err := store.CreateAccount(ctx, &account); err != nil {
		t.Fatal(err)
	}
	folder := domain.Mailbox{AccountID: account.ID, RemoteName: "客户资料", DisplayName: "客户资料", Role: "custom", SyncMode: "lazy", CreatedAt: now, UpdatedAt: now}
	if err := store.UpsertMailbox(ctx, &folder); err != nil {
		t.Fatal(err)
	}
	refused := "login to mail.zhang-family.example: NO [AUTHENTICATIONFAILED] zhangsan.private password: hunter2hunter2 refused"
	if err := store.UpdateAccountStatus(ctx, account.ID, "error", &refused); err != nil {
		t.Fatal(err)
	}
	target := domain.PushTarget{ID: "p1", Name: "手机", Format: "ntfy", URLCiphertext: []byte("sealed"), URLHint: "ntfy.zhang-family.example", Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now}
	if err := store.CreatePushTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordPushDelivery(ctx, target.ID, 1, "post https://ntfy.zhang-family.example/bk4Zt9Qm2Lx7Rv5Ws8Yp: i/o timeout", now, 5); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateTempDomain(ctx, &domain.TempDomain{Domain: "inbox.temp-zone.example", BaseDomain: "inbox.temp-zone.example", Kind: "exact", Ingress: "direct", Status: "active", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendGatewayLog(ctx, &domain.GatewayLog{Module: "policy", Level: "warn", Action: "webhook", Status: "failed", Target: "我的规则", Message: "HTTP 503 from a@inbox.temp-zone.example; next try in 5 min", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	log := NewRecorder(slog.NewTextHandler(io.Discard, nil))
	logger := slog.New(log).With("component", "imap")
	logger.Info("nothing wrong", "email", "friend@elsewhere.example")
	logger.Error("mail account sync failed", "account_id", account.ID, "status", "error", "error", errors.New(refused), "stack", "goroutine 1")
	logger.WithGroup("smtp").Warn("delivery refused", "error", "550 <friend@elsewhere.example> no such user; select 客户资料; token=wkqxmzpabcdefgh")
	logger.Warn("x509", "error", "x509: certificate signed by unknown authority, dial tcp 142.250.0.109:993")

	cfg := config.Config{PublicURL: "https://nexus.zhang-family.example", MailProxyURL: "socks5h://10.0.0.9:7890", InboundSecret: "wkqxmzpabcdefgh", APIKey: "hunter2hunter2", LogLevel: "info"}
	report := New(cfg, store, log).Report(ctx)
	for _, private := range append(ownersThings, "张三", "手机", "10.0.0.9", "goroutine 1", "nothing wrong") {
		if strings.Contains(report, private) {
			t.Errorf("the report has %q in it", private)
		}
	}
	for _, want := range []string{
		"NexusMail diagnostics report", "mail proxy: socks5h\n", "public address: https\n", "signed inbound: true", "migration: ", "messages: 0", "temporary domains: 1",
		"- account 1  provider=gmail  sign-in=oauth2  health=error", "NO [AUTHENTICATIONFAILED]", "folders: custom 1",
		"format=ntfy  enabled=true  failures=1", "i/o timeout", "policy.webhook failed: HTTP 503", "next try in 5 min",
		"== Recent failures (3 since the start", "mail account sync failed component=imap account_id=1 status=error", "delivery refused component=imap smtp.error=550", "x509: certificate signed by unknown authority, dial tcp 142.250.0.109:993",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not say %q", want)
		}
	}
	if t.Failed() {
		t.Log(report)
	}
}

// What is broken is what the report is for.
func TestABrokenDatabaseStillHasAReport(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	report := New(config.Config{}, store, nil).Report(context.Background())
	if strings.Count(report, "(cannot be read: ") != 4 || !strings.Contains(report, "generated: ") {
		t.Fatalf("report:\n%s", report)
	}
}

func TestOnlyTheLatestAreKept(t *testing.T) {
	log := NewRecorder(slog.NewTextHandler(io.Discard, nil))
	logger := slog.New(log)
	for i := range keptLines + 7 {
		logger.Warn(fmt.Sprintf("line %d", i), "long", strings.Repeat("x ", 5*maxLine))
	}
	kept, total := log.kept.snapshot()
	if len(kept) != keptLines || total != keptLines+7 || kept[0].text != "line 7" || kept[keptLines-1].text != fmt.Sprintf("line %d", keptLines+6) {
		t.Fatalf("kept %d of %d, from %q to %q", len(kept), total, kept[0].text, kept[len(kept)-1].text)
	}
}

func TestHide(t *testing.T) {
	h := newHider([]string{"", "ab", "zhangsan", "zhangsan.private", "a+b(c"})
	for in, want := range map[string]string{
		"dial tcp 1.2.3.4:993: i/o timeout":                                       "dial tcp 1.2.3.4:993: i/o timeout",
		"lookup imap.gmail.com: no such host":                                     "lookup imap.gmail.com: no such host",
		"rcpt to <Some.One+x@host.example>: 550":                                  "rcpt to <" + cover + ">: 550",
		"Zhangsan.private and ZHANGSAN, a+b(c":                                    cover + " and " + cover + ", " + cover,
		"authorization: Bearer abc.def":                                           "authorization: Bearer " + cover,
		`{"refresh_token":"1//0gXYZ"}`:                                            `{"refresh_token":"` + cover + `"}`,
		"授权码：x 授权码: abcdwxyz":                                                     "授权码：x 授权码: " + cover,
		"Post \"https://user:pw@api.example.com/bot1:AAE/send?x=1\": EOF":         "Post \"https://api.example.com/…\": EOF",
		"trace 0f8fad5b-d9cb-469f-a165-70867728950e inline_mailbox_not_connected": "trace " + cover + " inline_mailbox_not_connected",
		"two\nlines \x01":                                                         "two lines \x01",
	} {
		if got := h.hide(in); got != want {
			t.Errorf("hide(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}
