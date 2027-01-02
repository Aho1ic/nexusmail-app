package mail

import (
	"strings"

	"github.com/emersion/go-message/textproto"
)

// The inbox categories a header puts a message in. The empty string is "primary": mail a person wrote.
// The app shows primary mail in the inbox and folds the other two into a row each; it words them itself.
const (
	CategoryPrimary      = ""
	CategorySubscription = "subscription"
	CategoryNotification = "notification"
)

// notifierHeaderPrefixes mark mail from developer platforms and issue trackers. Those set List-Id and Precedence: list
// on every notification, so they are looked at before the list headers, which would make them subscriptions.
var notifierHeaderPrefixes = []string{
	"x-github-", "x-gitlab-", "x-linear-", "x-jira-", "x-atlassian-", "x-bugzilla-", "x-sentry-", "x-phabricator-",
	"x-gitea-", "x-gerrit-", "x-pagerduty-", "x-opsgenie-",
}

// marketingHeaderPrefixes are the campaign headers of common marketing platforms.
var marketingHeaderPrefixes = []string{
	"x-campaign", "x-mailchimp-", "x-mc-user", "x-hubspot-", "x-klaviyo-", "x-marketo-", "x-sfmc-", "x-sendinblue-",
	"x-mailjet-campaign", "x-braze-",
}

// notifierWords in the sender's local part (separators removed) or as a label of its domain mean a system's
// notification, even when the mail carries an unsubscribe header (GitHub, ticket systems, alerts).
var notifierWords = []string{"notification", "notify", "alert", "mailerdaemon", "postmaster"}

// noReplyWords in the local part (separators removed) mean nobody reads replies: a notification, unless the list
// headers say it is a newsletter, which many send from noreply addresses.
var noReplyWords = []string{"noreply", "donotreply", "notreply"}

// shippingDomains are carriers only, never shops: a shop's mail is as often an offer as a delivery notice. A
// subdomain of one counts too.
var shippingDomains = []string{
	"sf-express.com", "sf-express.cn", "zto.com", "yto.net.cn", "sto.cn", "yundaex.com", "ems.com.cn", "11183.com.cn",
	"cainiao.com", "jdl.com", "jdl.cn", "deppon.com", "jtexpress.com.cn", "best-inc.com",
	"ups.com", "fedex.com", "dhl.com", "dhl.de", "usps.com", "royalmail.com", "dpd.com", "dpd.de", "gls-group.eu",
	"canadapost.ca", "auspost.com.au", "japanpost.jp", "kuronekoyamato.co.jp", "sagawa-exp.co.jp", "cjlogistics.com",
}

// headerCategory decides a message's category from its header fields and sender address, in this order:
//
//  1. notification: a read receipt or a bounce (headerReport), which Google sends as bulk mail; a developer platform's or
//     tracker's headers, a notifier sender, or a carrier's domain;
//  2. subscription: a mailing list (List-Id, List-Unsubscribe, List-Post, Precedence bulk/list/junk), a marketing
//     platform's campaign header, or a "newsletter" sender;
//  3. notification: a noreply sender, or Auto-Submitted other than "no" (RFC 3834);
//  4. primary.
//
// The display name is never looked at: anyone can write anything there.
func headerCategory(fields textproto.Header, from string) string {
	local, domain := splitAddress(from)
	if headerReport(fields) != "" || hasHeaderPrefix(fields, notifierHeaderPrefixes) || containsAny(local, notifierWords) ||
		domainHasLabel(domain, notifierWords) || underAny(domain, shippingDomains) {
		return CategoryNotification
	}
	if fields.Has("List-Id") || fields.Has("List-Unsubscribe") || fields.Has("List-Post") {
		return CategorySubscription
	}
	switch strings.ToLower(strings.TrimSpace(fields.Get("Precedence"))) {
	case "bulk", "list", "junk":
		return CategorySubscription
	}
	if hasHeaderPrefix(fields, marketingHeaderPrefixes) || strings.Contains(local, "newsletter") {
		return CategorySubscription
	}
	if containsAny(local, noReplyWords) {
		return CategoryNotification
	}
	if submitted := strings.ToLower(strings.TrimSpace(fields.Get("Auto-Submitted"))); submitted != "" && submitted != "no" {
		return CategoryNotification
	}
	return CategoryPrimary
}

// splitAddress returns the local part with '-', '.', '_' and a "+tag" removed, and the domain, both lower case.
func splitAddress(address string) (local, domain string) {
	address = strings.ToLower(strings.TrimSpace(address))
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return "", ""
	}
	local, domain = address[:at], strings.TrimSuffix(address[at+1:], ".")
	if plus := strings.IndexByte(local, '+'); plus >= 0 {
		local = local[:plus]
	}
	local = strings.NewReplacer("-", "", ".", "", "_", "").Replace(local)
	return local, domain
}

func containsAny(value string, words []string) bool {
	if value == "" {
		return false
	}
	for _, word := range words {
		if strings.Contains(value, word) {
			return true
		}
	}
	return false
}

// domainHasLabel reports a label below the registrable domain that starts with one of the words
// ("notifications.example.com", "alerts.bank.example"). The registrable part itself is the sender's name, which
// may contain any word.
func domainHasLabel(domain string, words []string) bool {
	// The name is the last label but one, or with a public suffix of two (com.cn) the one before that.
	own := 2
	if ascii, _ := domainForms(domain); ascii != "" {
		if registrable := registrableDomain(ascii); registrable != "" {
			own = strings.Count(registrable, ".") + 1
		}
	}
	labels := strings.Split(domain, ".")
	if len(labels) <= own {
		return false
	}
	for _, label := range labels[:len(labels)-own] {
		for _, word := range words {
			if strings.HasPrefix(label, word) {
				return true
			}
		}
	}
	return false
}

func underAny(domain string, parents []string) bool {
	if domain == "" {
		return false
	}
	for _, parent := range parents {
		if domain == parent || strings.HasSuffix(domain, "."+parent) {
			return true
		}
	}
	return false
}

func hasHeaderPrefix(fields textproto.Header, prefixes []string) bool {
	for field := fields.Fields(); field.Next(); {
		key := strings.ToLower(field.Key())
		for _, prefix := range prefixes {
			if strings.HasPrefix(key, prefix) {
				return true
			}
		}
	}
	return false
}
