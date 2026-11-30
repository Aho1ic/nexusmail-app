package tempmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider/notify"
)

// Webhook headers marked secret ("secret": true in an action's config.headers)
// never live in actions_json. Their values are sealed with the rest of the
// policy's secrets, per action id, under HeaderSecretKey(name); the header entry
// that stays in actions_json keeps its name and the flag with an empty value,
// which is the reference the executor resolves when it builds the request.
// actions_json is stored as plaintext and returned to every policy reader, so a
// value left there is readable from the API and from any database backup.

const headerSecretPrefix = "header:"

// HeaderSecretKey is the sealed-secrets key for one secret header of an action.
// Header names are case-insensitive, so the key uses the canonical form.
func HeaderSecretKey(name string) string {
	return headerSecretPrefix + http.CanonicalHeaderKey(strings.TrimSpace(name))
}

// SplitWebhookHeaderSecrets returns actionsJSON with every secret header value
// blanked, and the blanked values as action id -> sealed key -> value. changed
// is false when there was nothing to blank, so callers keep the original bytes.
//
// It finds the headers the way the executor will read them (review round 3,
// S11): actions and webhook configs are decoded with the executor's own structs,
// whose keys match case-insensitively and which keep what decoded before a type
// error, so `"Headers"` or `"SECRET": true` is a secret header here exactly when
// it is one there. Before, this read exact key names from raw maps and passed
// anything else through, while the executor accepted those spellings and sent
// the plaintext value. Where a header is blanked, every spelling of the action's
// id, type and config keys and of the config's headers key is replaced by the
// canonical one, so the stored JSON has one meaning; other keys are kept as sent.
// JSON the executor cannot parse passes through unchanged (it executes nothing).
func SplitWebhookHeaderSecrets(actionsJSON string) (sanitized string, extracted map[string]map[string]string, changed bool) {
	var typed []PolicyAction
	if err := json.Unmarshal([]byte(actionsJSON), &typed); err != nil {
		return actionsJSON, nil, false
	}
	var actions []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(actionsJSON), &actions); err != nil || len(actions) != len(typed) {
		return actionsJSON, nil, false
	}
	extracted = map[string]map[string]string{}
	for i, act := range typed {
		if act.Type != "webhook" || len(act.Config) == 0 {
			continue
		}
		var config notify.WebhookActionConfig
		_ = json.Unmarshal(act.Config, &config) // the executor ignores the error too, and uses what decoded
		headersChanged := false
		for j, header := range config.Headers {
			if !header.Secret || header.Value == "" {
				continue
			}
			if strings.TrimSpace(header.Key) != "" {
				if extracted[act.ID] == nil {
					extracted[act.ID] = map[string]string{}
				}
				extracted[act.ID][HeaderSecretKey(header.Key)] = header.Value
			}
			config.Headers[j].Value = ""
			headersChanged = true
		}
		if !headersChanged {
			continue
		}
		var rawConfig map[string]json.RawMessage
		if err := json.Unmarshal(act.Config, &rawConfig); err != nil {
			// Not an object: the executor decoded no headers from it either.
			continue
		}
		setCanonical(rawConfig, "headers", config.Headers)
		action := actions[i]
		setCanonical(action, "config", rawConfig)
		setCanonical(action, "id", act.ID)
		setCanonical(action, "type", act.Type)
		actions[i] = action
		changed = true
	}
	if !changed {
		return actionsJSON, nil, false
	}
	out, err := json.Marshal(actions)
	if err != nil {
		return actionsJSON, nil, false
	}
	return string(out), extracted, true
}

// setCanonical replaces every key that matches name case-insensitively (the way
// encoding/json matches struct fields) with name itself, set to value.
func setCanonical(object map[string]json.RawMessage, name string, value any) {
	for key := range object {
		if strings.EqualFold(key, name) {
			delete(object, key)
		}
	}
	object[name], _ = json.Marshal(value)
}

// secretHeaderKeys lists, per action id, the sealed keys of the headers
// actionsJSON marks secret. nil means actionsJSON could not be parsed.
func secretHeaderKeys(actionsJSON string) map[string]map[string]bool {
	var actions []PolicyAction
	if err := json.Unmarshal([]byte(actionsJSON), &actions); err != nil {
		return nil
	}
	keys := map[string]map[string]bool{}
	for _, action := range actions {
		if action.Type != "webhook" {
			continue
		}
		var config struct {
			Headers []struct {
				Key    string `json:"key"`
				Secret bool   `json:"secret"`
			} `json:"headers"`
		}
		if err := json.Unmarshal(action.Config, &config); err != nil {
			continue
		}
		for _, header := range config.Headers {
			if header.Secret && strings.TrimSpace(header.Key) != "" {
				if keys[action.ID] == nil {
					keys[action.ID] = map[string]bool{}
				}
				keys[action.ID][HeaderSecretKey(header.Key)] = true
			}
		}
	}
	return keys
}

// PruneHeaderSecrets drops sealed header values whose header is no longer a
// secret header of that action in actionsJSON, so removing or unmarking a header
// also removes its sealed value. Other secrets are untouched.
func PruneHeaderSecrets(secrets map[string]map[string]string, actionsJSON string) {
	keys := secretHeaderKeys(actionsJSON)
	if keys == nil {
		return
	}
	for actionID, values := range secrets {
		for key := range values {
			if strings.HasPrefix(key, headerSecretPrefix) && !keys[actionID][key] {
				delete(values, key)
			}
		}
		if len(values) == 0 {
			delete(secrets, actionID)
		}
	}
}

// OpenPolicySecrets opens a policy's sealed secrets for reading. An empty or
// unreadable blob yields an empty map. A path that writes the secrets back uses
// OpenPolicySecretsForUpdate instead: resealing what this returned for an
// unreadable blob would replace the stored secrets with nothing.
func OpenPolicySecrets(box *cryptobox.Box, sealed []byte) map[string]map[string]string {
	secrets, _ := OpenPolicySecretsForUpdate(box, sealed)
	if secrets == nil {
		return map[string]map[string]string{}
	}
	return secrets
}

// ErrPolicySecretsUnreadable is a stored secrets blob that does not open with
// this deployment's key (a changed master key, a damaged row).
var ErrPolicySecretsUnreadable = errors.New("the policy's sealed secrets cannot be opened")

// OpenPolicySecretsForUpdate opens a policy's sealed secrets before they are
// changed and sealed again. An empty blob is an empty map; one that does not open
// or decode is ErrPolicySecretsUnreadable, and the caller writes nothing, so the
// stored ciphertext stays as it was (review round 3, S11). Before, it read as an
// empty map, and the next save of the policy (a rename included) sealed that
// empty map over the secrets.
func OpenPolicySecretsForUpdate(box *cryptobox.Box, sealed []byte) (map[string]map[string]string, error) {
	secrets := map[string]map[string]string{}
	if len(sealed) == 0 {
		return secrets, nil
	}
	if box == nil {
		return nil, ErrPolicySecretsUnreadable
	}
	plain, err := box.Open(sealed)
	if err != nil {
		return nil, ErrPolicySecretsUnreadable
	}
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return nil, ErrPolicySecretsUnreadable
	}
	return secrets, nil
}

// SealPolicySecrets seals the map, or returns nil when there is nothing to keep.
func SealPolicySecrets(box *cryptobox.Box, secrets map[string]map[string]string) ([]byte, error) {
	if len(secrets) == 0 {
		return nil, nil
	}
	plain, err := json.Marshal(secrets)
	if err != nil {
		return nil, err
	}
	return box.Seal(plain)
}

// MovePlaintextHeaderSecrets seals secret header values that an older version
// stored inside actions_json, and blanks them there. It runs once at startup;
// a policy without such values is not rewritten. It returns how many policies
// it changed. Without a box nothing can be sealed and nothing is touched.
func MovePlaintextHeaderSecrets(ctx context.Context, repo ports.MailPolicyRepo, box *cryptobox.Box) (int, error) {
	if box == nil {
		return 0, nil
	}
	policies, err := repo.ListMailPolicies(ctx)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, policy := range policies {
		sanitized, extracted, changed := SplitWebhookHeaderSecrets(policy.ActionsJSON)
		if !changed {
			continue
		}
		secrets, err := OpenPolicySecretsForUpdate(box, policy.SecretsCiphertext)
		if err != nil {
			// Left as it is: sealing over secrets that do not open would lose them. The plaintext header stays
			// until the key is fixed, and the response path never returns it (it blanks on read).
			slog.Warn("policy header secrets not moved: its sealed secrets cannot be opened", "policy", policy.ID)
			continue
		}
		mergeHeaderSecrets(secrets, extracted)
		PruneHeaderSecrets(secrets, sanitized)
		sealed, err := SealPolicySecrets(box, secrets)
		if err != nil {
			return moved, err
		}
		updated := policy
		updated.ActionsJSON = sanitized
		updated.SecretsCiphertext = sealed
		if err := repo.UpdateMailPolicy(ctx, &updated, policy.Revision); err != nil {
			return moved, fmt.Errorf("seal header secrets of policy %d: %w", policy.ID, err)
		}
		moved++
	}
	return moved, nil
}

func mergeHeaderSecrets(into, from map[string]map[string]string) {
	for actionID, values := range from {
		if into[actionID] == nil {
			into[actionID] = map[string]string{}
		}
		for key, value := range values {
			into[actionID][key] = value
		}
	}
}

// resolveWebhookHeaders fills each secret header from the sealed map and drops
// a secret header that has no value, so the request never carries a blank
// credential. Non-secret headers pass through as configured. An inline value is
// only used when nothing is sealed for that header: a row an older version wrote
// that MovePlaintextHeaderSecrets has not reached yet.
func resolveWebhookHeaders(headers []notify.WebhookHeader, actionSecrets map[string]string) []notify.WebhookHeader {
	out := make([]notify.WebhookHeader, 0, len(headers))
	for _, header := range headers {
		if header.Secret {
			if sealed := actionSecrets[HeaderSecretKey(header.Key)]; sealed != "" {
				header.Value = sealed
			}
			if header.Value == "" {
				continue
			}
		}
		out = append(out, header)
	}
	return out
}
