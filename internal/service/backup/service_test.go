//go:build sqlite_fts5

package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nexusmail/internal/config"
	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/repository/sqlite"
	"nexusmail/internal/service/account"
	"nexusmail/internal/service/oauthclient"
	"nexusmail/internal/service/pushnotify"
	"nexusmail/internal/service/tempmail"
)

const passphrase = "three short words"

// server is a self-hosted server as far as a backup is concerned, with a master key of its own.
type server struct {
	*testing.T
	*Service
	store *sqlite.Store
}

func newServer(t *testing.T, key byte, cfg config.Config) *server {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	box, err := cryptobox.New(bytes.Repeat([]byte{key}, 32))
	if err != nil {
		t.Fatal(err)
	}
	clients := oauthclient.New(store, box, cfg)
	return &server{T: t, store: store, Service: New(account.New(store, box), clients, pushnotify.New(store, box, "", false), store, store, box)}
}

func ptr[T any](value T) *T { return &value }

// must fails the test on an error and passes the value on.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// filled is the server the backup is made of. Its first account is gone, so the numbers do not begin at 1.
func filled(t *testing.T) *server {
	s, ctx := newServer(t, 1, config.Config{}), context.Background()
	gone := must(s.accounts.AddPassword(ctx, "163", "gone@example.com", "", "", "code"))
	if err := s.accounts.Delete(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	must(s.clients.Save(ctx, "gmail", "client-of-the-old", "client secret"))
	qq := must(s.accounts.AddPassword(ctx, "qq", "work@qq.com", "工作邮箱", "", "authorization code"))
	gmail := must(s.accounts.AddOAuth(ctx, "gmail", "me@gmail.com", "个人邮箱", "refresh token"))
	if err := s.store.CreateTempDomain(ctx, &domain.TempDomain{Domain: "*.temp.example", CatchAll: true, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateTempDomain(ctx, &domain.TempDomain{Domain: "off.example", Ingress: "cloudflare", Status: "disabled"}); err != nil {
		t.Fatal(err)
	}
	actions := must(json.Marshal([]map[string]any{
		{"id": "f", "type": "forward", "config": map[string]any{"account_id": gmail.ID, "to": []string{"me@elsewhere.example"}, "mode": "inline_text"}},
		{"id": "stale", "type": "forward", "config": map[string]any{"account_id": gone.ID, "to": []string{"me@elsewhere.example"}}},
		{"id": "t", "type": "telegram", "config": map[string]any{"chat_ids": []int64{5}, "message": "<b>{{subject}}</b>"}},
	}))
	secrets := must(tempmail.SealPolicySecrets(s.box, map[string]map[string]string{"t": {"bot_token": "bot token"}}))
	for _, name := range []string{"验证码", "验证码", "停用的"} {
		policy := domain.MailPolicy{Name: name, Enabled: name != "停用的", ConditionMode: "any", ConditionsJSON: `[{"field":"subject","operator":"contains","value":"码"}]`,
			ActionsJSON: string(actions), SecretsCiphertext: secrets, StopOnMatch: true}
		if err := s.store.CreateMailPolicy(ctx, &policy); err != nil {
			t.Fatal(err)
		}
	}
	must(s.push.Create(ctx, pushnotify.Input{Name: ptr("手机"), Format: ptr("ntfy"), URL: ptr("https://ntfy.example/topic"), Token: ptr("ntfytoken"), AccountIDs: &[]int64{qq.ID}, IncludeCode: ptr(true)}))
	must(s.push.Create(ctx, pushnotify.Input{Format: ptr("bark"), URL: ptr("https://bark.example/key"), Enabled: ptr(false)}))
	must(s.push.Create(ctx, pushnotify.Input{Format: ptr("json"), URL: ptr("https://stale.example/x"), AccountIDs: &[]int64{gone.ID}}))
	return s
}

func TestABackupMovesEverythingToAnotherServer(t *testing.T) {
	ctx := context.Background()
	old := filled(t)
	file, err := old.Create(ctx, passphrase, json.RawMessage(`{"signatures":{"2":"工作"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"work@qq.com", "authorization code", "refresh token", "client secret", "bot token", "ntfy", "工作"} {
		if bytes.Contains(file, []byte(private)) {
			t.Errorf("%q can be read in the file", private)
		}
	}

	moved := newServer(t, 2, config.Config{})
	// One that is there already, under the number that the old server had given another.
	must(moved.accounts.AddPassword(ctx, "qq", "first@example.com", "", "", "x"))
	preview, err := moved.Preview(ctx, passphrase, file)
	if err != nil {
		t.Fatal(err)
	}
	if accounts := must(moved.accounts.List(ctx)); len(accounts) != 1 {
		t.Fatalf("looking changed something: %d accounts", len(accounts))
	}
	plan, added, err := moved.Restore(ctx, passphrase, file)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 2 || !preview.HasPreferences || preview.Preferences != nil || string(plan.Preferences) != `{"signatures":{"2":"工作"}}` {
		t.Fatalf("added %d, preview %+v, preferences %s", len(added), preview, plan.Preferences)
	}
	// What it said it would do is what it did.
	for i := range plan.Accounts {
		if plan.Accounts[i].ID == 0 || plan.Accounts[i].SignInAgain || !plan.Accounts[i].Added {
			t.Errorf("account %+v", plan.Accounts[i])
		}
		plan.Accounts[i].ID = 0
	}
	plan.Preferences = nil
	if !reflect.DeepEqual(plan, preview) {
		t.Errorf("preview %+v\nrestored %+v", preview, plan)
	}
	if plan.Policies != (Count{Added: 3}) || plan.Domains != (Count{Added: 2}) || plan.OAuthClients != (Count{Added: 1}) || plan.PushTargets != (Count{Added: 2, LeftOut: 1}) {
		t.Errorf("plan = %+v", plan)
	}

	qq, gmail := added[0], added[1]
	if credential := must(moved.accounts.Credential(qq)); credential.Password != "authorization code" || qq.DisplayName != "工作邮箱" || qq.IMAPHost == "" {
		t.Errorf("QQ mailbox %+v, %+v", qq, credential)
	}
	if credential := must(moved.accounts.Credential(gmail)); credential.RefreshToken != "refresh token" || gmail.AuthType != "oauth2" {
		t.Errorf("Gmail mailbox %+v, %+v", gmail, credential)
	}
	if id, secret, stored := moved.clients.ClientCredentials("gmail"); id != "client-of-the-old" || secret != "client secret" || !stored {
		t.Errorf("client %q %q", id, secret)
	}
	policies := must(moved.store.ListMailPolicies(ctx))
	if len(policies) != 3 || policies[0].Name != "验证码" || policies[2].Name != "停用的" || policies[2].Enabled || !policies[0].StopOnMatch || policies[0].ConditionMode != "any" {
		t.Fatalf("policies = %+v", policies)
	}
	var actions []tempmail.PolicyAction
	if err := json.Unmarshal([]byte(policies[0].ActionsJSON), &actions); err != nil {
		t.Fatal(err)
	}
	var forward, stale tempmail.ForwardActionConfig
	_, _ = json.Unmarshal(actions[0].Config, &forward), json.Unmarshal(actions[1].Config, &stale)
	if forward.AccountID != gmail.ID || forward.To[0] != "me@elsewhere.example" || forward.Mode != "inline_text" || stale.AccountID != 0 {
		t.Errorf("forwards from %d and %d, want %d and 0", forward.AccountID, stale.AccountID, gmail.ID)
	}
	if secrets := tempmail.OpenPolicySecrets(moved.box, policies[0].SecretsCiphertext); secrets["t"]["bot_token"] != "bot token" {
		t.Errorf("secrets = %v", secrets)
	}
	targets := must(moved.push.Export(ctx))
	if len(targets) != 2 || *targets[0].URL != "https://ntfy.example/topic" || *targets[0].Token != "ntfytoken" || (*targets[0].AccountIDs)[0] != qq.ID || !*targets[0].IncludeCode || *targets[1].Enabled {
		t.Errorf("push targets = %+v", targets)
	}
	for _, item := range must(moved.store.ListTempDomains(ctx)) {
		if item.Domain == "*.temp.example" && (item.Status != "pending" || !item.CatchAll || item.Kind != "wildcard") || item.Domain == "off.example" && (item.Status != "disabled" || item.Ingress != "cloudflare") {
			t.Errorf("domain %+v", item)
		}
	}

	// Once more changes nothing, and what was edited since stays edited.
	if err := moved.store.UpdateAccountSecret(ctx, qq.ID, must(moved.box.Seal([]byte(`{"password":"newer"}`)))); err != nil {
		t.Fatal(err)
	}
	again, addedAgain, err := moved.Restore(ctx, passphrase, file)
	if err != nil || len(addedAgain) != 0 || again.Policies != (Count{Kept: 3}) || again.Domains != (Count{Kept: 2}) || again.OAuthClients != (Count{Kept: 1}) || again.PushTargets != (Count{Kept: 2, LeftOut: 1}) {
		t.Fatalf("again: %+v, %d added, %v", again, len(addedAgain), err)
	}
	for _, item := range must(moved.accounts.List(ctx)) {
		if item.ID == qq.ID && must(moved.accounts.Credential(item)).Password != "newer" {
			t.Error("a newer authorization code was put back to the old one")
		}
	}
}

// Google gives a refresh token to one client. With another one in this server's environment the mailbox has to sign in again.
func TestAMailboxOfAnotherClientHasToSignInAgain(t *testing.T) {
	ctx := context.Background()
	file := must(filled(t).Create(ctx, passphrase, nil))
	moved := newServer(t, 2, config.Config{Google: config.OAuthProvider{ClientID: "client-of-the-new", ClientSecret: "s"}})
	plan, err := moved.Preview(ctx, passphrase, file)
	if err != nil {
		t.Fatal(err)
	}
	if plan.OAuthClients != (Count{Kept: 1}) || plan.Accounts[0].SignInAgain || !plan.Accounts[1].SignInAgain || plan.HasPreferences {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestOnlyTheRightFileAndPassphraseOpen(t *testing.T) {
	ctx := context.Background()
	s := filled(t)
	file := must(s.Create(ctx, passphrase, nil))
	damaged := bytes.Clone(file)
	damaged[len(damaged)-5] ^= 1
	salted := bytes.Clone(file)
	salted[len(magic)] ^= 1
	for name, test := range map[string]struct {
		passphrase string
		file       []byte
		want       error
	}{
		"wrong passphrase": {"three short word", file, ErrPassphrase},
		"none":             {"", file, ErrPassphrase},
		"changed":          {passphrase, damaged, ErrPassphrase},
		"another salt":     {passphrase, salted, ErrPassphrase},
		"cut off":          {passphrase, file[:len(magic)+20], ErrPassphrase},
		"only the line":    {passphrase, []byte(magic), ErrPassphrase},
		"a picture":        {passphrase, []byte("\x89PNG"), ErrNotBackup},
		"empty":            {passphrase, nil, ErrNotBackup},
		"a later kind":     {passphrase, []byte("NEXUSMAIL BACKUP 2\nx"), ErrNewer},
	} {
		if _, _, err := s.Restore(ctx, test.passphrase, test.file); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
	if _, err := s.Create(ctx, "short", nil); err == nil || !strings.Contains(err.Error(), "10 characters") {
		t.Errorf("a short passphrase: %v", err)
	}
	if first := must(s.Create(ctx, passphrase, nil)); bytes.Equal(first[len(magic):len(magic)+16], file[len(magic):len(magic)+16]) {
		t.Error("two backups share a salt")
	}
}

// A backup that leaves something out without a word is found out when it is needed.
func TestNoBackupWithoutEveryCredential(t *testing.T) {
	ctx := context.Background()
	s := filled(t)
	other := must(cryptobox.New(bytes.Repeat([]byte{9}, 32)))
	accounts := must(s.accounts.List(ctx))
	if err := s.store.UpdateAccountSecret(ctx, accounts[0].ID, must(other.Seal([]byte(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, passphrase, nil); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("err = %v", err)
	}
}

func TestARuleThatIsNoneIsRefused(t *testing.T) {
	ctx := context.Background()
	s := newServer(t, 1, config.Config{})
	for _, item := range []savedPolicy{
		{ConditionMode: "none", Conditions: json.RawMessage(`[]`), Actions: json.RawMessage(`[]`)},
		{ConditionMode: "all", Conditions: json.RawMessage(`{}`), Actions: json.RawMessage(`[]`)},
		{ConditionMode: "all", Conditions: json.RawMessage(`[]`), Actions: json.RawMessage(`"x"`)},
	} {
		file := must(seal(passphrase, must(json.Marshal(contents{Domains: []savedDomain{{Domain: "a.example"}}, Policies: []savedPolicy{item}}))))
		if _, _, err := s.Restore(ctx, passphrase, file); err == nil {
			t.Errorf("%+v was taken", item)
		}
	}
	if domains := must(s.store.ListTempDomains(ctx)); len(domains) != 0 {
		t.Errorf("half of a refused backup was restored: %+v", domains)
	}
}
