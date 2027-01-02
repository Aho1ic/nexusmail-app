// Package backup writes what the owner set up on a self-hosted server into one file under a passphrase, and puts it into
// another server. Rules (.agents/notes/implemented/feature/2027-01-02-self-hosted-backup-and-sign-in-code.md):
//   - In it: the mailbox accounts with their credentials, the OAuth clients entered on the page, the temporary domains, the
//     rules with their secrets, the push targets, and the settings of the browser that asked. Not in it: mail, drafts, API
//     tokens, shares, paired devices and the sign-in code.
//   - Credentials leave the server only inside the sealed file, and nothing of the contents is logged.
//   - Restoring adds what is missing and changes nothing that is there, so doing it twice is the same as once, and a restore
//     that stopped halfway is finished by doing it again.
//   - The numbers of accounts are another server's: rules, push targets and the browser's settings get the new ones.
package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/account"
	"nexusmail/internal/service/oauthclient"
	"nexusmail/internal/service/pushnotify"
	"nexusmail/internal/service/tempmail"
)

// ErrUnreadable is a credential stored here that this server's master key does not open. A backup without it would look
// whole, so there is none.
var ErrUnreadable = errors.New("a stored credential cannot be opened with this server's master key")

// maxOf bounds each kind of thing in a file.
const maxOf = 1000

type Service struct {
	accounts *account.Service
	clients  *oauthclient.Service
	push     *pushnotify.Service
	policies ports.MailPolicyRepo
	domains  ports.TempDomainRepo
	box      *cryptobox.Box
	now      func() time.Time
}

func New(accounts *account.Service, clients *oauthclient.Service, push *pushnotify.Service, policies ports.MailPolicyRepo, domains ports.TempDomainRepo, box *cryptobox.Box) *Service {
	return &Service{accounts: accounts, clients: clients, push: push, policies: policies, domains: domains, box: box, now: time.Now}
}

// contents is what is sealed. A field that a later version adds is passed over by this one; what this one could not do without
// gets another number in the file's first line.
type contents struct {
	CreatedAt    int64              `json:"created_at"`
	Accounts     []savedAccount     `json:"accounts"`
	OAuthClients []savedClient      `json:"oauth_clients"`
	Domains      []savedDomain      `json:"domains"`
	Policies     []savedPolicy      `json:"policies"`
	PushTargets  []pushnotify.Input `json:"push_targets"`
	// Preferences are the browser's, as it wrote them; only the browser reads them.
	Preferences json.RawMessage `json:"preferences,omitempty"`
}

type savedAccount struct {
	// ID is the account's number on the server that wrote the file.
	ID          int64              `json:"id"`
	Email       string             `json:"email"`
	DisplayName string             `json:"display_name"`
	Provider    string             `json:"provider"`
	Username    string             `json:"username"`
	Credential  account.Credential `json:"credential"`
	// ClientID is the OAuth client the refresh token belongs to. Another client cannot use it.
	ClientID string `json:"client_id,omitempty"`
}

type savedClient struct {
	Provider     string `json:"provider"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type savedDomain struct {
	Domain   string `json:"domain"`
	Ingress  string `json:"ingress"`
	CatchAll bool   `json:"catch_all"`
	Disabled bool   `json:"disabled"`
}

type savedPolicy struct {
	Name          string                       `json:"name"`
	Enabled       bool                         `json:"enabled"`
	ConditionMode string                       `json:"condition_mode"`
	Conditions    json.RawMessage              `json:"conditions"`
	Actions       json.RawMessage              `json:"actions"`
	Secrets       map[string]map[string]string `json:"secrets,omitempty"`
	StopOnMatch   bool                         `json:"stop_on_match"`
}

// Summary says how much a backup made now would hold.
type Summary struct {
	Accounts     int `json:"accounts"`
	OAuthClients int `json:"oauth_clients"`
	Domains      int `json:"domains"`
	Policies     int `json:"policies"`
	PushTargets  int `json:"push_targets"`
}

func (s *Service) Summary(ctx context.Context) (Summary, error) {
	held, err := s.collect(ctx)
	if err != nil {
		return Summary{}, err
	}
	return Summary{Accounts: len(held.Accounts), OAuthClients: len(held.OAuthClients), Domains: len(held.Domains), Policies: len(held.Policies), PushTargets: len(held.PushTargets)}, nil
}

// Create writes a backup. preferences are the asking browser's settings, or nil.
func (s *Service) Create(ctx context.Context, passphrase string, preferences json.RawMessage) ([]byte, error) {
	held, err := s.collect(ctx)
	if err != nil {
		return nil, err
	}
	held.CreatedAt, held.Preferences = s.now().UnixMilli(), preferences
	plain, err := json.Marshal(held)
	if err != nil {
		return nil, err
	}
	return seal(passphrase, plain)
}

func (s *Service) collect(ctx context.Context) (contents, error) {
	var held contents
	accounts, err := s.accounts.List(ctx)
	if err != nil {
		return held, err
	}
	for _, item := range accounts {
		credential, err := s.accounts.Credential(item)
		if err != nil {
			return held, ErrUnreadable
		}
		saved := savedAccount{ID: item.ID, Email: item.Email, DisplayName: item.DisplayName, Provider: item.Provider, Username: item.Username, Credential: credential}
		if item.AuthType == "oauth2" {
			saved.ClientID = s.clientID(item.Provider)
		}
		held.Accounts = append(held.Accounts, saved)
	}
	for _, status := range s.clients.List() {
		if id, secret, stored := s.clients.ClientCredentials(status.Provider); stored {
			held.OAuthClients = append(held.OAuthClients, savedClient{Provider: status.Provider, ClientID: id, ClientSecret: secret})
		}
	}
	domains, err := s.domains.ListTempDomains(ctx)
	if err != nil {
		return held, err
	}
	for _, item := range domains {
		held.Domains = append(held.Domains, savedDomain{Domain: item.Domain, Ingress: item.Ingress, CatchAll: item.CatchAll, Disabled: item.Status == "disabled"})
	}
	policies, err := s.policies.ListMailPolicies(ctx)
	if err != nil {
		return held, err
	}
	for _, item := range policies {
		secrets, err := tempmail.OpenPolicySecretsForUpdate(s.box, item.SecretsCiphertext)
		if err != nil {
			return held, ErrUnreadable
		}
		held.Policies = append(held.Policies, savedPolicy{Name: item.Name, Enabled: item.Enabled, ConditionMode: item.ConditionMode,
			Conditions: rawList(item.ConditionsJSON), Actions: rawList(item.ActionsJSON), Secrets: secrets, StopOnMatch: item.StopOnMatch})
	}
	if held.PushTargets, err = s.push.Export(ctx); err != nil {
		return held, ErrUnreadable
	}
	return held, nil
}

// rawList keeps a stored list as it is. One that is no JSON does nothing where it is, and would keep the whole from being
// written.
func rawList(text string) json.RawMessage {
	if !json.Valid([]byte(text)) {
		return json.RawMessage("[]")
	}
	return json.RawMessage(text)
}

// clientID is the OAuth client this server signs in to a provider with, from the page or the environment.
func (s *Service) clientID(provider string) string {
	status, err := s.clients.Status(provider)
	if err != nil {
		return ""
	}
	return status.ClientID
}

// Plan is what a restore will do, or did.
type Plan struct {
	CreatedAt    int64         `json:"created_at"`
	Accounts     []PlanAccount `json:"accounts"`
	OAuthClients Count         `json:"oauth_clients"`
	Domains      Count         `json:"domains"`
	Policies     Count         `json:"policies"`
	PushTargets  Count         `json:"push_targets"`
	// HasPreferences says that there are settings of the browser that made the backup. Preferences are they, with that
	// server's account numbers; a preview leaves them out.
	HasPreferences bool            `json:"has_preferences"`
	Preferences    json.RawMessage `json:"preferences,omitempty"`
}

// PlanAccount is one mailbox of the file.
type PlanAccount struct {
	// BackupID is its number in the file, ID the one it has here: 0 before a restore added it.
	BackupID int64  `json:"backup_id"`
	ID       int64  `json:"id"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
	// Added is false for one that was here already, and was left as it is.
	Added bool `json:"added"`
	// SignInAgain: it belongs to another OAuth client than this server's, so its sign-in does not work here.
	SignInAgain bool `json:"sign_in_again"`
}

// Count is how many of a kind are added, stay as they are, and could not be taken.
type Count struct {
	Added   int `json:"added"`
	Kept    int `json:"kept"`
	LeftOut int `json:"left_out"`
}

// Preview says what Restore would do. It changes nothing.
func (s *Service) Preview(ctx context.Context, passphrase string, file []byte) (Plan, error) {
	plan, _, err := s.restore(ctx, passphrase, file, false)
	plan.Preferences = nil
	return plan, err
}

// Restore adds what is missing. The accounts it returns were added, also beside an error, and nothing syncs them yet.
func (s *Service) Restore(ctx context.Context, passphrase string, file []byte) (Plan, []domain.Account, error) {
	return s.restore(ctx, passphrase, file, true)
}

func read(passphrase string, file []byte) (contents, error) {
	plain, err := open(passphrase, file)
	if err != nil {
		return contents{}, err
	}
	var held contents
	if err := json.Unmarshal(plain, &held); err != nil {
		return contents{}, ErrNewer
	}
	if max(len(held.Accounts), len(held.OAuthClients), len(held.Domains), len(held.Policies), len(held.PushTargets)) > maxOf {
		return contents{}, ports.Invalidf("the backup holds more than %d of a kind", maxOf)
	}
	for _, item := range held.Policies {
		if err := checkPolicy(item); err != nil {
			return contents{}, err
		}
	}
	return held, nil
}

// checkPolicy refuses a rule that could not have been saved on the page: the file's passphrase proves who wrote it, not that
// it is a rule.
func checkPolicy(item savedPolicy) error {
	var conditions []tempmail.PolicyCondition
	var actions []tempmail.PolicyAction
	if item.ConditionMode != "all" && item.ConditionMode != "any" || json.Unmarshal(item.Conditions, &conditions) != nil || json.Unmarshal(item.Actions, &actions) != nil {
		return ports.Invalidf("the backup holds a rule this server cannot read")
	}
	return nil
}

func (s *Service) restore(ctx context.Context, passphrase string, file []byte, apply bool) (Plan, []domain.Account, error) {
	held, err := read(passphrase, file)
	if err != nil {
		return Plan{}, nil, err
	}
	plan := Plan{CreatedAt: held.CreatedAt, Accounts: []PlanAccount{}, HasPreferences: len(held.Preferences) > 0, Preferences: held.Preferences}
	// The clients first: whether a mailbox has to sign in again depends on them.
	clientIDs, err := s.restoreClients(ctx, held.OAuthClients, &plan, apply)
	if err != nil {
		return plan, nil, err
	}
	added, ids, err := s.restoreAccounts(ctx, held.Accounts, clientIDs, &plan, apply)
	if err != nil {
		return plan, added, err
	}
	if err := s.restoreDomains(ctx, held.Domains, &plan, apply); err != nil {
		return plan, added, err
	}
	if err := s.restorePolicies(ctx, held.Policies, ids, &plan, apply); err != nil {
		return plan, added, err
	}
	return plan, added, s.restorePush(ctx, held.PushTargets, ids, &plan, apply)
}

// restoreClients returns the client ID each provider has afterwards.
func (s *Service) restoreClients(ctx context.Context, saved []savedClient, plan *Plan, apply bool) (map[string]string, error) {
	after := map[string]string{}
	for _, status := range s.clients.List() {
		after[status.Provider] = status.ClientID
	}
	for _, item := range saved {
		status, err := s.clients.Status(item.Provider)
		if err != nil {
			plan.OAuthClients.LeftOut++
			continue
		}
		// One in the environment is the owner's choice for this server as well.
		if status.Configured {
			plan.OAuthClients.Kept++
			continue
		}
		if apply {
			if _, err := s.clients.Save(ctx, item.Provider, item.ClientID, item.ClientSecret); err != nil {
				return nil, err
			}
		}
		after[status.Provider] = item.ClientID
		plan.OAuthClients.Added++
	}
	return after, nil
}

// restoreAccounts returns the accounts it added, and for each number in the file the one here.
func (s *Service) restoreAccounts(ctx context.Context, saved []savedAccount, clientIDs map[string]string, plan *Plan, apply bool) ([]domain.Account, map[int64]int64, error) {
	here, err := s.accounts.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	var added []domain.Account
	ids := map[int64]int64{}
	for _, item := range saved {
		entry := PlanAccount{BackupID: item.ID, Email: item.Email, Name: item.DisplayName, Provider: item.Provider}
		at := slices.IndexFunc(here, func(known domain.Account) bool {
			return known.Provider == item.Provider && strings.EqualFold(known.Email, item.Email)
		})
		if at >= 0 {
			entry.ID, entry.Name = here[at].ID, here[at].DisplayName
		} else {
			entry.Added = true
			entry.SignInAgain = item.Credential.RefreshToken != "" && item.ClientID != clientIDs[item.Provider]
			if apply {
				created, err := s.addAccount(ctx, item)
				if err != nil {
					return added, ids, fmt.Errorf("restore account: %w", err)
				}
				added, here = append(added, created), append(here, created)
				entry.ID = created.ID
			}
		}
		ids[item.ID] = entry.ID
		plan.Accounts = append(plan.Accounts, entry)
	}
	return added, ids, nil
}

func (s *Service) addAccount(ctx context.Context, item savedAccount) (domain.Account, error) {
	if item.Credential.RefreshToken != "" {
		return s.accounts.AddOAuth(ctx, item.Provider, item.Email, item.DisplayName, item.Credential.RefreshToken)
	}
	return s.accounts.AddPassword(ctx, item.Provider, item.Email, item.DisplayName, item.Username, item.Credential.Password)
}

func (s *Service) restoreDomains(ctx context.Context, saved []savedDomain, plan *Plan, apply bool) error {
	here, err := s.domains.ListTempDomains(ctx)
	if err != nil {
		return err
	}
	for _, item := range saved {
		if slices.ContainsFunc(here, func(known domain.TempDomain) bool { return strings.EqualFold(known.Domain, item.Domain) }) {
			plan.Domains.Kept++
			continue
		}
		plan.Domains.Added++
		if !apply {
			continue
		}
		// Whether its mail arrives here is for the checker to find out, as with a new one.
		created := domain.TempDomain{Domain: item.Domain, Ingress: item.Ingress, CatchAll: item.CatchAll}
		if item.Disabled {
			created.Status = "disabled"
		}
		if err := s.domains.CreateTempDomain(ctx, &created); err != nil {
			return fmt.Errorf("restore domain: %w", err)
		}
		here = append(here, created)
	}
	return nil
}

func (s *Service) restorePolicies(ctx context.Context, saved []savedPolicy, ids map[int64]int64, plan *Plan, apply bool) error {
	existing, err := s.policies.ListMailPolicies(ctx)
	if err != nil {
		return err
	}
	// By its name, and by how many there are of it: two rules may be called the same.
	here, position := map[string]int{}, 0
	for _, item := range existing {
		here[item.Name]++
		position = max(position, item.Position+1)
	}
	for _, item := range saved {
		if here[item.Name] > 0 {
			here[item.Name]--
			plan.Policies.Kept++
			continue
		}
		plan.Policies.Added++
		if !apply {
			continue
		}
		actions, err := withAccounts(item.Actions, ids)
		if err != nil {
			return err
		}
		secrets, err := tempmail.SealPolicySecrets(s.box, maps.Clone(item.Secrets))
		if err != nil {
			return err
		}
		created := domain.MailPolicy{Name: item.Name, Enabled: item.Enabled, Position: position, ConditionMode: item.ConditionMode, ConditionsJSON: string(item.Conditions),
			ActionsJSON: actions, SecretsCiphertext: secrets, StopOnMatch: item.StopOnMatch}
		if err := s.policies.CreateMailPolicy(ctx, &created); err != nil {
			return fmt.Errorf("restore rule: %w", err)
		}
		position++
	}
	return nil
}

// withAccounts puts this server's account numbers into the forwards of a rule. An account that is not in the file becomes 0,
// which forwards nothing and says so in the log: its old number may be another mailbox here.
func withAccounts(actions json.RawMessage, ids map[int64]int64) (string, error) {
	var list []tempmail.PolicyAction
	if err := json.Unmarshal(actions, &list); err != nil {
		return "", err
	}
	changed := false
	for i, action := range list {
		if action.Type != "forward" {
			continue
		}
		var config tempmail.ForwardActionConfig
		if json.Unmarshal(action.Config, &config) != nil {
			continue
		}
		config.AccountID = ids[config.AccountID]
		raw, err := json.Marshal(config)
		if err != nil {
			return "", err
		}
		list[i].Config, changed = raw, true
	}
	if !changed {
		return string(actions), nil
	}
	out, err := json.Marshal(list)
	return string(out), err
}

func (s *Service) restorePush(ctx context.Context, saved []pushnotify.Input, ids map[int64]int64, plan *Plan, apply bool) error {
	existing, err := s.push.Export(ctx)
	if err != nil {
		return ErrUnreadable
	}
	here, count := map[string]int{}, len(existing)
	for _, item := range existing {
		here[pushKey(item)]++
	}
	for _, item := range saved {
		if here[pushKey(item)] > 0 {
			here[pushKey(item)]--
			plan.PushTargets.Kept++
			continue
		}
		if item.AccountIDs != nil && len(*item.AccountIDs) > 0 {
			var own []int64
			for _, id := range *item.AccountIDs {
				// 0 before the accounts are added.
				if now, known := ids[id]; known {
					own = append(own, now)
				}
			}
			// Without any of its mailboxes it would be one for all of them.
			if len(own) == 0 {
				plan.PushTargets.LeftOut++
				continue
			}
			item.AccountIDs = &own
		}
		if count >= pushnotify.MaxTargets {
			plan.PushTargets.LeftOut++
			continue
		}
		if apply {
			if _, err := s.push.Create(ctx, item); errors.Is(err, ports.ErrInvalidInput) {
				// Such as a local address where this server allows none.
				plan.PushTargets.LeftOut++
				continue
			} else if err != nil {
				return fmt.Errorf("restore push target: %w", err)
			}
		}
		count++
		plan.PushTargets.Added++
	}
	return nil
}

func pushKey(item pushnotify.Input) string {
	if item.Format == nil || item.URL == nil {
		return ""
	}
	return *item.Format + " " + *item.URL
}
