package tempmail

import (
	"context"
	"encoding/json"
	"fmt"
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
// blanked, and the blanked values as action id -> sealed key -> value. Anything
// it does not understand passes through unchanged: actions that are not
// webhooks, config keys it does not know, and JSON it cannot parse (the
// executor's fail-closed parse deals with that). changed is false when there was
// nothing to blank, so callers keep the original bytes.
func SplitWebhookHeaderSecrets(actionsJSON string) (sanitized string, extracted map[string]map[string]string, changed bool) {
	var actions []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(actionsJSON), &actions); err != nil {
		return actionsJSON, nil, false
	}
	extracted = map[string]map[string]string{}
	for i, action := range actions {
		var kind, id string
		_ = json.Unmarshal(action["type"], &kind)
		_ = json.Unmarshal(action["id"], &id)
		if kind != "webhook" || len(action["config"]) == 0 {
			continue
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(action["config"], &config); err != nil || len(config["headers"]) == 0 {
			continue
		}
		var headers []map[string]json.RawMessage
		if err := json.Unmarshal(config["headers"], &headers); err != nil {
			continue
		}
		headersChanged := false
		for j, header := range headers {
			var secret bool
			var key, value string
			_ = json.Unmarshal(header["secret"], &secret)
			_ = json.Unmarshal(header["key"], &key)
			_ = json.Unmarshal(header["value"], &value)
			if !secret || value == "" {
				continue
			}
			if strings.TrimSpace(key) != "" {
				if extracted[id] == nil {
					extracted[id] = map[string]string{}
				}
				extracted[id][HeaderSecretKey(key)] = value
			}
			header["value"] = json.RawMessage(`""`)
			headers[j] = header
			headersChanged = true
		}
		if !headersChanged {
			continue
		}
		config["headers"], _ = json.Marshal(headers)
		action["config"], _ = json.Marshal(config)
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

// OpenPolicySecrets opens a policy's sealed secrets. An empty or unreadable blob
// yields an empty map: the caller can only ever add what the client re-supplies.
func OpenPolicySecrets(box *cryptobox.Box, sealed []byte) map[string]map[string]string {
	secrets := map[string]map[string]string{}
	if box == nil || len(sealed) == 0 {
		return secrets
	}
	if plain, err := box.Open(sealed); err == nil {
		_ = json.Unmarshal(plain, &secrets)
	}
	return secrets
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
		secrets := OpenPolicySecrets(box, policy.SecretsCiphertext)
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
