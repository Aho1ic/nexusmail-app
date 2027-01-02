package mail

import "testing"

func TestParseHeaderCategory(t *testing.T) {
	const person = "From: Wang <wang@example.test>\r\n"
	cases := []struct {
		name, raw, want string
	}{
		{"person", person + "Subject: hi\r\n", CategoryPrimary},
		{"newsletter list", person + "List-Unsubscribe: <mailto:u@example.test>\r\n", CategorySubscription},
		{"list id", person + "List-Id: <news.example.test>\r\n", CategorySubscription},
		{"list post", person + "List-Post: <mailto:dev@lists.example.test>\r\n", CategorySubscription},
		{"precedence bulk", person + "Precedence: Bulk\r\n", CategorySubscription},
		{"precedence first-class", person + "Precedence: first-class\r\n", CategoryPrimary},
		{"campaign header", person + "X-Mailchimp-Campaign-Id: 1\r\n", CategorySubscription},
		{"newsletter sender", "From: Weekly <newsletter@shop.example>\r\n", CategorySubscription},
		{"auto replied", person + "Auto-Submitted: auto-replied\r\n", CategoryNotification},
		{"auto submitted no", person + "Auto-Submitted: no\r\n", CategoryPrimary},
		{"noreply", "From: Bank <noreply@bank.example>\r\n", CategoryNotification},
		{"no-reply dotted", "From: <do.not.reply@bank.example>\r\n", CategoryNotification},
		{"no_reply with tag", "From: <no_reply+42@bank.example>\r\n", CategoryNotification},
		// Many newsletters come from noreply addresses: the list header decides.
		{"noreply newsletter", "From: <noreply@news.example>\r\nList-Unsubscribe: <https://news.example/u>\r\n", CategorySubscription},
		// GitHub sets List-Id and Precedence: list on every notification.
		{"github", "From: Octo <notifications@github.com>\r\nList-Id: <repo.github.com>\r\nPrecedence: list\r\nX-GitHub-Reason: mention\r\n", CategoryNotification},
		{"jira header", person + "List-Unsubscribe: <mailto:u@x.test>\r\nX-JIRA-FingerPrint: abc\r\n", CategoryNotification},
		{"alerts subdomain", "From: <info@alerts.bank.example>\r\nList-Unsubscribe: <mailto:u@x.test>\r\n", CategoryNotification},
		{"notifier local part", "From: <account-notification@service.example>\r\nList-Unsubscribe: <mailto:u@x.test>\r\n", CategoryNotification},
		{"carrier", "From: SF <service@sf-express.com>\r\n", CategoryNotification},
		{"carrier subdomain", "From: <track@email.ups.com>\r\nList-Unsubscribe: <mailto:u@x.test>\r\n", CategoryNotification},
		// A look-alike of a carrier is not that carrier.
		{"carrier look-alike", "From: <a@notups.com>\r\n", CategoryPrimary},
		// The display name is anyone's to write; only the address counts.
		{"display name noreply", "From: \"No Reply Needed\" <person@company.example>\r\n", CategoryPrimary},
		{"chinese display name", "From: =?UTF-8?B?6aG65Liw?= <noreply@sf.example>\r\n", CategoryNotification},
		// The registrable domain is the sender's own name and may hold any word.
		{"domain name word", "From: <lin@alertlogic.example>\r\n", CategoryPrimary},
		{"domain name word under a suffix of two", "From: <lin@alertlogic.com.cn>\r\n", CategoryPrimary},
		{"alerts subdomain under a suffix of two", "From: <info@alerts.bank.com.cn>\r\n", CategoryNotification},
		{"no from", "Subject: hi\r\n", CategoryPrimary},
	}
	for _, c := range cases {
		if got := ParseHeader([]byte(c.raw + "\r\n")).Category; got != c.want {
			t.Errorf("%s: Category = %q, want %q", c.name, got, c.want)
		}
	}
}
