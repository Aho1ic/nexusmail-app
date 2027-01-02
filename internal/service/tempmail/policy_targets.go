package tempmail

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"nexusmail/internal/provider/notify"
)

// PlainHTTPWebhook returns the host of the first webhook in actions that would send mail over plain HTTP to a public
// address, "" when there is none. The template can carry the body and the verification code, and anyone on the way
// could read them. A local address may use http where the deployment allows local addresses at all.
//
// An address that is already in stored is left out: a policy saved before this was checked keeps working and can
// still be renamed or switched off, and the page points the address out.
func PlainHTTPWebhook(ctx context.Context, actions, stored string, allowPrivate bool) string {
	kept := make(map[string]bool)
	for _, address := range webhookURLs(stored) {
		kept[address] = true
	}
	for _, address := range webhookURLs(actions) {
		target, err := url.Parse(address)
		if err != nil || !strings.EqualFold(target.Scheme, "http") || kept[address] {
			continue
		}
		if !allowPrivate || notify.PublicHost(ctx, target.Hostname()) {
			return target.Host
		}
	}
	return ""
}

func webhookURLs(actionsJSON string) []string {
	var actions []PolicyAction
	if json.Unmarshal([]byte(actionsJSON), &actions) != nil {
		return nil
	}
	var urls []string
	for _, action := range actions {
		var config notify.WebhookActionConfig
		if action.Type == "webhook" && json.Unmarshal(action.Config, &config) == nil {
			urls = append(urls, strings.TrimSpace(config.URL))
		}
	}
	return urls
}
